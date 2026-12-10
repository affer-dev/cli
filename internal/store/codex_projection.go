package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

// appendRolloutAndProject writes a record to the session's JSONL rollout (when non-ephemeral & file-backed)
// and projects the newly written record directly into SQLite without re-reading the file on the hot path.
func (s *Store) appendRolloutAndProject(sessionID string, typ rollout.RecordType, payload any) error {
	mu := s.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	return s.appendRolloutAndProjectLocked(sessionID, typ, payload)
}

func (s *Store) appendRolloutAndProjectLocked(sessionID string, typ rollout.RecordType, payload any) error {
	sess, err := s.GetSession(sessionID)
	if err != nil {
		return err
	}
	if sess.Ephemeral || s.DataDir() == "" {
		return nil
	}
	rp := sess.RolloutPath
	if rp == "" {
		return nil
	}
	st, err := s.getOrInitProjectionState(sessionID)
	if err != nil {
		return err
	}
	if info, statErr := os.Stat(rp); statErr == nil && info.Size() > st.NextRolloutByteOffset {
		if _, projErr := s.reconcileSessionLocked(sessionID); projErr != nil {
			return projErr
		}
		st, err = s.getOrInitProjectionState(sessionID)
		if err != nil {
			return err
		}
	}
	rec, nextOrd, nextOff, err := rollout.AppendRecordDetail(rp, st.NextRolloutOrdinal, typ, payload)
	if err != nil {
		return err
	}
	return s.projectRecordsSlice(sessionID, []rollout.Record{rec}, nextOff, nextOrd)
}

