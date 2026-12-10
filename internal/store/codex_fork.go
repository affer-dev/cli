package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

// RevertSession trims turns, items, and messages starting at beforeTurnID without altering workspace files.
func (s *Store) RevertSession(id, beforeTurnID string) (int64, error) {
	if beforeTurnID == "" {
		return 0, fmt.Errorf("turn ID required for revert")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	if _, err := scanSession(tx.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE id = ?`, id)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}

	var targetOrdinal int64
	err = tx.QueryRow(
		`SELECT ordinal FROM session_turns WHERE session_id = ? AND turn_id = ?`,
		id, beforeTurnID,
	).Scan(&targetOrdinal)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("turn not found: %s", beforeTurnID)
		}
		return 0, err
	}

	rows, err := tx.Query(
		`SELECT DISTINCT si.message_id
		 FROM session_items si
		 JOIN session_turns st ON st.session_id = si.session_id AND st.turn_id = si.turn_id
		 WHERE si.session_id = ? AND st.ordinal >= ? AND si.message_id != ''`,
		id, targetOrdinal,
	)
	if err != nil {
		return 0, err
	}
	var msgIDs []string
	for rows.Next() {
		var mid string
		if err := rows.Scan(&mid); err != nil {
			rows.Close()
			return 0, err
		}
		if mid != "" {
			msgIDs = append(msgIDs, mid)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	res, err := tx.Exec(`DELETE FROM session_turns WHERE session_id = ? AND ordinal >= ?`, id, targetOrdinal)
	if err != nil {
		return 0, err
	}
	removedTurns, _ := res.RowsAffected()

	// Every delete must succeed, or the deferred Rollback undoes the whole
	// revert instead of committing a half-reverted session.
	if _, err := tx.Exec(
		`DELETE FROM session_items WHERE session_id = ? AND turn_id NOT IN (SELECT turn_id FROM session_turns WHERE session_id = ?) AND turn_id != ''`,
		id, id,
	); err != nil {
		return 0, err
	}
	for _, mid := range msgIDs {
		if _, err := tx.Exec(`DELETE FROM parts WHERE message_id = ?`, mid); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM messages WHERE id = ? AND session_id = ?`, mid, id); err != nil {
			return 0, err
		}
	}

	now := time.Now().UnixMilli()
	if _, err := tx.Exec(`UPDATE sessions SET time_updated = ?, recency_at = ? WHERE id = ?`, now, now, id); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}

	_ = s.appendRolloutAndProject(id, rollout.TypeEventMsg, rollout.EventMsgPayload{
		TurnID:    beforeTurnID,
		EventType: "turn_reverted",
		Status:    "reverted",
	})
	return removedTurns, nil
}

