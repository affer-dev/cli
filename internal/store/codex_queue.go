package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

// EnqueueItem adds a prompt item to queued_items for sessionID and bumps queued_session_revisions.
func (s *Store) EnqueueItem(sessionID, prompt, mode string) (*schema.QueuedItem, error) {
	prompt = strings.TrimSpace(prompt)
	if sessionID == "" {
		return nil, fmt.Errorf("session id required")
	}
	if prompt == "" {
		return nil, fmt.Errorf("queued prompt must not be empty")
	}
	if _, err := s.GetSession(sessionID); err != nil {
		return nil, err
	}
	if mode == "" {
		mode = "followup"
	}
	id := "q_" + NewUUIDv7()
	now := time.Now().UnixMilli()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rev, err := bumpQueueRevisionTx(tx, sessionID)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(
		`INSERT INTO queued_items (id, session_id, prompt, mode, status, revision, created_at, dispatched_at)
		 VALUES (?, ?, ?, ?, 'pending', ?, ?, 0)`,
		id, sessionID, prompt, mode, rev, now,
	)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &schema.QueuedItem{
		ID:        id,
		SessionID: sessionID,
		Prompt:    prompt,
		Mode:      mode,
		Status:    "pending",
		Revision:  rev,
		CreatedAt: now,
	}, nil
}

func bumpQueueRevisionTx(tx *sql.Tx, sessionID string) (int64, error) {
	_, err := tx.Exec(
		`INSERT INTO queued_session_revisions (session_id, revision) VALUES (?, 1)
		 ON CONFLICT(session_id) DO UPDATE SET revision = revision + 1`,
		sessionID,
	)
	if err != nil {
		return 0, err
	}
	var rev int64
	if err := tx.QueryRow(`SELECT revision FROM queued_session_revisions WHERE session_id = ?`, sessionID).Scan(&rev); err != nil {
		return 0, err
	}
	return rev, nil
}

// QueueRevision returns the current monotonic queue revision for sessionID.
func (s *Store) QueueRevision(sessionID string) (int64, error) {
	var rev int64
	err := s.db.QueryRow(`SELECT revision FROM queued_session_revisions WHERE session_id = ?`, sessionID).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return rev, err
}

