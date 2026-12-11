package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

// ErrNotFound is returned when a requested row does not exist.
var ErrNotFound = errors.New("store: not found")

const sessionCols = sessionColsAll

func scanSession(row interface{ Scan(...any) error }) (*schema.Session, error) {
	return scanSessionFull(row)
}

// CreateSession inserts a session. If a session with the same explicit
// ID already exists, the existing row is returned instead (idempotent).
func (s *Store) CreateSession(sess *schema.Session) (*schema.Session, error) {
	if sess.ID == "" {
		sess.ID = NewUUIDv7()
	}
	if sess.SessionID == "" {
		if sess.ParentSessionID != "" {
			if parent, err := s.GetSession(sess.ParentSessionID); err == nil && parent.SessionID != "" {
				sess.SessionID = parent.SessionID
			} else {
				sess.SessionID = sess.ParentSessionID
			}
		} else {
			sess.SessionID = sess.ID
		}
	}
	if sess.HistoryMode == "" {
		sess.HistoryMode = "paginated"
	}
	if sess.RecencyAt == 0 {
		sess.RecencyAt = sess.TimeUpdated
	}
	if !sess.Ephemeral && sess.RolloutPath == "" && s.DataDir() != "" {
		created := time.Now().UTC()
		if sess.TimeCreated > 0 {
			created = time.UnixMilli(sess.TimeCreated).UTC()
		}
		base := paths.SessionsDir(s.DataDir())
		if sess.Archived {
			base = paths.ArchivedSessionsDir(s.DataDir())
		}
		sess.RolloutPath = rollout.NewRolloutPath(base, sess.ID, created)
	}
	archVal, pinVal, ephVal := 0, 0, 0
	if sess.Archived {
		archVal = 1
	}
	if sess.IsPinned {
		pinVal = 1
	}
	if sess.Ephemeral {
		ephVal = 1
	}
	allowedJSON := encodeAllowedTools(sess.SessionAllowedTools)
	if _, err := s.db.Exec(`INSERT INTO sessions(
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
		sess.ID, nullString(sess.ParentID), sess.Title, sess.ProjectDir,
		sess.TimeCreated, sess.TimeUpdated,
		nullString(sess.ParentSessionID), nullString(sess.SummaryMessageID), nullString(sess.Model),
		sess.PromptTokens, sess.CompletionTokens, sess.CacheReadTokens, sess.Cost, boolInt(sess.PricingUnknown),
		nullInt64(sess.FinishedAt), nullString(sess.TodosJSON), sess.LastInputTokens,
		sess.SessionID, sess.ForkedFromID, sess.RolloutPath, sess.HistoryMode,
		sess.Source, sess.Originator, sess.CLIVersion, sess.FirstUserMessage, sess.Preview,
		archVal, sess.ArchivedAt, pinVal, sess.RecencyAt,
		sess.GitBranch, sess.GitSHA, sess.AgentRole, sess.AgentNickname, sess.AgentDepth, ephVal,
		sess.PermissionMode, allowedJSON, sess.HarnessVersion); err != nil {
		if existing, gerr := s.GetSession(sess.ID); gerr == nil {
			return existing, nil
		}
		return nil, fmt.Errorf("store: create session: %w", err)
	}
	if !sess.Ephemeral && sess.RolloutPath != "" && s.DataDir() != "" {
		created := time.UnixMilli(sess.TimeCreated).UTC()
		if sess.TimeCreated == 0 {
			created = time.Now().UTC()
		}
		_ = s.appendRolloutAndProject(sess.ID, rollout.TypeSessionMeta, rollout.SessionMetaPayload{
			ID:                  sess.ID,
			SessionID:           sess.SessionID,
			ForkedFromID:        sess.ForkedFromID,
			ParentID:            sess.ParentID,
			ParentSessionID:     sess.ParentSessionID,
			Title:               sess.Title,
			Timestamp:           created.Format(time.RFC3339Nano),
			Cwd:                 sess.ProjectDir,
			Originator:          sess.Originator,
			CLIVersion:          sess.CLIVersion,
			Source:              sess.Source,
			Model:               sess.Model,
			GitBranch:           sess.GitBranch,
			GitSHA:              sess.GitSHA,
			AgentRole:           sess.AgentRole,
			AgentNickname:       sess.AgentNickname,
			AgentDepth:          sess.AgentDepth,
			PermissionMode:      sess.PermissionMode,
			SessionAllowedTools: decodeAllowedTools(allowedJSON),
			HarnessVersion:      sess.HarnessVersion,
		})
		s.syncSessionIndex(sess)
	}
	return sess, nil
}

// GetSession returns the session with the given ID.
func (s *Store) GetSession(id string) (*schema.Session, error) {
	row := s.db.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE id = ?`, id)
	sess, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sess, err
}