// ForkSessionAt creates a new session copying history strictly before beforeTurnID (or full history when empty).
func (s *Store) ForkSessionAt(srcID, newID, beforeTurnID, newTitle string) (*schema.Session, error) {
	if newID == "" {
		newID = NewUUIDv7()
	}
	if beforeTurnID == "" {
		src, err := s.GetSession(srcID)
		if err != nil {
			return nil, err
		}
		title := strings.TrimSpace(newTitle)
		if title == "" {
			title = SuggestForkTitle(src.Title)
		}
		if err := s.ForkSession(srcID, newID, title); err != nil {
			return nil, err
		}
		return s.GetSession(newID)
	}

	dataDir := s.DataDir()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	src, err := scanSession(tx.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE id = ?`, srcID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(newTitle)
	if title == "" {
		title = SuggestForkTitle(src.Title)
	}

	var cutoffOrdinal int64
	err = tx.QueryRow(
		`SELECT ordinal FROM session_turns WHERE session_id = ? AND turn_id = ?`,
		srcID, beforeTurnID,
	).Scan(&cutoffOrdinal)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("fork cutoff turn %q not found in session %s", beforeTurnID, srcID)
		}
		return nil, err
	}

	rootID := src.SessionID
	if rootID == "" {
		rootID = src.ID
	}
	now := time.Now().UnixMilli()
	var newRolloutPath string
	if !src.Ephemeral && dataDir != "" {
		newRolloutPath = rollout.NewRolloutPath(paths.SessionsDir(dataDir), newID, time.UnixMilli(now).UTC())
	}

	if _, err := tx.Exec(`INSERT INTO sessions(
			id, parent_id, title, project_dir, time_created, time_updated,
			parent_session_id, summary_message_id, model,
			prompt_tokens, completion_tokens, cache_read_tokens, cost, pricing_unknown, finished_at,
			todos_json, last_input_tokens,
			session_id, forked_from_id, rollout_path, history_mode,
			source, originator, cli_version, first_user_message, preview,
			archived, archived_at, is_pinned, recency_at,
			git_branch, git_sha, agent_role, agent_nickname, agent_depth, ephemeral,
			permission_mode, session_allowed_tools, harness_version)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		newID, src.ID, title, src.ProjectDir, now, now,
		src.ID, nil, src.Model,
		0, 0, 0, 0.0, boolInt(src.PricingUnknown), nil,
		nil, 0,
		rootID, src.ID, newRolloutPath, "paginated",
		src.Source, src.Originator, src.CLIVersion, "", "",
		0, 0, 0, now,
		src.GitBranch, src.GitSHA, src.AgentRole, src.AgentNickname, src.AgentDepth, 0,
		src.PermissionMode, encodeAllowedTools(src.SessionAllowedTools), src.HarnessVersion); err != nil {
		return nil, fmt.Errorf("store: fork session at turn: %w", err)
	}

	if _, err := tx.Exec(`INSERT INTO messages(id, session_id, role, time_created)
		SELECT m.id || '_fork_' || ?, ?, m.role, m.time_created
		FROM messages m
		WHERE m.session_id = ?
		  AND m.id IN (
			SELECT DISTINCT si.message_id
			FROM session_items si
			JOIN session_turns st ON st.session_id = si.session_id AND st.turn_id = si.turn_id
			WHERE si.session_id = ? AND st.ordinal < ? AND si.message_id != ''
		  )
		ORDER BY m.rowid`, newID, newID, srcID, srcID, cutoffOrdinal); err != nil {
		return nil, err
	}

	type rawPartRow struct {
		id, msgID, pType string
		callID           sql.NullString
		data             string
		ts               int64
	}
	rows, err := tx.Query(`SELECT p.id, p.message_id, p.type, p.call_id, p.data, p.time_created
		FROM parts p
		WHERE p.session_id = ?
		  AND p.message_id IN (
			SELECT DISTINCT si.message_id
			FROM session_items si
			JOIN session_turns st ON st.session_id = si.session_id AND st.turn_id = si.turn_id
			WHERE si.session_id = ? AND st.ordinal < ? AND si.message_id != ''
		  )
		ORDER BY p.rowid`, srcID, srcID, cutoffOrdinal)
	if err != nil {
		return nil, err
	}
	var copied []rawPartRow
	for rows.Next() {
		var r rawPartRow
		if scanErr := rows.Scan(&r.id, &r.msgID, &r.pType, &r.callID, &r.data, &r.ts); scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		copied = append(copied, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for _, r := range copied {
		newPartID := r.id + "_fork_" + newID
		newMsgID := r.msgID + "_fork_" + newID
		data := r.data
		if p, uerr := unmarshalPart(newPartID, r.data); uerr == nil {
			if mdata, merr := marshalPart(p); merr == nil {
				data = mdata
			}
		}
		if _, err := tx.Exec(`INSERT INTO parts(id, message_id, session_id, type, call_id, data, time_created)
			VALUES(?,?,?,?,?,?,?)`,
			newPartID, newMsgID, newID, r.pType, r.callID, data, r.ts); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if newRolloutPath != "" && !src.Ephemeral {
		if _, err := s.MigrateRollouts(true, []string{newID}); err == nil {
			_, _ = s.ProjectSession(newID)
		}
	}
	return s.GetSession(newID)
}
