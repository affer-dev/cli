package store

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

func (s *Store) setActiveTurn(sessionID, turnID string) {
	s.activeTurnsMu.Lock()
	defer s.activeTurnsMu.Unlock()
	if turnID == "" {
		delete(s.activeTurns, sessionID)
		return
	}
	if s.activeTurns == nil {
		s.activeTurns = make(map[string]string)
	}
	s.activeTurns[sessionID] = turnID
}

func (s *Store) clearActiveTurnIfMatch(sessionID, turnID string) {
	s.activeTurnsMu.Lock()
	defer s.activeTurnsMu.Unlock()
	if s.activeTurns == nil {
		return
	}
	if turnID == "" || s.activeTurns[sessionID] == turnID {
		delete(s.activeTurns, sessionID)
	}
}

// ActiveTurnID returns the in-progress turn ID for sessionID, if any.
func (s *Store) ActiveTurnID(sessionID string) string {
	s.activeTurnsMu.Lock()
	tid := s.activeTurns[sessionID]
	s.activeTurnsMu.Unlock()
	if tid != "" {
		return tid
	}

	_ = s.db.QueryRow(
		`SELECT turn_id FROM session_turns WHERE session_id = ? AND status = 'in_progress' ORDER BY ordinal DESC LIMIT 1`,
		sessionID,
	).Scan(&tid)
	return tid
}

func trimPreview(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= 160 {
		return s
	}
	cut := 157
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// TurnOptions carries metadata recorded when opening a conversation turn.
type TurnOptions struct {
	TurnID         string
	UserInput      string
	Model          string
	Provider       string
	Cwd            string
	HarnessVersion string
	DynamicTools   []string
}

// BeginTurn creates a new turn_context record for sessionID and marks it in_progress.
func (s *Store) BeginTurn(sessionID, turnID, userInput, model, provider, cwd string) error {
	return s.BeginTurnWithTools(sessionID, turnID, userInput, model, provider, cwd, nil)
}

// BeginTurnWithTools creates a new turn_context record including declared dynamic tools.
func (s *Store) BeginTurnWithTools(sessionID, turnID, userInput, model, provider, cwd string, dynamicTools []string) error {
	return s.BeginTurnWithContext(sessionID, TurnOptions{
		TurnID:       turnID,
		UserInput:    userInput,
		Model:        model,
		Provider:     provider,
		Cwd:          cwd,
		DynamicTools: dynamicTools,
	})
}

// BeginTurnWithContext creates a new turn_context record including dynamic tools and harness version.
func (s *Store) BeginTurnWithContext(sessionID string, opt TurnOptions) error {
	if s == nil || sessionID == "" {
		return nil
	}
	turnID := opt.TurnID
	if turnID == "" {
		turnID = NewUUIDv7()
	}

	now := time.Now().UTC()
	nowMs := now.UnixMilli()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var maxOrd int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(ordinal), 0) FROM session_turns WHERE session_id = ?`, sessionID).Scan(&maxOrd); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO session_turns (session_id, turn_id, ordinal, status, user_input, model, provider, cwd, harness_version, started_at, ended_at)
		 VALUES (?, ?, ?, 'in_progress', ?, ?, ?, ?, ?, ?, 0)
		 ON CONFLICT(session_id, turn_id) DO UPDATE SET
			user_input = CASE WHEN excluded.user_input != '' THEN excluded.user_input ELSE session_turns.user_input END,
			model = excluded.model,
			provider = excluded.provider,
			cwd = excluded.cwd,
			harness_version = CASE WHEN excluded.harness_version != '' THEN excluded.harness_version ELSE session_turns.harness_version END`,
		sessionID, turnID, maxOrd+1, opt.UserInput, opt.Model, opt.Provider, opt.Cwd, opt.HarnessVersion, nowMs,
	); err != nil {
		return err
	}
	if opt.HarnessVersion != "" {
		if _, err := tx.Exec(`UPDATE sessions SET harness_version = ? WHERE id = ?`, opt.HarnessVersion, sessionID); err != nil {
			return err
		}
	}
	if preview := trimPreview(opt.UserInput); preview != "" {
		if _, err := tx.Exec(
			`UPDATE sessions SET
				first_user_message = CASE WHEN first_user_message = '' THEN ? ELSE first_user_message END,
				preview = ?,
				time_updated = MAX(time_updated, ?),
				recency_at = MAX(recency_at, ?)
			 WHERE id = ?`,
			preview, preview, nowMs, nowMs, sessionID,
		); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.setActiveTurn(sessionID, turnID)

	return s.appendRolloutAndProject(sessionID, rollout.TypeTurnContext, rollout.TurnContextPayload{
		TurnID:         turnID,
		Cwd:            opt.Cwd,
		Model:          opt.Model,
		Provider:       opt.Provider,
		HarnessVersion: opt.HarnessVersion,
		UserInput:      opt.UserInput,
		DynamicTools:   opt.DynamicTools,
		Timestamp:      now.Format(time.RFC3339Nano),
	})
}

// CompleteTurn finalizes the active turn (completed | aborted | reverted).
func (s *Store) CompleteTurn(sessionID, turnID, status string) error {
	if s == nil || sessionID == "" {
		return nil
	}
	if turnID == "" {
		turnID = s.ActiveTurnID(sessionID)
	}
	if status == "" {
		status = "completed"
	}

	now := time.Now().UnixMilli()
	if turnID != "" {
		if _, err := s.db.Exec(
			`UPDATE session_turns SET status = ?, ended_at = ? WHERE session_id = ? AND turn_id = ?`,
			status, now, sessionID, turnID,
		); err != nil {
			return err
		}
	}
	s.clearActiveTurnIfMatch(sessionID, turnID)

	evType := "turn_" + status
	return s.appendRolloutAndProject(sessionID, rollout.TypeEventMsg, rollout.EventMsgPayload{
		TurnID:    turnID,
		EventType: evType,
		Status:    status,
	})
}

// RecordDynamicTools writes dynamic_tools metadata into the session rollout.
func (s *Store) RecordDynamicTools(sessionID string, tools []string) error {
	if s == nil || sessionID == "" || len(tools) == 0 {
		return nil
	}
	return s.appendRolloutAndProject(sessionID, rollout.TypeDynamicTools, rollout.DynamicToolsPayload{Tools: tools})
}

// ListTurns returns a paginated page of projected turns for sessionID.
func (s *Store) ListTurns(sessionID string, limit, offset int) (*schema.TurnPage, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	_, _ = s.ProjectSession(sessionID)

	var total int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM session_turns WHERE session_id = ?`, sessionID).Scan(&total); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(
		`SELECT session_id, turn_id, ordinal, status, user_input, model, provider, cwd, harness_version, started_at, ended_at
		 FROM session_turns WHERE session_id = ? ORDER BY ordinal ASC LIMIT ? OFFSET ?`,
		sessionID, limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var turns []*schema.SessionTurn
	for rows.Next() {
		var t schema.SessionTurn
		if err := rows.Scan(&t.SessionID, &t.TurnID, &t.Ordinal, &t.Status, &t.UserInput, &t.Model, &t.Provider, &t.Cwd, &t.HarnessVersion, &t.StartedAt, &t.EndedAt); err != nil {
			return nil, err
		}
		turns = append(turns, &t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &schema.TurnPage{
		SessionID: sessionID,
		Total:     total,
		Offset:    offset,
		Limit:     limit,
		Turns:     turns,
	}, nil
}