// ListSessions returns active (non-archived, non-ephemeral) sessions for a project
// ordered by is_pinned desc, recency_at desc, time_updated desc. If all is false,
// at most limit sessions are returned.
func (s *Store) ListSessions(projectDir string, limit int, all bool) ([]*schema.Session, error) {
	q := `SELECT ` + sessionCols + ` FROM sessions WHERE project_dir = ? AND archived = 0 AND ephemeral = 0 ORDER BY is_pinned DESC, COALESCE(NULLIF(recency_at, 0), time_updated) DESC, time_updated DESC, id DESC`
	args := []any{projectDir}
	if !all && limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*schema.Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// ListAllSessions returns active (non-archived, non-ephemeral) sessions across all
// projects ordered by is_pinned desc, recency_at desc, time_updated desc.
func (s *Store) ListAllSessions(limit int) ([]*schema.Session, error) {
	q := `SELECT ` + sessionCols + ` FROM sessions WHERE archived = 0 AND ephemeral = 0 ORDER BY is_pinned DESC, COALESCE(NULLIF(recency_at, 0), time_updated) DESC, time_updated DESC, id DESC`
	var args []any
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*schema.Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// HasMessages reports whether sessionID has at least one persisted message row.
func (s *Store) HasMessages(sessionID string) (bool, error) {
	var exists int
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE session_id = ?)`, sessionID).Scan(&exists)
	return exists == 1, err
}

// ListConversationSessions returns active (non-archived, non-ephemeral) sessions
// that have at least one persisted conversation message, ordered by is_pinned desc,
// recency_at desc, time_updated desc.
func (s *Store) ListConversationSessions(projectDir string, limit int, allProjects bool) ([]*schema.Session, error) {
	where := `WHERE archived = 0 AND ephemeral = 0 AND EXISTS (SELECT 1 FROM messages m WHERE m.session_id = sessions.id)`
	var args []any
	if !allProjects {
		where += ` AND project_dir = ?`
		args = append(args, projectDir)
	}
	q := `SELECT ` + sessionCols + ` FROM sessions ` + where + ` ORDER BY is_pinned DESC, COALESCE(NULLIF(recency_at, 0), time_updated) DESC, time_updated DESC, id DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*schema.Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// ListChildSessions returns all direct child sessions (e.g. subagents) of
// parentID ordered chronologically by creation time.
func (s *Store) ListChildSessions(parentID string) ([]*schema.Session, error) {
	if strings.TrimSpace(parentID) == "" {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT `+sessionCols+` FROM sessions WHERE parent_id = ? ORDER BY time_created ASC, id ASC`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*schema.Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// UpdateSessionTouch bumps time_updated and recency_at to now.
func (s *Store) UpdateSessionTouch(id string, now int64) error {
	_, err := s.db.Exec(`UPDATE sessions SET time_updated = ?, recency_at = MAX(recency_at, ?) WHERE id = ?`, now, now, id)
	return err
}

// SetTitle sets the session title, touches recency, and syncs session_index.jsonl.
func (s *Store) SetTitle(id, title string, now int64) error {
	if _, err := s.db.Exec(`UPDATE sessions SET title = ?, time_updated = ?, recency_at = MAX(recency_at, ?) WHERE id = ?`, title, now, now, id); err != nil {
		return err
	}
	if sess, err := s.GetSession(id); err == nil {
		s.syncSessionIndex(sess)
		_ = s.appendRolloutAndProject(id, rollout.TypeEventMsg, rollout.EventMsgPayload{
			EventType: "title_changed",
			Message:   title,
		})
	}
	return nil
}

// SetSessionMeta updates summary/model/todos/finished fields.
func (s *Store) SetSessionMeta(id string, summaryMessageID, model, todosJSON string, finishedAt int64) error {
	_, err := s.db.Exec(`UPDATE sessions SET
		summary_message_id = ?, model = ?, todos_json = ?, finished_at = ?
		WHERE id = ?`,
		nullString(summaryMessageID), nullString(model), nullString(todosJSON),
		nullInt64(finishedAt), id)
	return err
}

// SetSessionModel updates only the session's active model.
func (s *Store) SetSessionModel(id, model string) error {
	_, err := s.db.Exec(`UPDATE sessions SET model = ? WHERE id = ?`, nullString(model), id)
	return err
}

// SetSessionTodos updates only the session's todos_json column.
// SetSessionTodos updates only the session's todos_json column.
func (s *Store) SetSessionTodos(id, todosJSON string) error {
	_, err := s.db.Exec(`UPDATE sessions SET todos_json = ? WHERE id = ?`, nullString(todosJSON), id)
	return err
}

// SetSessionPermissions updates only the session's persisted permission mode and
// session-scoped tool allowances, recording the transition in the rollout log.
func (s *Store) SetSessionPermissions(id, mode string, allowedTools []string) error {
	allowedJSON := encodeAllowedTools(allowedTools)
	res, err := s.db.Exec(`UPDATE sessions SET permission_mode = ?, session_allowed_tools = ? WHERE id = ?`, mode, allowedJSON, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	_ = s.appendRolloutAndProject(id, rollout.TypeEventMsg, rollout.EventMsgPayload{
		EventType: "session_permissions",
		Status:    mode,
		Data: map[string]any{
			"permission_mode":       mode,
			"session_allowed_tools": allowedJSON,
		},
	})
	return nil
}

func encodeAllowedTools(allowed []string) string {
	if len(allowed) == 0 {
		return ""
	}
	seen := make(map[string]bool, len(allowed))
	norm := make([]string, 0, len(allowed))
	for _, t := range allowed {
		k := strings.ToLower(strings.TrimSpace(t))
		if k != "" && !seen[k] {
			seen[k] = true
			norm = append(norm, k)
		}
	}
	if len(norm) == 0 {
		return ""
	}
	sort.Strings(norm)
	b, err := json.Marshal(norm)
	if err != nil {
		return ""
	}
	return string(b)
}

func decodeAllowedTools(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SetSessionFinishedAt updates only the session's finished_at timestamp.
func (s *Store) SetSessionFinishedAt(id string, finishedAt int64) error {
	_, err := s.db.Exec(`UPDATE sessions SET finished_at = ? WHERE id = ?`, nullInt64(finishedAt), id)
	return err
}

// SetSessionSummary updates only the session's summary_message_id column and records compaction on rollout.
func (s *Store) SetSessionSummary(id, summaryMessageID string) error {
	if _, err := s.db.Exec(`UPDATE sessions SET summary_message_id = ? WHERE id = ?`, nullString(summaryMessageID), id); err != nil {
		return err
	}
	if summaryMessageID != "" {
		_ = s.appendRolloutAndProject(id, rollout.TypeCompacted, rollout.CompactedPayload{
			SummaryMessageID: summaryMessageID,
		})
	}
	return nil
}

// descendantIDs returns the transitive set of session IDs descending
// from rootID, following parent_id, parent_session_id, and session_spawn_edges.
func descendantIDs(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, rootID string) (map[string]bool, error) {
	ids := map[string]bool{rootID: true}
	frontier := []string{rootID}
	for len(frontier) > 0 {
		next := []string{}
		for _, id := range frontier {
			rows, err := q.Query(
				`SELECT id FROM sessions WHERE parent_id = ? OR parent_session_id = ?
				 UNION
				 SELECT child_session_id FROM session_spawn_edges WHERE parent_session_id = ?`,
				id, id, id,
			)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var child string
				if err := rows.Scan(&child); err != nil {
					rows.Close()
					return nil, err
				}
				if !ids[child] {
					ids[child] = true
					next = append(next, child)
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
		frontier = next
	}
	return ids, nil
}

// DeleteSession recursively deletes the session and all descendants
// (their parts, messages, files, projection/queue rows, rollout files, and session rows) in one transaction.
func (s *Store) DeleteSession(id string) error {
	var rolloutPaths []string
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	ids, err := descendantIDs(tx, id)
	if err != nil {
		tx.Rollback()
		return err
	}
	for sid := range ids {
		var rp sql.NullString
		_ = tx.QueryRow(`SELECT rollout_path FROM sessions WHERE id = ?`, sid).Scan(&rp)
		if rp.String != "" {
			rolloutPaths = append(rolloutPaths, rp.String)
		}
		for _, q := range []string{
			`DELETE FROM parts WHERE session_id = ?`,
			`DELETE FROM messages WHERE session_id = ?`,
			`DELETE FROM files WHERE session_id = ?`,
			`DELETE FROM session_turns WHERE session_id = ?`,
			`DELETE FROM session_items WHERE session_id = ?`,
			`DELETE FROM session_projection_state WHERE session_id = ?`,
			`DELETE FROM queued_items WHERE session_id = ?`,
			`DELETE FROM queued_session_revisions WHERE session_id = ?`,
			`DELETE FROM session_spawn_edges WHERE parent_session_id = ? OR child_session_id = ?`,
			`DELETE FROM rollout_migration_state WHERE session_id = ?`,
			`DELETE FROM sessions WHERE id = ?`,
		} {
			var execErr error
			if strings.Contains(q, "parent_session_id = ? OR child_session_id = ?") {
				_, execErr = tx.Exec(q, sid, sid)
			} else {
				_, execErr = tx.Exec(q, sid)
			}
			if execErr != nil {
				tx.Rollback()
				return fmt.Errorf("store: delete session %s: %w", sid, execErr)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, _ = s.PruneOrphanFileBlobs()
	for _, rp := range rolloutPaths {
		_ = os.Remove(rp)
	}
	return nil
}

// History returns the session messages ordered by insertion (rowid).
// When the session has a summary_message_id and includeBeforeSummary is
// false, messages before the summary message are excluded.
func (s *Store) History(sessionID string, includeBeforeSummary bool) ([]schema.Message, error) {
	sess, err := s.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT rowid, id, role, time_created FROM messages WHERE session_id = ? ORDER BY rowid`, sessionID)
	if err != nil {
		return nil, err
	}
	type rowMeta struct {
		id    string
		role  schema.Role
		ts    int64
		rowid int64
	}
	var metas []rowMeta
	for rows.Next() {
		var m rowMeta
		if err := rows.Scan(&m.rowid, &m.id, &m.role, &m.ts); err != nil {
			rows.Close()
			return nil, err
		}
		metas = append(metas, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if sess.SummaryMessageID != "" && !includeBeforeSummary {
		for i, m := range metas {
			if m.id == sess.SummaryMessageID {
				metas = metas[i:]
				break
			}
		}
	}

	if len(metas) == 0 {
		return nil, nil
	}

	// Fetch every kept message's parts in one query instead of one query
	// per message. Parts are only ever appended with new messages, so
	// parts.rowid order matches message order; grouping by message_id
	// preserves each message's internal part order.
	cutoff := metas[0].rowid
	partRows, err := s.db.Query(`SELECT message_id, id, data FROM parts
		WHERE session_id = ? AND message_id IN
			(SELECT id FROM messages WHERE session_id = ? AND rowid >= ?)
		ORDER BY rowid`, sessionID, sessionID, cutoff)
	if err != nil {
		return nil, err
	}
	partsByMsg := make(map[string][]schema.Part, len(metas))
	for partRows.Next() {
		var msgID, id, data string
		if err := partRows.Scan(&msgID, &id, &data); err != nil {
			partRows.Close()
			return nil, err
		}
		p, err := unmarshalPart(id, data)
		if err != nil {
			partRows.Close()
			return nil, err
		}
		partsByMsg[msgID] = append(partsByMsg[msgID], p)
	}
	if err := partRows.Err(); err != nil {
		partRows.Close()
		return nil, err
	}
	partRows.Close()

	out := make([]schema.Message, 0, len(metas))
	for _, m := range metas {
		out = append(out, schema.Message{
			ID: m.id, SessionID: sessionID, Role: m.role, TimeCreated: m.ts,
			Parts: partsByMsg[m.id],
		})
	}
	return out, nil
}

// MessageCount returns the total number of stored messages for a session,
// including any before the compaction summary. It is a cheap change
// detector for callers that cache History results.
func (s *Store) MessageCount(sessionID string) (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id = ?`, sessionID).Scan(&n)
	return n, err
}

// LatestMessageID returns the ID of the most recently appended message in a
// session (matching History's rowid ordering), or "" when the session has no
// messages or does not exist.
func (s *Store) LatestMessageID(sessionID string) (string, error) {
	var id string
	err := s.db.QueryRow(
		`SELECT id FROM messages WHERE session_id = ? ORDER BY rowid DESC LIMIT 1`,
		sessionID,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// AppendMessage persists a message and its parts via the unified rollout-first
// session ledger (single SQLite transaction for messages, parts, and projection).
func (s *Store) AppendMessage(msg *schema.Message) error {
	return s.appendMessageLedger(msg, true)
}

func (s *Store) appendMessageInternal(msg *schema.Message, writeRollout bool) error {
	return s.appendMessageLedger(msg, writeRollout)
}

// DeleteMessagesAfter truncates messages (and their parts) after the
// given message id; the message itself is kept. If messageID is empty,
// all messages are removed.
func (s *Store) DeleteMessagesAfter(sessionID, messageID string) error {
	mu := s.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	var cutoff int64
	if messageID != "" {
		err = tx.QueryRow(`SELECT rowid FROM messages WHERE id = ? AND session_id = ?`, messageID, sessionID).Scan(&cutoff)
		if err == sql.ErrNoRows {
			tx.Rollback()
			return ErrNotFound
		}
		if err != nil {
			tx.Rollback()
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM session_items WHERE session_id = ? AND message_id IN
		(SELECT id FROM messages WHERE session_id = ? AND rowid > ?)`, sessionID, sessionID, cutoff); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`DELETE FROM parts WHERE session_id = ? AND message_id IN
		(SELECT id FROM messages WHERE session_id = ? AND rowid > ?)`, sessionID, sessionID, cutoff); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`DELETE FROM messages WHERE session_id = ? AND rowid > ?`, sessionID, cutoff); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`UPDATE sessions SET summary_message_id = NULL
		WHERE id = ? AND summary_message_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM messages WHERE id = sessions.summary_message_id AND session_id = ?)`,
		sessionID, sessionID); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_ = s.appendRolloutAndProjectLocked(sessionID, rollout.TypeEventMsg, rollout.EventMsgPayload{
		EventType: "messages_truncated",
		Data:      map[string]any{"cutoff_message_id": messageID},
	})
	return nil
}