// ListQueue returns queued items for sessionID (if status != "" filters by that status).
func (s *Store) ListQueue(sessionID, status string) ([]*schema.QueuedItem, error) {
	var rows *sql.Rows
	var err error
	if status != "" {
		rows, err = s.db.Query(
			`SELECT id, session_id, prompt, mode, status, revision, created_at, dispatched_at
			 FROM queued_items WHERE session_id = ? AND status = ? ORDER BY created_at ASC, revision ASC, rowid ASC`,
			sessionID, status,
		)
	} else {
		rows, err = s.db.Query(
			`SELECT id, session_id, prompt, mode, status, revision, created_at, dispatched_at
			 FROM queued_items WHERE session_id = ? ORDER BY created_at ASC, revision ASC, rowid ASC`,
			sessionID,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*schema.QueuedItem
	for rows.Next() {
		var qi schema.QueuedItem
		if err := rows.Scan(&qi.ID, &qi.SessionID, &qi.Prompt, &qi.Mode, &qi.Status, &qi.Revision, &qi.CreatedAt, &qi.DispatchedAt); err != nil {
			return nil, err
		}
		out = append(out, &qi)
	}
	return out, rows.Err()
}

// PopQueuedItem claims the oldest pending item for sessionID, transitions it to dispatched, and bumps revision.
func (s *Store) PopQueuedItem(sessionID string) (*schema.QueuedItem, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var qi schema.QueuedItem
	err = tx.QueryRow(
		`SELECT id, session_id, prompt, mode, status, revision, created_at, dispatched_at
		 FROM queued_items WHERE session_id = ? AND status = 'pending' ORDER BY created_at ASC, revision ASC, rowid ASC LIMIT 1`,
		sessionID,
	).Scan(&qi.ID, &qi.SessionID, &qi.Prompt, &qi.Mode, &qi.Status, &qi.Revision, &qi.CreatedAt, &qi.DispatchedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	rev, err := bumpQueueRevisionTx(tx, sessionID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(
		`UPDATE queued_items SET status = 'dispatched', dispatched_at = ?, revision = ? WHERE id = ?`,
		now, rev, qi.ID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	qi.Status = "dispatched"
	qi.DispatchedAt = now
	qi.Revision = rev
	return &qi, nil
}

// MarkQueuedDone marks a dispatched queued item as completed.
func (s *Store) MarkQueuedDone(itemID string) error {
	_, err := s.db.Exec(`UPDATE queued_items SET status = 'done' WHERE id = ? AND status = 'dispatched'`, itemID)
	return err
}

// CancelQueuedItem marks a pending queued item as cancelled.
func (s *Store) CancelQueuedItem(itemID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var sessID string
	_ = tx.QueryRow(`SELECT session_id FROM queued_items WHERE id = ?`, itemID).Scan(&sessID)
	res, err := tx.Exec(`UPDATE queued_items SET status = 'cancelled' WHERE id = ? AND status = 'pending'`, itemID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n > 0 && sessID != "" {
		if _, err := bumpQueueRevisionTx(tx, sessID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ClearQueue cancels all pending queued items for sessionID.
func (s *Store) ClearQueue(sessionID string) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE queued_items SET status = 'cancelled' WHERE session_id = ? AND status = 'pending'`, sessionID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		if _, err := bumpQueueRevisionTx(tx, sessionID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// UpsertSpawnEdge records a parent-child subagent spawn edge in SQLite and parent's rollout file.
func (s *Store) UpsertSpawnEdge(edge *schema.SpawnEdge) error {
	if s == nil || edge == nil || edge.ParentSessionID == "" || edge.ChildSessionID == "" {
		return nil
	}
	now := time.Now().UnixMilli()
	created := edge.CreatedAt
	if created == 0 {
		created = now
	}
	status := edge.Status
	if status == "" {
		status = "running"
	}
	depth := edge.Depth
	if depth <= 0 {
		depth = 1
	}
	_, err := s.db.Exec(
		`INSERT INTO session_spawn_edges (parent_session_id, parent_turn_id, child_session_id, agent_role, agent_nickname, depth, status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(child_session_id) DO UPDATE SET
			parent_session_id = excluded.parent_session_id,
			parent_turn_id = CASE WHEN excluded.parent_turn_id != '' THEN excluded.parent_turn_id ELSE session_spawn_edges.parent_turn_id END,
			agent_role = CASE WHEN excluded.agent_role != '' THEN excluded.agent_role ELSE session_spawn_edges.agent_role END,
			agent_nickname = CASE WHEN excluded.agent_nickname != '' THEN excluded.agent_nickname ELSE session_spawn_edges.agent_nickname END,
			status = excluded.status,
			updated_at = excluded.updated_at`,
		edge.ParentSessionID, edge.ParentTurnID, edge.ChildSessionID, edge.AgentRole, edge.AgentNickname, depth, status, created, now,
	)
	if err != nil {
		return err
	}
	_ = s.appendRolloutAndProject(edge.ParentSessionID, rollout.TypeSubagentSpawn, rollout.SubagentSpawnPayload{
		ParentSessionID: edge.ParentSessionID,
		ParentTurnID:    edge.ParentTurnID,
		ChildSessionID:  edge.ChildSessionID,
		AgentRole:       edge.AgentRole,
		AgentNickname:   edge.AgentNickname,
		Depth:           depth,
		Status:          status,
	})
	return nil
}

// ListSpawnChildren lists all subagent spawn edges originating from parentSessionID.
func (s *Store) ListSpawnChildren(parentSessionID string) ([]*schema.SpawnEdge, error) {
	rows, err := s.db.Query(
		`SELECT parent_session_id, parent_turn_id, child_session_id, agent_role, agent_nickname, depth, status, created_at, updated_at
		 FROM session_spawn_edges WHERE parent_session_id = ? ORDER BY created_at ASC`,
		parentSessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*schema.SpawnEdge
	for rows.Next() {
		var e schema.SpawnEdge
		if err := rows.Scan(&e.ParentSessionID, &e.ParentTurnID, &e.ChildSessionID, &e.AgentRole, &e.AgentNickname, &e.Depth, &e.Status, &e.CreatedAt, &e.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}
