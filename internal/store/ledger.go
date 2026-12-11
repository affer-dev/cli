package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

// sessionMu returns the per-session serialization mutex so concurrent appends,
// repairs, truncations, projections, and file snapshots on the same session
// never interleave across SQLite and the append-only rollout ledger.
func (s *Store) sessionMu(sessionID string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessMu == nil {
		s.sessMu = make(map[string]*sync.Mutex)
	}
	m, ok := s.sessMu[sessionID]
	if !ok {
		m = &sync.Mutex{}
		s.sessMu[sessionID] = m
	}
	return m
}

// appendMessageLedger persists msg using a rollout-first ledger for durable
// file-backed sessions:
//  1. Reconciles any unprojected complete ledger records (ignoring torn tails).
//  2. Appends all response_item records for msg to the append-only rollout JSONL.
//  3. Commits messages, parts, projected session_items, and the rollout cursor
//     in a single SQLite transaction.
//
// For ephemeral or legacy SQLite-only sessions (RolloutPath == ""), messages,
// parts, and session_items commit together in one SQLite transaction.
func (s *Store) appendMessageLedger(msg *schema.Message, writeRollout bool) error {
	if s == nil || msg == nil {
		return nil
	}
	mu := s.sessionMu(msg.SessionID)
	mu.Lock()
	defer mu.Unlock()

	return s.appendMessageLedgerLocked(msg, writeRollout)
}

