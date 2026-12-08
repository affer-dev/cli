package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

// RevertSession trims turns, items, and messages starting at beforeTurnID without altering workspace files.
func (s *Store) RevertSession(id, beforeTurnID string) (int64, error) {
	if _, err := s.GetSession(id); err != nil {
		return 0, err
	}
	if beforeTurnID == "" {
		return 0, fmt.Errorf("turn ID required for revert")
	}
	var targetOrdinal int64
	err := s.db.QueryRow(
		`SELECT ordinal FROM session_turns WHERE session_id = ? AND turn_id = ?`,
		id, beforeTurnID,
	).Scan(&targetOrdinal)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("turn not found: %s", beforeTurnID)
		}
		return 0, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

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
	src, err := s.GetSession(srcID)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(newTitle)
	if title == "" {
		title = SuggestForkTitle(src.Title)
	}
	if beforeTurnID == "" {
		if err := s.ForkSession(srcID, newID, title); err != nil {
			return nil, err
		}
		return s.GetSession(newID)
	}

	var cutoffOrdinal int64
	err = s.db.QueryRow(
		`SELECT ordinal FROM session_turns WHERE session_id = ? AND turn_id = ?`,
		srcID, beforeTurnID,
	).Scan(&cutoffOrdinal)
	if err != nil {
		return nil, fmt.Errorf("fork cutoff turn %q not found in session %s", beforeTurnID, srcID)
	}

	allowedMsgs := make(map[string]bool)
	rows, err := s.db.Query(
		`SELECT DISTINCT si.message_id
		 FROM session_items si
		 JOIN session_turns st ON st.session_id = si.session_id AND st.turn_id = si.turn_id
		 WHERE si.session_id = ? AND st.ordinal < ? AND si.message_id != ''`,
		srcID, cutoffOrdinal,
	)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var mid string
		if scanErr := rows.Scan(&mid); scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		allowedMsgs[mid] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	now := time.Now().UnixMilli()
	forked := &schema.Session{
		ID:                  newID,
		ParentID:            src.ID,
		ParentSessionID:     src.ID,
		Title:               title,
		ProjectDir:          src.ProjectDir,
		TimeCreated:         now,
		TimeUpdated:         now,
		Model:               src.Model,
		PricingUnknown:      src.PricingUnknown,
		SessionID:           src.SessionID,
		ForkedFromID:        src.ID,
		HistoryMode:         "paginated",
		Source:              src.Source,
		Originator:          src.Originator,
		CLIVersion:          src.CLIVersion,
		GitBranch:           src.GitBranch,
		GitSHA:              src.GitSHA,
		RecencyAt:           now,
		PermissionMode:      src.PermissionMode,
		SessionAllowedTools: slices.Clone(src.SessionAllowedTools),
		HarnessVersion:      src.HarnessVersion,
	}
	if _, err := s.CreateSession(forked); err != nil {
		return nil, err
	}

	msgs, err := s.History(srcID, true)
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		if !allowedMsgs[m.ID] {
			continue
		}
		parts := slices.Clone(m.Parts)
		for i := range parts {
			parts[i].ID = parts[i].ID + "_fork_" + newID
		}
		copied := &schema.Message{
			ID:          m.ID + "_fork_" + newID,
			SessionID:   newID,
			Role:        m.Role,
			Parts:       parts,
			TimeCreated: m.TimeCreated,
		}
		if err := s.AppendMessage(copied); err != nil {
			return nil, err
		}
	}
	return s.GetSession(newID)
}
