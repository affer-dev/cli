package store

import (
	"database/sql"
	"fmt"

	"github.com/affer-dev/affer/internal/schema"
)

// AddUsage increments the session's cumulative token and cost counters.
// When updateLastInput is true, last_input_tokens is overwritten with
// the prompt count; otherwise it is left untouched.
func (s *Store) AddUsage(sessionID string, prompt, completion, cacheRead int64, cost float64, updateLastInput bool, cacheCreation ...int64) error {
	var cacheWrite int64
	if len(cacheCreation) > 0 {
		cacheWrite = cacheCreation[0]
	}
	return s.AddUsageRecord(sessionID, schema.Usage{
		Input:         int(prompt),
		Output:        int(completion),
		CacheRead:     int(cacheRead),
		CacheCreation: int(cacheWrite),
		Cost:          cost,
	}, updateLastInput)
}

// AddUsageRecord atomically adds one usage record to a session. PricingUnknown
// is sticky: once any round has unverified pricing, the session remains marked
// uncertain even when later rounds have known rates. When updateLastInput is
// true, last_input_tokens is replaced with the record's full context size.
func (s *Store) AddUsageRecord(sessionID string, usage schema.Usage, updateLastInput bool) error {
	if s == nil || s.db == nil || sessionID == "" {
		return nil
	}
	mu := s.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: add usage: %w", err)
	}
	defer tx.Rollback()
	unknown := 0
	if usage.PricingUnknown {
		unknown = 1
	}
	if updateLastInput {
		_, err = tx.Exec(`UPDATE sessions SET
			prompt_tokens = prompt_tokens + ?,
			completion_tokens = completion_tokens + ?,
			cache_read_tokens = cache_read_tokens + ?,
			cost = cost + ?,
			pricing_unknown = CASE WHEN pricing_unknown != 0 OR ? != 0 THEN 1 ELSE 0 END,
			last_input_tokens = ?
			WHERE id = ?`,
			usage.Input, usage.Output, usage.CacheRead, usage.Cost, unknown,
			usage.ContextTokens(), sessionID)
	} else {
		_, err = tx.Exec(`UPDATE sessions SET
			prompt_tokens = prompt_tokens + ?,
			completion_tokens = completion_tokens + ?,
			cache_read_tokens = cache_read_tokens + ?,
			cost = cost + ?,
			pricing_unknown = CASE WHEN pricing_unknown != 0 OR ? != 0 THEN 1 ELSE 0 END
			WHERE id = ?`,
			usage.Input, usage.Output, usage.CacheRead, usage.Cost, unknown, sessionID)
	}
	if err != nil {
		return fmt.Errorf("store: add usage: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: add usage: %w", err)
	}
	return nil
}

// SetLastInputTokens overwrites the session's last_input_tokens value.
func (s *Store) SetLastInputTokens(sessionID string, n int64) error {
	if s == nil || s.db == nil || sessionID == "" {
		return nil
	}
	mu := s.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	_, err := s.db.Exec(`UPDATE sessions SET last_input_tokens = ? WHERE id = ?`, n, sessionID)
	return err
}

// RepairTrailingToolCalls appends a synthetic user message with error
// tool_result parts for unmatched trailing tool_call parts: if the last
// message (by rowid) is an assistant message containing at least one
// tool_call, each unmatched call gets an isError tool_result. Idempotent:
// the last message being user (or having no tool_calls) is a no-op.
func (s *Store) RepairTrailingToolCalls(sessionID string, now int64) error {
	if s == nil || s.db == nil || sessionID == "" {
		return nil
	}
	mu := s.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var lastID, lastRole string
	err = tx.QueryRow(`SELECT id, role FROM messages WHERE session_id = ? ORDER BY rowid DESC LIMIT 1`, sessionID).Scan(&lastID, &lastRole)
	if err == sql.ErrNoRows {
		return nil // empty conversation: nothing to repair
	}
	if err != nil {
		return err
	}
	if lastRole != "assistant" {
		return nil
	}

	rows, err := tx.Query(`SELECT id, data FROM parts WHERE message_id = ? AND session_id = ? ORDER BY rowid`, lastID, sessionID)
	if err != nil {
		return err
	}
	var parts []schema.Part
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			rows.Close()
			return err
		}
		p, err := unmarshalPart(id, data)
		if err != nil {
			rows.Close()
			return err
		}
		parts = append(parts, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	// Collect tool_call parts not answered by a tool_result in this message.
	var calls []schema.Part
	answered := map[string]bool{}
	for _, p := range parts {
		if p.Type == schema.PartToolResult && p.CallID != "" {
			answered[p.CallID] = true
		}
	}
	for _, p := range parts {
		if p.Type == schema.PartToolCall && !answered[p.CallID] {
			if p.CallID != "" {
				answered[p.CallID] = true
			}
			calls = append(calls, p)
		}
	}
	if len(calls) == 0 {
		return nil
	}
	msg := &schema.Message{
		ID:          fmt.Sprintf("repair_%s_%s", sessionID, lastID),
		SessionID:   sessionID,
		Role:        schema.RoleUser,
		TimeCreated: now,
		Parts:       make([]schema.Part, 0, len(calls)),
	}
	for i, c := range calls {
		msg.Parts = append(msg.Parts, schema.Part{
			ID:      fmt.Sprintf("repair_part_%s_%s_%d", sessionID, lastID, i),
			Type:    schema.PartToolResult,
			CallID:  c.CallID,
			Tool:    c.Tool,
			Output:  "tool call was interrupted; no result recorded",
			IsError: true,
			Time:    now,
		})
	}
	_ = tx.Rollback()
	return s.appendMessageLedgerLocked(msg, true)
}