func (s *Store) appendMessageLedgerLocked(msg *schema.Message, writeRollout bool) error {
	now := msg.TimeCreated
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	turnID := s.ActiveTurnID(msg.SessionID)

	var sess *schema.Session
	var err error
	if writeRollout {
		sess, err = s.GetSession(msg.SessionID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}

	payloads := buildMessagePayloads(turnID, msg)
	durableRollout := writeRollout && sess != nil && !sess.Ephemeral && sess.RolloutPath != "" && s.DataDir() != ""

	var appendedRecs []rollout.Record
	var nextOff, nextOrd int64

	if durableRollout {
		if _, err := s.reconcileSessionLocked(msg.SessionID); err != nil {
			return err
		}
		st, err := s.getOrInitProjectionState(msg.SessionID)
		if err != nil {
			return err
		}
		batchPayloads := make([]any, len(payloads))
		for i, payload := range payloads {
			batchPayloads[i] = payload
		}
		recs, nOrd, nOff, aerr := rollout.AppendRecordsBatch(sess.RolloutPath, st.NextRolloutOrdinal, rollout.TypeResponseItem, batchPayloads)
		if aerr != nil {
			return aerr
		}
		appendedRecs = recs
		nextOrd = nOrd
		nextOff = nOff
		if len(payloads) == 0 {
			nextOff = st.NextRolloutByteOffset
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := insertMessageAndPartsTx(tx, msg); err != nil {
		return err
	}

	if durableRollout {
		for _, rec := range appendedRecs {
			if err := projectRecordTx(tx, msg.SessionID, rec); err != nil {
				return err
			}
		}
		if err := updateProjectionCursorTx(tx, msg.SessionID, nextOff, nextOrd); err != nil {
			return err
		}
	} else if writeRollout && sess != nil {
		for _, payload := range payloads {
			if err := upsertSessionItemTx(tx, msg.SessionID, payload, now); err != nil {
				return err
			}
		}
	}

	return tx.Commit()
}

func buildMessagePayloads(turnID string, msg *schema.Message) []rollout.ResponseItemPayload {
	if len(msg.Parts) == 0 {
		return []rollout.ResponseItemPayload{{
			TurnID:    turnID,
			MessageID: msg.ID,
			ItemID:    msg.ID + "#0",
			Role:      string(msg.Role),
			ItemType:  "message",
		}}
	}
	out := make([]rollout.ResponseItemPayload, 0, len(msg.Parts))
	for idx, p := range msg.Parts {
		out = append(out, partToRolloutPayload(turnID, msg.ID, msg.Role, idx, p))
	}
	return out
}

func insertMessageAndPartsTx(tx *sql.Tx, msg *schema.Message) error {
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO messages(id, session_id, role, time_created) VALUES(?,?,?,?)`,
		msg.ID, msg.SessionID, string(msg.Role), msg.TimeCreated,
	); err != nil {
		return fmt.Errorf("store: append message: %w", err)
	}
	for i := range msg.Parts {
		p := msg.Parts[i]
		data, err := marshalPart(p)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO parts(id, message_id, session_id, type, call_id, data, time_created)
			 VALUES(?,?,?,?,?,?,?)`,
			p.ID, msg.ID, msg.SessionID, string(p.Type), nullString(p.CallID), data, p.Time,
		); err != nil {
			return fmt.Errorf("store: append part: %w", err)
		}
	}
	return nil
}

func upsertSessionItemTx(tx *sql.Tx, sessionID string, p rollout.ResponseItemPayload, createdAt int64) error {
	_, _ = tx.Exec(`UPDATE sessions SET time_updated = MAX(time_updated, ?), recency_at = MAX(recency_at, ?) WHERE id = ?`, createdAt, createdAt, sessionID)
	var maxOrd int64
	_ = tx.QueryRow(`SELECT COALESCE(MAX(ordinal), 0) FROM session_items WHERE session_id = ? AND turn_id = ?`, sessionID, p.TurnID).Scan(&maxOrd)
	isErr := 0
	if p.IsError {
		isErr = 1
	}
	_, err := tx.Exec(
		`INSERT OR REPLACE INTO session_items (
			session_id, turn_id, message_id, item_id, ordinal, rollout_ordinal,
			role, item_type, call_id, name, content, input, output, is_error, duration_ms, created_at
		) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, p.TurnID, p.MessageID, p.ItemID, maxOrd+1,
		p.Role, p.ItemType, p.CallID, p.Name, p.Content, p.Input, p.Output, isErr, p.DurationMs, createdAt,
	)
	return err
}

func updateProjectionCursorTx(tx *sql.Tx, sessionID string, nextOff, nextOrd int64) error {
	var totalTurns, totalItems int64
	_ = tx.QueryRow(`SELECT COUNT(*) FROM session_turns WHERE session_id = ?`, sessionID).Scan(&totalTurns)
	_ = tx.QueryRow(`SELECT COUNT(*) FROM session_items WHERE session_id = ?`, sessionID).Scan(&totalItems)
	now := time.Now().UnixMilli()
	_, err := tx.Exec(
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
	return err
}

// ReconcileSession tails any complete rollout ledger records written after the
// last SQLite projection cursor (safely ignoring any torn trailing line),
// projects turns/items/events, and idempotently materializes any missing
// messages/parts into SQLite.
func (s *Store) ReconcileSession(sessionID string) (*schema.ProjectionState, error) {
	mu := s.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	return s.reconcileSessionLocked(sessionID)
}

func (s *Store) reconcileSessionLocked(sessionID string) (*schema.ProjectionState, error) {
	sess, err := s.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	st, err := s.getOrInitProjectionState(sessionID)
	if err != nil {
		return nil, err
	}
	if sess.RolloutPath == "" || sess.Ephemeral {
		return st, nil
	}
	if _, err := rollout.RepairTornTail(sess.RolloutPath); err != nil {
		return nil, err
	}
	recs, nextOff, nextOrd, err := rollout.ReadFromOffset(sess.RolloutPath, st.NextRolloutByteOffset, st.NextRolloutOrdinal)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return nil, err
	}
	if len(recs) == 0 && nextOff == st.NextRolloutByteOffset && nextOrd == st.NextRolloutOrdinal {
		return st, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	for _, rec := range recs {
		if err := projectRecordTx(tx, sessionID, rec); err != nil {
			return nil, err
		}
		if rec.Type == rollout.TypeResponseItem {
			if err := materializeResponseItemTx(tx, sessionID, rec); err != nil {
				return nil, err
			}
		}
	}
	if err := updateProjectionCursorTx(tx, sessionID, nextOff, nextOrd); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.getOrInitProjectionState(sessionID)
}

// materializeResponseItemTx ensures a response_item record from the rollout
// ledger also exists in messages/parts (idempotently via INSERT OR IGNORE),
// closing the crash window where the rollout append succeeded before SQLite commit.
func materializeResponseItemTx(tx *sql.Tx, sessionID string, rec rollout.Record) error {
	var p rollout.ResponseItemPayload
	if err := json.Unmarshal(rec.Payload, &p); err != nil || p.MessageID == "" {
		return nil
	}
	role := schema.Role(p.Role)
	if role == "" {
		role = schema.RoleAssistant
	}
	recMs := parseRolloutTimestampMs(rec.Timestamp)
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO messages(id, session_id, role, time_created) VALUES(?,?,?,?)`,
		p.MessageID, sessionID, string(role), recMs,
	); err != nil {
		return err
	}
	ptID := p.ItemID
	if ptID == "" {
		ptID = fmt.Sprintf("%s#%d", p.MessageID, rec.Ordinal)
	}
	pt := rolloutPayloadToPart(ptID, p, recMs)
	data, err := marshalPart(pt)
	if err != nil {
		return err
	}
	_, err = tx.Exec(
		`INSERT OR IGNORE INTO parts(id, message_id, session_id, type, call_id, data, time_created)
		 VALUES(?,?,?,?,?,?,?)`,
		pt.ID, p.MessageID, sessionID, string(pt.Type), nullString(pt.CallID), data, pt.Time,
	)
	return err
}

func rolloutPayloadToPart(ptID string, p rollout.ResponseItemPayload, nowMs int64) schema.Part {
	switch p.ItemType {
	case "context":
		return schema.Part{ID: ptID, Type: schema.PartContext, Text: p.Content, Time: nowMs}
	case "reasoning":
		return schema.Part{ID: ptID, Type: schema.PartReasoning, Text: p.Content, Time: nowMs}
	case "tool_call":
		var parsedArgs any
		var invalidArgs string
		if p.Input != "" {
			if err := json.Unmarshal([]byte(p.Input), &parsedArgs); err != nil {
				parsedArgs = nil
				invalidArgs = p.Input
			}
		}
		return schema.Part{ID: ptID, Type: schema.PartToolCall, CallID: p.CallID, Tool: p.Name, Args: parsedArgs, InvalidArgs: invalidArgs, Time: nowMs}
	case "tool_result":
		return schema.Part{ID: ptID, Type: schema.PartToolResult, CallID: p.CallID, Tool: p.Name, Output: p.Output, IsError: p.IsError, Time: nowMs}
	case "attachment":
		return schema.Part{ID: ptID, Type: schema.PartAttachment, Path: p.Content, Mime: p.Name, Time: nowMs}
	case "finish":
		return schema.Part{ID: ptID, Type: schema.PartFinish, Reason: schema.FinishReason(p.Content), Time: nowMs}
	default:
		return schema.Part{ID: ptID, Type: schema.PartText, Text: p.Content, Time: nowMs}
	}
}