func (s *Store) projectRecordsSlice(sessionID string, recs []rollout.Record, nextOff, nextOrd int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, rec := range recs {
		if err := projectRecordTx(tx, sessionID, rec); err != nil {
			return err
		}
	}
	var totalTurns, totalItems int64
	if err := tx.QueryRow(`SELECT COUNT(*) FROM session_turns WHERE session_id = ?`, sessionID).Scan(&totalTurns); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM session_items WHERE session_id = ?`, sessionID).Scan(&totalItems); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	_, err = tx.Exec(
		`INSERT INTO session_projection_state (session_id, next_rollout_byte_offset, next_rollout_ordinal, total_turns, total_items, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET
			next_rollout_byte_offset = excluded.next_rollout_byte_offset,
			next_rollout_ordinal = excluded.next_rollout_ordinal,
			total_turns = excluded.total_turns,
			total_items = excluded.total_items,
			updated_at = excluded.updated_at`,
		sessionID, nextOff, nextOrd, totalTurns, totalItems, now,
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) getOrInitProjectionState(sessionID string) (*schema.ProjectionState, error) {
	var st schema.ProjectionState
	err := s.db.QueryRow(
		`SELECT session_id, next_rollout_byte_offset, next_rollout_ordinal, total_turns, total_items, updated_at
		 FROM session_projection_state WHERE session_id = ?`, sessionID,
	).Scan(&st.SessionID, &st.NextRolloutByteOffset, &st.NextRolloutOrdinal, &st.TotalTurns, &st.TotalItems, &st.UpdatedAt)
	if err == nil {
		return &st, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return &schema.ProjectionState{SessionID: sessionID}, nil
}

// GetProjectionState returns the incremental rollout projection cursor for sessionID.
func (s *Store) GetProjectionState(sessionID string) (*schema.ProjectionState, error) {
	return s.getOrInitProjectionState(sessionID)
}

// ProjectSession incrementally tails new complete JSONL records from the session's rollout file
// and projects turns, items, lifecycle events, and spawn edges into SQLite.
func (s *Store) ProjectSession(sessionID string) (*schema.ProjectionState, error) {
	return s.ReconcileSession(sessionID)
}

func parseRolloutTimestampMs(ts string) int64 {
	if ts == "" {
		return time.Now().UnixMilli()
	}
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t.UnixMilli()
	}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t.UnixMilli()
	}
	return time.Now().UnixMilli()
}

func projectRecordTx(tx *sql.Tx, sessionID string, rec rollout.Record) error {
	recMs := parseRolloutTimestampMs(rec.Timestamp)
	switch rec.Type {
	case rollout.TypeSessionMeta:
		var p rollout.SessionMetaPayload
		if err := json.Unmarshal(rec.Payload, &p); err != nil {
			return nil
		}
		allowedJSON := encodeAllowedTools(p.SessionAllowedTools)
		_, err := tx.Exec(
			`UPDATE sessions SET
				session_id = CASE WHEN session_id = '' THEN COALESCE(NULLIF(?, ''), id) ELSE session_id END,
				forked_from_id = CASE WHEN forked_from_id = '' THEN ? ELSE forked_from_id END,
				source = CASE WHEN source = '' THEN ? ELSE source END,
				originator = CASE WHEN originator = '' THEN ? ELSE originator END,
				cli_version = CASE WHEN cli_version = '' THEN ? ELSE cli_version END,
				git_branch = CASE WHEN git_branch = '' THEN ? ELSE git_branch END,
				git_sha = CASE WHEN git_sha = '' THEN ? ELSE git_sha END,
				agent_role = CASE WHEN agent_role = '' THEN ? ELSE agent_role END,
				agent_nickname = CASE WHEN agent_nickname = '' THEN ? ELSE agent_nickname END,
				agent_depth = CASE WHEN agent_depth = 0 THEN ? ELSE agent_depth END,
				permission_mode = CASE WHEN permission_mode = '' THEN ? ELSE permission_mode END,
				session_allowed_tools = CASE WHEN session_allowed_tools = '' THEN ? ELSE session_allowed_tools END,
				harness_version = CASE WHEN harness_version = '' THEN ? ELSE harness_version END
			 WHERE id = ?`,
			p.SessionID, p.ForkedFromID, p.Source, p.Originator, p.CLIVersion,
			p.GitBranch, p.GitSHA, p.AgentRole, p.AgentNickname, p.AgentDepth,
			p.PermissionMode, allowedJSON, p.HarnessVersion, sessionID,
		)
		return err

	case rollout.TypeTurnContext:
		var p rollout.TurnContextPayload
		if err := json.Unmarshal(rec.Payload, &p); err != nil || p.TurnID == "" {
			return nil
		}
		startedAt := recMs
		if p.Timestamp != "" {
			startedAt = parseRolloutTimestampMs(p.Timestamp)
		}
		var maxOrd int64
		_ = tx.QueryRow(`SELECT COALESCE(MAX(ordinal), 0) FROM session_turns WHERE session_id = ?`, sessionID).Scan(&maxOrd)
		_, err := tx.Exec(
			`INSERT INTO session_turns (session_id, turn_id, ordinal, status, user_input, model, provider, cwd, harness_version, started_at, ended_at)
			 VALUES (?, ?, ?, 'in_progress', ?, ?, ?, ?, ?, ?, 0)
			 ON CONFLICT(session_id, turn_id) DO UPDATE SET
				user_input = CASE WHEN excluded.user_input != '' THEN excluded.user_input ELSE session_turns.user_input END,
				model = CASE WHEN excluded.model != '' THEN excluded.model ELSE session_turns.model END,
				provider = CASE WHEN excluded.provider != '' THEN excluded.provider ELSE session_turns.provider END,
				cwd = CASE WHEN excluded.cwd != '' THEN excluded.cwd ELSE session_turns.cwd END,
				harness_version = CASE WHEN excluded.harness_version != '' THEN excluded.harness_version ELSE session_turns.harness_version END`,
			sessionID, p.TurnID, maxOrd+1, p.UserInput, p.Model, p.Provider, p.Cwd, p.HarnessVersion, startedAt,
		)
		if err != nil {
			return err
		}
		if p.HarnessVersion != "" {
			if _, err := tx.Exec(`UPDATE sessions SET harness_version = ? WHERE id = ?`, p.HarnessVersion, sessionID); err != nil {
				return err
			}
		}
		if preview := trimPreview(p.UserInput); preview != "" {
			if _, err := tx.Exec(
				`UPDATE sessions SET
					first_user_message = CASE WHEN first_user_message = '' THEN ? ELSE first_user_message END,
					preview = ?,
					time_updated = MAX(time_updated, ?),
					recency_at = MAX(recency_at, ?)
				 WHERE id = ?`,
				preview, preview, startedAt, startedAt, sessionID,
			); err != nil {
				return err
			}
		}
		return nil

	case rollout.TypeResponseItem:
		var p rollout.ResponseItemPayload
		if err := json.Unmarshal(rec.Payload, &p); err != nil || p.ItemID == "" {
			return nil
		}
		turnID := p.TurnID
		if turnID == "" {
			_ = tx.QueryRow(`SELECT turn_id FROM session_turns WHERE session_id = ? ORDER BY ordinal DESC LIMIT 1`, sessionID).Scan(&turnID)
		}
		var maxOrd int64
		_ = tx.QueryRow(`SELECT COALESCE(MAX(ordinal), 0) FROM session_items WHERE session_id = ? AND turn_id = ?`, sessionID, turnID).Scan(&maxOrd)
		isErrInt := 0
		if p.IsError {
			isErrInt = 1
		}
		_, err := tx.Exec(
			`INSERT INTO session_items (
				session_id, turn_id, message_id, item_id, ordinal, rollout_ordinal,
				role, item_type, call_id, name, content, input, output, is_error, duration_ms, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(session_id, item_id) DO UPDATE SET
				turn_id = CASE WHEN excluded.turn_id != '' THEN excluded.turn_id ELSE session_items.turn_id END,
				content = CASE WHEN excluded.content != '' THEN excluded.content ELSE session_items.content END,
				output = CASE WHEN excluded.output != '' THEN excluded.output ELSE session_items.output END,
				is_error = excluded.is_error`,
			sessionID, turnID, p.MessageID, p.ItemID, maxOrd+1, rec.Ordinal,
			p.Role, p.ItemType, p.CallID, p.Name, p.Content, p.Input, p.Output, isErrInt, p.DurationMs, recMs,
		)
		if err != nil {
			return err
		}
		if p.Role == "user" && p.ItemType == "message" && p.Content != "" {
			if preview := trimPreview(p.Content); preview != "" {
				if _, err := tx.Exec(
					`UPDATE sessions SET
						first_user_message = CASE WHEN first_user_message = '' THEN ? ELSE first_user_message END,
						preview = ?,
						time_updated = MAX(time_updated, ?),
						recency_at = MAX(recency_at, ?)
					 WHERE id = ?`,
					preview, preview, recMs, recMs, sessionID,
				); err != nil {
					return err
				}
			}
		} else if p.Role == "assistant" && p.ItemType == "message" && p.Content != "" {
			if preview := trimPreview(p.Content); preview != "" {
				if _, err := tx.Exec(`UPDATE sessions SET preview = ?, time_updated = MAX(time_updated, ?), recency_at = MAX(recency_at, ?) WHERE id = ?`, preview, recMs, recMs, sessionID); err != nil {
					return err
				}
			}
		}
		return nil

	case rollout.TypeEventMsg:
		var p rollout.EventMsgPayload
		if err := json.Unmarshal(rec.Payload, &p); err != nil {
			return nil
		}
		switch p.EventType {
		case "turn_completed", "turn_aborted", "turn_reverted":
			status := strings.TrimPrefix(p.EventType, "turn_")
			if p.Status != "" {
				status = p.Status
			}
			if p.TurnID != "" {
				_, err := tx.Exec(
					`UPDATE session_turns SET status = ?, ended_at = ? WHERE session_id = ? AND turn_id = ?`,
					status, recMs, sessionID, p.TurnID,
				)
				return err
			}
		case "archived":
			_, err := tx.Exec(`UPDATE sessions SET archived = 1, archived_at = CASE WHEN archived_at = 0 THEN ? ELSE archived_at END WHERE id = ?`, recMs, sessionID)
			return err
		case "unarchived":
			_, err := tx.Exec(`UPDATE sessions SET archived = 0, archived_at = 0 WHERE id = ?`, sessionID)
			return err
		case "pinned":
			_, err := tx.Exec(`UPDATE sessions SET is_pinned = 1 WHERE id = ?`, sessionID)
			return err
		case "session_permissions":
			mode, _ := p.Data["permission_mode"].(string)
			allowedJSON, _ := p.Data["session_allowed_tools"].(string)
			if allowedJSON == "" {
				if rawSlice, ok := p.Data["session_allowed_tools"].([]any); ok {
					var toolsList []string
					for _, item := range rawSlice {
						if s, ok := item.(string); ok {
							toolsList = append(toolsList, s)
						}
					}
					allowedJSON = encodeAllowedTools(toolsList)
				}
			}
			_, err := tx.Exec(`UPDATE sessions SET permission_mode = ?, session_allowed_tools = ? WHERE id = ?`, mode, allowedJSON, sessionID)
			return err
		case "unpinned":
			_, err := tx.Exec(`UPDATE sessions SET is_pinned = 0 WHERE id = ?`, sessionID)
			return err
		case "title_changed":
			title := p.Message
			if title == "" {
				title, _ = p.Data["title"].(string)
			}
			if title != "" {
				_, err := tx.Exec(`UPDATE sessions SET title = ?, time_updated = MAX(time_updated, ?) WHERE id = ?`, title, recMs, sessionID)
				return err
			}
		case "messages_truncated":
			cutoffMsg, _ := p.Data["cutoff_message_id"].(string)
			var cutoff int64
			if cutoffMsg != "" {
				if err := tx.QueryRow(`SELECT rowid FROM messages WHERE id = ? AND session_id = ?`, cutoffMsg, sessionID).Scan(&cutoff); err != nil {
					return nil
				}
			}
			if _, err := tx.Exec(`DELETE FROM session_items WHERE session_id = ? AND message_id IN (SELECT id FROM messages WHERE session_id = ? AND rowid > ?)`, sessionID, sessionID, cutoff); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM parts WHERE session_id = ? AND message_id IN (SELECT id FROM messages WHERE session_id = ? AND rowid > ?)`, sessionID, sessionID, cutoff); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM messages WHERE session_id = ? AND rowid > ?`, sessionID, cutoff); err != nil {
				return err
			}
		}
		return nil

	case rollout.TypeCompacted:
		var p rollout.CompactedPayload
		if err := json.Unmarshal(rec.Payload, &p); err != nil {
			return nil
		}
		itemID := fmt.Sprintf("compact_%s", p.SummaryMessageID)
		if p.SummaryMessageID == "" {
			itemID = fmt.Sprintf("compact_%d", rec.Ordinal)
		}
		var maxOrd int64
		_ = tx.QueryRow(`SELECT COALESCE(MAX(ordinal), 0) FROM session_items WHERE session_id = ?`, sessionID).Scan(&maxOrd)
		_, err := tx.Exec(
			`INSERT OR IGNORE INTO session_items (
				session_id, turn_id, message_id, item_id, ordinal, rollout_ordinal,
				role, item_type, content, created_at
			) VALUES (?, '', ?, ?, ?, ?, 'system', 'summary', ?, ?)`,
			sessionID, p.SummaryMessageID, itemID, maxOrd+1, rec.Ordinal, p.Summary, recMs,
		)
		return err

	case rollout.TypeSubagentSpawn:
		var p rollout.SubagentSpawnPayload
		if err := json.Unmarshal(rec.Payload, &p); err != nil || p.ChildSessionID == "" {
			return nil
		}
		status := p.Status
		if status == "" {
			status = "running"
		}
		depth := p.Depth
		if depth <= 0 {
			depth = 1
		}
		_, err := tx.Exec(
			`INSERT INTO session_spawn_edges (parent_session_id, parent_turn_id, child_session_id, agent_role, agent_nickname, depth, status, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(child_session_id) DO UPDATE SET
				status = excluded.status,
				updated_at = excluded.updated_at`,
			p.ParentSessionID, p.ParentTurnID, p.ChildSessionID, p.AgentRole, p.AgentNickname, depth, status, recMs, recMs,
		)
		return err
	}
	return nil
}
