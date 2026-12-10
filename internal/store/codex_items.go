package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

func partToRolloutPayload(turnID, msgID string, role schema.Role, idx int, p schema.Part) rollout.ResponseItemPayload {
	itemID := p.ID
	if itemID == "" {
		itemID = fmt.Sprintf("%s#%d", msgID, idx)
	}
	var itemType, inputStr, contentStr, nameStr string
	switch p.Type {
	case schema.PartContext:
		itemType = "context"
		contentStr = p.Text
	case schema.PartReasoning:
		itemType = "reasoning"
		contentStr = p.Text
	case schema.PartToolCall:
		itemType = "tool_call"
		nameStr = p.Tool
		if p.Args != nil {
			if raw, mErr := json.Marshal(p.Args); mErr == nil {
				inputStr = string(raw)
			}
		} else if p.InvalidArgs != "" {
			inputStr = p.InvalidArgs
		}
	case schema.PartToolResult:
		itemType = "tool_result"
		nameStr = p.Tool
	case schema.PartAttachment:
		itemType = "attachment"
		nameStr = p.Mime
		contentStr = p.Path
	case schema.PartFinish:
		itemType = "finish"
		contentStr = string(p.Reason)
	default:
		itemType = "message"
		contentStr = p.Text
	}
	return rollout.ResponseItemPayload{
		TurnID:    turnID,
		MessageID: msgID,
		ItemID:    itemID,
		Role:      string(role),
		ItemType:  itemType,
		CallID:    p.CallID,
		Name:      nameStr,
		Content:   contentStr,
		Input:     inputStr,
		Output:    p.Output,
		IsError:   p.IsError,
	}
}

func (s *Store) recordMessageToTurnAndRollout(msg *schema.Message) {
	if s == nil || msg == nil {
		return
	}
	turnID := s.ActiveTurnID(msg.SessionID)
	sess, err := s.GetSession(msg.SessionID)
	if err != nil {
		return
	}
	now := msg.TimeCreated
	if now == 0 {
		now = time.Now().UnixMilli()
	}

	if len(msg.Parts) == 0 {
		payload := rollout.ResponseItemPayload{
			TurnID:    turnID,
			MessageID: msg.ID,
			ItemID:    msg.ID + "#0",
			Role:      string(msg.Role),
			ItemType:  "message",
		}
		if sess.Ephemeral || sess.RolloutPath == "" {
			s.upsertSessionItemDirect(msg.SessionID, payload, now)
			return
		}
		_ = s.appendRolloutAndProject(msg.SessionID, rollout.TypeResponseItem, payload)
		return
	}

	for idx, p := range msg.Parts {
		payload := partToRolloutPayload(turnID, msg.ID, msg.Role, idx, p)
		if sess.Ephemeral || sess.RolloutPath == "" {
			s.upsertSessionItemDirect(msg.SessionID, payload, now)
			continue
		}
		_ = s.appendRolloutAndProject(msg.SessionID, rollout.TypeResponseItem, payload)
	}
}

func (s *Store) upsertSessionItemDirect(sessionID string, p rollout.ResponseItemPayload, createdAt int64) {
	tx, err := s.db.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`UPDATE sessions SET time_updated = MAX(time_updated, ?), recency_at = MAX(recency_at, ?) WHERE id = ?`, createdAt, createdAt, sessionID); err != nil {
		return
	}
	var maxOrd int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(ordinal), 0) FROM session_items WHERE session_id = ? AND turn_id = ?`, sessionID, p.TurnID).Scan(&maxOrd); err != nil {
		return
	}
	isErr := 0
	if p.IsError {
		isErr = 1
	}
	if _, err := tx.Exec(
		`INSERT INTO session_items (
			session_id, turn_id, message_id, item_id, ordinal, rollout_ordinal,
			role, item_type, call_id, name, content, input, output, is_error, duration_ms, created_at
		) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, item_id) DO UPDATE SET
			turn_id = CASE WHEN excluded.turn_id != '' THEN excluded.turn_id ELSE session_items.turn_id END,
			content = CASE WHEN excluded.content != '' THEN excluded.content ELSE session_items.content END,
			output = CASE WHEN excluded.output != '' THEN excluded.output ELSE session_items.output END,
			is_error = excluded.is_error`,
		sessionID, p.TurnID, p.MessageID, p.ItemID, maxOrd+1,
		p.Role, p.ItemType, p.CallID, p.Name, p.Content, p.Input, p.Output, isErr, p.DurationMs, createdAt,
	); err != nil {
		return
	}
	_ = tx.Commit()
}

// ListItems returns a paginated page of projected items for sessionID (optionally filtered to turnID).
func (s *Store) ListItems(sessionID, turnID string, limit, offset int) (*schema.ItemPage, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	_, _ = s.ProjectSession(sessionID)

	var total int64
	var rows *sql.Rows
	var err error
	if turnID != "" {
		if err = s.db.QueryRow(`SELECT COUNT(*) FROM session_items WHERE session_id = ? AND turn_id = ?`, sessionID, turnID).Scan(&total); err != nil {
			return nil, err
		}
		rows, err = s.db.Query(
			`SELECT session_id, turn_id, message_id, item_id, ordinal, rollout_ordinal, role, item_type, call_id, name, content, input, output, is_error, duration_ms, created_at
			 FROM session_items WHERE session_id = ? AND turn_id = ? ORDER BY ordinal ASC LIMIT ? OFFSET ?`,
			sessionID, turnID, limit, offset,
		)
	} else {
		if err = s.db.QueryRow(`SELECT COUNT(*) FROM session_items WHERE session_id = ?`, sessionID).Scan(&total); err != nil {
			return nil, err
		}
		rows, err = s.db.Query(
			`SELECT session_id, turn_id, message_id, item_id, ordinal, rollout_ordinal, role, item_type, call_id, name, content, input, output, is_error, duration_ms, created_at
			 FROM session_items WHERE session_id = ? ORDER BY rollout_ordinal ASC, ordinal ASC, created_at ASC LIMIT ? OFFSET ?`,
			sessionID, limit, offset,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []*schema.SessionItem
	for rows.Next() {
		var it schema.SessionItem
		var isErr int
		if err := rows.Scan(
			&it.SessionID, &it.TurnID, &it.MessageID, &it.ItemID, &it.Ordinal, &it.RolloutOrdinal,
			&it.Role, &it.ItemType, &it.CallID, &it.Name, &it.Content, &it.Input, &it.Output, &isErr, &it.DurationMs, &it.CreatedAt,
		); err != nil {
			return nil, err
		}
		it.IsError = isErr != 0
		items = append(items, &it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &schema.ItemPage{
		SessionID: sessionID,
		TurnID:    turnID,
		Total:     total,
		Offset:    offset,
		Limit:     limit,
		Items:     items,
	}, nil
}