// ForkSession atomically copies all messages and parts of srcID into a
// new session newID. The summary_message_id of the source is remapped
// to the copy of that message in the fork, and todos_json is copied.
func (s *Store) ForkSession(srcID, newID, newTitle string) error {
	dataDir := s.DataDir()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	src, err := scanSession(tx.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE id = ?`, srcID))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	rootID := src.SessionID
	if rootID == "" {
		rootID = src.ID
	}
	var newRolloutPath string
	if !src.Ephemeral && dataDir != "" {
		created := time.Now().UTC()
		if src.TimeUpdated > 0 {
			created = time.UnixMilli(src.TimeUpdated).UTC()
		}
		newRolloutPath = rollout.NewRolloutPath(paths.SessionsDir(dataDir), newID, created)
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
		newID, src.ID, newTitle, src.ProjectDir, src.TimeUpdated, src.TimeUpdated,
		src.ID, nil, src.Model,
		0, 0, 0, 0.0, boolInt(src.PricingUnknown), nil,
		nullString(src.TodosJSON), src.LastInputTokens,
		rootID, src.ID, newRolloutPath, "paginated",
		src.Source, src.Originator, src.CLIVersion, src.FirstUserMessage, src.Preview,
		0, 0, 0, src.TimeUpdated,
		src.GitBranch, src.GitSHA, src.AgentRole, src.AgentNickname, src.AgentDepth, 0,
		src.PermissionMode, encodeAllowedTools(src.SessionAllowedTools), src.HarnessVersion); err != nil {
		return fmt.Errorf("store: fork session: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO messages(id, session_id, role, time_created)
		SELECT id || '_fork_' || ?, ?, role, time_created FROM messages WHERE session_id = ? ORDER BY rowid`, newID, newID, srcID); err != nil {
		return err
	}

	type rawPartRow struct {
		id, msgID, pType string
		callID           sql.NullString
		data             string
		ts               int64
	}
	rows, err := tx.Query(`SELECT id, message_id, type, call_id, data, time_created FROM parts WHERE session_id = ? ORDER BY rowid`, srcID)
	if err != nil {
		return err
	}
	var copied []rawPartRow
	for rows.Next() {
		var r rawPartRow
		if err := rows.Scan(&r.id, &r.msgID, &r.pType, &r.callID, &r.data, &r.ts); err != nil {
			rows.Close()
			return err
		}
		copied = append(copied, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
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
			return err
		}
	}
	if src.SummaryMessageID != "" {
		if _, err := tx.Exec(`UPDATE sessions SET summary_message_id = ? WHERE id = ?`,
			src.SummaryMessageID+"_fork_"+newID, newID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if newRolloutPath != "" && !src.Ephemeral {
		if _, err := s.MigrateRollouts(true, []string{newID}); err == nil {
			_, _ = s.ProjectSession(newID)
		}
	}
	return nil
}

// SuggestForkTitle suggests a title for a fork of the given base title:
// "Foo" -> "Foo (fork)" -> "Foo (fork x2)" -> "Foo (fork x3)".
func SuggestForkTitle(base string) string {
	const marker = " (fork"
	idx := strings.LastIndex(base, marker)
	if idx == -1 {
		return base + " (fork)"
	}
	rest := base[idx+len(marker):] // e.g. ")", " x2)", " ×3)"
	if !strings.HasSuffix(rest, ")") {
		return base + " (fork)"
	}
	if rest == ")" {
		return base[:idx] + " (fork x2)"
	}
	inner := strings.TrimSuffix(rest, ")")
	switch {
	case strings.HasPrefix(inner, " x"):
		inner = strings.TrimPrefix(inner, " x")
	case strings.HasPrefix(inner, " ×"):
		inner = strings.TrimPrefix(inner, " ×")
	default:
		return base + " (fork)"
	}
	v, err := strconv.Atoi(inner)
	if err != nil || v < 2 {
		return base + " (fork)"
	}
	return base[:idx] + fmt.Sprintf(" (fork x%d)", v+1)
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt64(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
