package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

const sessionColsAll = `
	id, parent_id, title, project_dir, time_created, time_updated,
	parent_session_id, summary_message_id, model,
	prompt_tokens, completion_tokens, cache_read_tokens, cost, pricing_unknown, finished_at,
	todos_json, last_input_tokens,
	session_id, forked_from_id, rollout_path, history_mode,
	source, originator, cli_version, first_user_message, preview,
	archived, archived_at, is_pinned, recency_at,
	git_branch, git_sha, agent_role, agent_nickname, agent_depth, ephemeral,
	permission_mode, session_allowed_tools, harness_version
`

func scanSessionFull(scanner interface{ Scan(...any) error }) (*schema.Session, error) {
	var s schema.Session
	var (
		parentID, title, parentSessionID, summaryID, model, todos sql.NullString
		sessionID, forkedFromID, rolloutPath, historyMode         sql.NullString
		source, originator, cliVersion, firstUserMsg, preview     sql.NullString
		gitBranch, gitSHA, agentRole, agentNickname               sql.NullString
		permMode, allowedTools, harnessVersion                    sql.NullString
		pricingUnknown, finishedAt, archivedAt, recencyAt         sql.NullInt64
		archivedInt, pinnedInt, agentDepth, ephInt                sql.NullInt64
	)
	err := scanner.Scan(
		&s.ID, &parentID, &title, &s.ProjectDir, &s.TimeCreated, &s.TimeUpdated,
		&parentSessionID, &summaryID, &model,
		&s.PromptTokens, &s.CompletionTokens, &s.CacheReadTokens, &s.Cost, &pricingUnknown, &finishedAt,
		&todos, &s.LastInputTokens,
		&sessionID, &forkedFromID, &rolloutPath, &historyMode,
		&source, &originator, &cliVersion, &firstUserMsg, &preview,
		&archivedInt, &archivedAt, &pinnedInt, &recencyAt,
		&gitBranch, &gitSHA, &agentRole, &agentNickname, &agentDepth, &ephInt,
		&permMode, &allowedTools, &harnessVersion,
	)
	if err != nil {
		return nil, err
	}
	s.ParentID = parentID.String
	s.Title = title.String
	s.ParentSessionID = parentSessionID.String
	s.SummaryMessageID = summaryID.String
	s.Model = model.String
	s.PricingUnknown = pricingUnknown.Int64 != 0
	s.FinishedAt = finishedAt.Int64
	s.TodosJSON = todos.String
	s.SessionID = sessionID.String
	if s.SessionID == "" {
		s.SessionID = s.ID
	}
	s.ForkedFromID = forkedFromID.String
	s.RolloutPath = rolloutPath.String
	s.HistoryMode = historyMode.String
	if s.HistoryMode == "" {
		s.HistoryMode = "legacy"
	}
	s.Source = source.String
	s.Originator = originator.String
	s.CLIVersion = cliVersion.String
	s.FirstUserMessage = firstUserMsg.String
	s.Preview = preview.String
	s.Archived = archivedInt.Int64 != 0
	s.ArchivedAt = archivedAt.Int64
	s.IsPinned = pinnedInt.Int64 != 0
	s.RecencyAt = recencyAt.Int64
	if s.RecencyAt == 0 {
		s.RecencyAt = s.TimeUpdated
	}
	s.GitBranch = gitBranch.String
	s.GitSHA = gitSHA.String
	s.AgentRole = agentRole.String
	s.AgentNickname = agentNickname.String
	s.AgentDepth = int(agentDepth.Int64)
	s.Ephemeral = ephInt.Int64 != 0
	s.PermissionMode = permMode.String
	s.SessionAllowedTools = decodeAllowedTools(allowedTools.String)
	s.HarnessVersion = harnessVersion.String
	return &s, nil
}

var storeActiveTurnsMu sync.Mutex
var storeActiveTurns = make(map[*Store]map[string]string) // Store -> sessionID -> turnID

func (s *Store) setActiveTurn(sessionID, turnID string) {
	storeActiveTurnsMu.Lock()
	defer storeActiveTurnsMu.Unlock()
	m := storeActiveTurns[s]
	if m == nil {
		m = make(map[string]string)
		storeActiveTurns[s] = m
	}
	if turnID == "" {
		delete(m, sessionID)
		return
	}
	m[sessionID] = turnID
}

// ActiveTurnID returns the in-progress turn ID for sessionID, if any.
func (s *Store) ActiveTurnID(sessionID string) string {
	storeActiveTurnsMu.Lock()
	if m := storeActiveTurns[s]; m != nil {
		if tid := m[sessionID]; tid != "" {
			storeActiveTurnsMu.Unlock()
			return tid
		}
	}
	storeActiveTurnsMu.Unlock()

	var tid string
	_ = s.db.QueryRow(
		`SELECT turn_id FROM session_turns WHERE session_id = ? AND status = 'in_progress' ORDER BY ordinal DESC LIMIT 1`,
		sessionID,
	).Scan(&tid)
	return tid
}

// NewUUIDv7 returns a new time-ordered UUIDv7 ID suitable for sessions and turns.
func NewUUIDv7() string {
	return rollout.NewUUIDv7()
}

var storeDataDirCache sync.Map // *sql.DB -> string

// DataDir returns the directory backing the SQLite database, or "" for in-memory DBs.
func (s *Store) DataDir() string {
	if s == nil || s.db == nil {
		return ""
	}
	if v, ok := storeDataDirCache.Load(s.db); ok {
		return v.(string)
	}
	dir := dataDirFromQueryer(s.db)
	storeDataDirCache.Store(s.db, dir)
	return dir
}

func dataDirFromQueryer(q interface {
	Query(string, ...any) (*sql.Rows, error)
}) string {
	rows, err := q.Query(`PRAGMA database_list`)
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err == nil && name == "main" {
			file = strings.TrimSpace(file)
			if file == "" || file == ":memory:" || strings.HasPrefix(file, "file:") {
				return ""
			}
			return filepath.Dir(file)
		}
	}
	return ""
}

// AcquireSessionLock acquires an advisory lock file under <dataDir>/locks/<sessionID>.lock.
func (s *Store) AcquireSessionLock(sessionID string) (*rollout.Lock, error) {
	dataDir := s.DataDir()
	if dataDir == "" {
		return &rollout.Lock{}, nil
	}
	return rollout.AcquireLock(paths.LocksDir(dataDir), sessionID, 12*time.Hour)
}

func (s *Store) syncSessionIndex(sess *schema.Session) {
	if sess == nil || sess.Ephemeral {
		return
	}
	dataDir := s.DataDir()
	if dataDir == "" {
		return
	}
	t := time.Now().UTC()
	if sess.TimeUpdated > 0 {
		t = time.UnixMilli(sess.TimeUpdated).UTC()
	}
	_ = rollout.AppendIndex(paths.SessionIndexPath(dataDir), sess.ID, sess.Title, t)
}

func (s *Store) ensureSessionRolloutPath(sess *schema.Session) string {
	if sess == nil || sess.Ephemeral {
		return ""
	}
	if sess.RolloutPath != "" {
		return sess.RolloutPath
	}
	dataDir := s.DataDir()
	if dataDir == "" {
		return ""
	}
	created := time.Now().UTC()
	if sess.TimeCreated > 0 {
		created = time.UnixMilli(sess.TimeCreated).UTC()
	}
	base := paths.SessionsDir(dataDir)
	if sess.Archived {
		base = paths.ArchivedSessionsDir(dataDir)
	}
	p := rollout.NewRolloutPath(base, sess.ID, created)
	sess.RolloutPath = p
	_, _ = s.db.Exec(`UPDATE sessions SET rollout_path = ? WHERE id = ?`, p, sess.ID)
	return p
}

// appendRolloutAndProject writes a record to the session's JSONL rollout (when non-ephemeral & file-backed)
// and projects the newly written record directly into SQLite without re-reading the file on the hot path.
func (s *Store) appendRolloutAndProject(sessionID string, typ rollout.RecordType, payload any) error {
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
		if _, projErr := s.ProjectSession(sessionID); projErr == nil {
			st, _ = s.getOrInitProjectionState(sessionID)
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
	_ = tx.QueryRow(`SELECT COUNT(*) FROM session_turns WHERE session_id = ?`, sessionID).Scan(&totalTurns)
	_ = tx.QueryRow(`SELECT COUNT(*) FROM session_items WHERE session_id = ?`, sessionID).Scan(&totalItems)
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
	if err := s.projectRecordsSlice(sessionID, recs, nextOff, nextOrd); err != nil {
		return nil, err
	}
	return s.getOrInitProjectionState(sessionID)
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
			_, _ = tx.Exec(`UPDATE sessions SET harness_version = ? WHERE id = ?`, p.HarnessVersion, sessionID)
		}
		if preview := trimPreview(p.UserInput); preview != "" {
			_, _ = tx.Exec(
				`UPDATE sessions SET
					first_user_message = CASE WHEN first_user_message = '' THEN ? ELSE first_user_message END,
					preview = ?,
					time_updated = MAX(time_updated, ?),
					recency_at = MAX(recency_at, ?)
				 WHERE id = ?`,
				preview, preview, startedAt, startedAt, sessionID,
			)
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
				_, _ = tx.Exec(
					`UPDATE sessions SET
						first_user_message = CASE WHEN first_user_message = '' THEN ? ELSE first_user_message END,
						preview = ?,
						time_updated = MAX(time_updated, ?),
						recency_at = MAX(recency_at, ?)
					 WHERE id = ?`,
					preview, preview, recMs, recMs, sessionID,
				)
			}
		} else if p.Role == "assistant" && p.ItemType == "message" && p.Content != "" {
			if preview := trimPreview(p.Content); preview != "" {
				_, _ = tx.Exec(`UPDATE sessions SET preview = ?, time_updated = MAX(time_updated, ?), recency_at = MAX(recency_at, ?) WHERE id = ?`, preview, recMs, recMs, sessionID)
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

func trimPreview(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 160 {
		return s[:157] + "..."
	}
	return s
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
	s.setActiveTurn(sessionID, turnID)

	now := time.Now().UTC()
	nowMs := now.UnixMilli()

	var maxOrd int64
	_ = s.db.QueryRow(`SELECT COALESCE(MAX(ordinal), 0) FROM session_turns WHERE session_id = ?`, sessionID).Scan(&maxOrd)
	_, err := s.db.Exec(
		`INSERT INTO session_turns (session_id, turn_id, ordinal, status, user_input, model, provider, cwd, harness_version, started_at, ended_at)
		 VALUES (?, ?, ?, 'in_progress', ?, ?, ?, ?, ?, ?, 0)
		 ON CONFLICT(session_id, turn_id) DO UPDATE SET
			user_input = CASE WHEN excluded.user_input != '' THEN excluded.user_input ELSE session_turns.user_input END,
			model = excluded.model,
			provider = excluded.provider,
			cwd = excluded.cwd,
			harness_version = CASE WHEN excluded.harness_version != '' THEN excluded.harness_version ELSE session_turns.harness_version END`,
		sessionID, turnID, maxOrd+1, opt.UserInput, opt.Model, opt.Provider, opt.Cwd, opt.HarnessVersion, nowMs,
	)
	if err != nil {
		return err
	}
	if opt.HarnessVersion != "" {
		_, _ = s.db.Exec(`UPDATE sessions SET harness_version = ? WHERE id = ?`, opt.HarnessVersion, sessionID)
	}
	if preview := trimPreview(opt.UserInput); preview != "" {
		_, _ = s.db.Exec(
			`UPDATE sessions SET
				first_user_message = CASE WHEN first_user_message = '' THEN ? ELSE first_user_message END,
				preview = ?,
				time_updated = MAX(time_updated, ?),
				recency_at = MAX(recency_at, ?)
			 WHERE id = ?`,
			preview, preview, nowMs, nowMs, sessionID,
		)
	}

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
	s.setActiveTurn(sessionID, "")

	now := time.Now().UnixMilli()
	if turnID != "" {
		_, _ = s.db.Exec(
			`UPDATE session_turns SET status = ?, ended_at = ? WHERE session_id = ? AND turn_id = ?`,
			status, now, sessionID, turnID,
		)
	}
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
	_, _ = s.db.Exec(`UPDATE sessions SET time_updated = MAX(time_updated, ?), recency_at = MAX(recency_at, ?) WHERE id = ?`, createdAt, createdAt, sessionID)
	var maxOrd int64
	_ = s.db.QueryRow(`SELECT COALESCE(MAX(ordinal), 0) FROM session_items WHERE session_id = ? AND turn_id = ?`, sessionID, p.TurnID).Scan(&maxOrd)
	isErr := 0
	if p.IsError {
		isErr = 1
	}
	_, _ = s.db.Exec(
		`INSERT OR REPLACE INTO session_items (
			session_id, turn_id, message_id, item_id, ordinal, rollout_ordinal,
			role, item_type, call_id, name, content, input, output, is_error, duration_ms, created_at
		) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, p.TurnID, p.MessageID, p.ItemID, maxOrd+1,
		p.Role, p.ItemType, p.CallID, p.Name, p.Content, p.Input, p.Output, isErr, p.DurationMs, createdAt,
	)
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

// ListSessionsFilter controls Codex-parity filtering and sorting in ListSessionsWithFilter.
type ListSessionsFilter struct {
	ProjectDir       string
	AllProjects      bool
	IncludeArchived  bool
	ArchivedOnly     bool
	IncludeEphemeral bool
	PinnedOnly       bool
	Limit            int
	SortBy           string // recency (default) | created | updated
}

// ListSessionsWithFilter lists sessions according to filter rules, keeping pinned sessions first by default.
func (s *Store) ListSessionsWithFilter(f ListSessionsFilter) ([]*schema.Session, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	var conds []string
	var args []any

	if !f.AllProjects && f.ProjectDir != "" {
		conds = append(conds, "project_dir = ?")
		args = append(args, f.ProjectDir)
	}
	if f.ArchivedOnly {
		conds = append(conds, "archived = 1")
	} else if !f.IncludeArchived {
		conds = append(conds, "archived = 0")
	}
	if !f.IncludeEphemeral {
		conds = append(conds, "ephemeral = 0")
	}
	if f.PinnedOnly {
		conds = append(conds, "is_pinned = 1")
	}

	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}

	orderBy := "ORDER BY is_pinned DESC, COALESCE(NULLIF(recency_at, 0), time_updated) DESC, time_updated DESC, id DESC"
	switch strings.ToLower(f.SortBy) {
	case "created":
		orderBy = "ORDER BY is_pinned DESC, time_created DESC, id DESC"
	case "updated":
		orderBy = "ORDER BY is_pinned DESC, time_updated DESC, id DESC"
	}

	args = append(args, f.Limit)
	query := fmt.Sprintf(`SELECT %s FROM sessions %s %s LIMIT ?`, sessionColsAll, where, orderBy)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*schema.Session
	for rows.Next() {
		sess, err := scanSessionFull(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// ResolveSession resolves an exact ID, unique ID prefix, session title, or session_index.jsonl thread name.
func (s *Store) ResolveSession(idOrName, projectDir string, includeArchived bool) (*schema.Session, error) {
	idOrName = strings.TrimSpace(idOrName)
	if idOrName == "" {
		return nil, fmt.Errorf("session id or name required")
	}
	// 1. Exact ID
	if sess, err := s.GetSession(idOrName); err == nil {
		return sess, nil
	}

	// 2. Prefix ID match (>= 4 chars)
	if len(idOrName) >= 4 {
		archCond := ""
		if !includeArchived {
			archCond = " AND archived = 0"
		}
		rows, err := s.db.Query(
			fmt.Sprintf(`SELECT %s FROM sessions WHERE id LIKE ? ESCAPE '\'%s ORDER BY time_updated DESC LIMIT 3`, sessionColsAll, archCond),
			escapeLike(idOrName)+"%",
		)
		if err == nil {
			var matches []*schema.Session
			for rows.Next() {
				if sess, scanErr := scanSessionFull(rows); scanErr == nil {
					matches = append(matches, sess)
				}
			}
			rows.Close()
			if len(matches) == 1 {
				return matches[0], nil
			}
			if len(matches) > 1 {
				return nil, fmt.Errorf("ambiguous session prefix %q (%d matches)", idOrName, len(matches))
			}
		}
	}

	// 3. Title lookup in SQLite
	archCond := ""
	if !includeArchived {
		archCond = " AND archived = 0"
	}
	rows, err := s.db.Query(
		fmt.Sprintf(`SELECT %s FROM sessions WHERE LOWER(title) = LOWER(?)%s ORDER BY (project_dir = ?) DESC, recency_at DESC LIMIT 2`, sessionColsAll, archCond),
		idOrName, projectDir,
	)
	if err == nil {
		var matches []*schema.Session
		for rows.Next() {
			if sess, scanErr := scanSessionFull(rows); scanErr == nil {
				matches = append(matches, sess)
			}
		}
		rows.Close()
		if len(matches) >= 1 {
			return matches[0], nil
		}
	}

	// 4. Fallback to session_index.jsonl
	if dataDir := s.DataDir(); dataDir != "" {
		if entry, ok, idxErr := rollout.FindByNameInIndex(paths.SessionIndexPath(dataDir), idOrName); idxErr == nil && ok {
			if sess, getErr := s.GetSession(entry.ID); getErr == nil {
				return sess, nil
			}
		}
	}

	return nil, fmt.Errorf("session not found: %s", idOrName)
}

// ArchiveSession marks a session archived and moves its rollout file into archived_sessions/YYYY/MM/DD/.
func (s *Store) ArchiveSession(id string) (*schema.Session, error) {
	sess, err := s.GetSession(id)
	if err != nil {
		return nil, err
	}
	if sess.Archived {
		return sess, nil
	}
	now := time.Now().UnixMilli()
	newPath := sess.RolloutPath
	if dataDir := s.DataDir(); dataDir != "" && sess.RolloutPath != "" && !sess.Ephemeral {
		if moved, moveErr := rollout.ArchiveFile(paths.SessionsDir(dataDir), paths.ArchivedSessionsDir(dataDir), sess.RolloutPath); moveErr == nil {
			newPath = moved
		}
	}
	_, err = s.db.Exec(
		`UPDATE sessions SET archived = 1, archived_at = ?, rollout_path = ?, time_updated = ? WHERE id = ?`,
		now, newPath, now, id,
	)
	if err != nil {
		return nil, err
	}
	_ = s.appendRolloutAndProject(id, rollout.TypeEventMsg, rollout.EventMsgPayload{EventType: "archived"})
	return s.GetSession(id)
}

// UnarchiveSession clears archived status and moves its rollout file back to sessions/YYYY/MM/DD/.
func (s *Store) UnarchiveSession(id string) (*schema.Session, error) {
	sess, err := s.GetSession(id)
	if err != nil {
		return nil, err
	}
	if !sess.Archived {
		return sess, nil
	}
	now := time.Now().UnixMilli()
	newPath := sess.RolloutPath
	if dataDir := s.DataDir(); dataDir != "" && sess.RolloutPath != "" && !sess.Ephemeral {
		if moved, moveErr := rollout.UnarchiveFile(paths.SessionsDir(dataDir), paths.ArchivedSessionsDir(dataDir), sess.RolloutPath); moveErr == nil {
			newPath = moved
		}
	}
	_, err = s.db.Exec(
		`UPDATE sessions SET archived = 0, archived_at = 0, rollout_path = ?, recency_at = ?, time_updated = ? WHERE id = ?`,
		newPath, now, now, id,
	)
	if err != nil {
		return nil, err
	}
	_ = s.appendRolloutAndProject(id, rollout.TypeEventMsg, rollout.EventMsgPayload{EventType: "unarchived"})
	return s.GetSession(id)
}

// PinSession toggles whether a session is pinned at the top of session listings.
func (s *Store) PinSession(id string, pinned bool) (*schema.Session, error) {
	if _, err := s.GetSession(id); err != nil {
		return nil, err
	}
	pinVal := 0
	evType := "unpinned"
	if pinned {
		pinVal = 1
		evType = "pinned"
	}
	if _, err := s.db.Exec(`UPDATE sessions SET is_pinned = ? WHERE id = ?`, pinVal, id); err != nil {
		return nil, err
	}
	_ = s.appendRolloutAndProject(id, rollout.TypeEventMsg, rollout.EventMsgPayload{EventType: evType})
	return s.GetSession(id)
}

// DeleteEphemeralSession deletes a single ephemeral session row and its child records.
func (s *Store) DeleteEphemeralSession(id string) error {
	sess, err := s.GetSession(id)
	if err != nil || !sess.Ephemeral {
		return err
	}
	return s.DeleteSession(id)
}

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
			 FROM queued_items WHERE session_id = ? AND status = ? ORDER BY created_at ASC`,
			sessionID, status,
		)
	} else {
		rows, err = s.db.Query(
			`SELECT id, session_id, prompt, mode, status, revision, created_at, dispatched_at
			 FROM queued_items WHERE session_id = ? ORDER BY created_at ASC`,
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
		 FROM queued_items WHERE session_id = ? AND status = 'pending' ORDER BY created_at ASC LIMIT 1`,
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
	_, err := s.db.Exec(`UPDATE queued_items SET status = 'done' WHERE id = ?`, itemID)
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
	if _, err := tx.Exec(`UPDATE queued_items SET status = 'cancelled' WHERE id = ? AND status = 'pending'`, itemID); err != nil {
		return err
	}
	if sessID != "" {
		_, _ = bumpQueueRevisionTx(tx, sessID)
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
		_, _ = bumpQueueRevisionTx(tx, sessionID)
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

// BackfillFromRollouts scans sessions/ and archived_sessions/ + session_index.jsonl,
// imports any rollout missing from SQLite, reconstructs messages/parts, and projects turns/items.
func (s *Store) BackfillFromRollouts() (*schema.BackfillReport, error) {
	dataDir := s.DataDir()
	report := &schema.BackfillReport{Status: "complete"}
	if dataDir == "" {
		return report, nil
	}

	_, indexLatest, _ := rollout.ReadIndex(paths.SessionIndexPath(dataDir))

	active, err := rollout.DiscoverRollouts(paths.SessionsDir(dataDir), false)
	if err != nil {
		return nil, err
	}
	archived, err := rollout.DiscoverRollouts(paths.ArchivedSessionsDir(dataDir), true)
	if err != nil {
		return nil, err
	}
	all := append(active, archived...)
	report.SessionsScanned = len(all)

	for _, dr := range all {
		id := dr.SessionID
		if id == "" {
			continue
		}
		existing, getErr := s.GetSession(id)
		imported := false
		if getErr != nil {
			meta := dr.Meta
			if meta == nil {
				meta = &rollout.SessionMetaPayload{ID: id}
			}
			now := time.Now().UnixMilli()
			created := parseRolloutTimestampMs(meta.Timestamp)
			if created == 0 {
				created = now
			}
			title := meta.Title
			if title == "" {
				if idx, ok := indexLatest[id]; ok && idx.ThreadName != "" {
					title = idx.ThreadName
				}
			}
			rootID := meta.SessionID
			if rootID == "" {
				rootID = id
			}
			archVal := 0
			archAt := int64(0)
			if dr.Archived {
				archVal = 1
				archAt = now
			}
			_, insErr := s.db.Exec(
				`INSERT OR IGNORE INTO sessions (
					id, parent_id, title, project_dir, time_created, time_updated,
					parent_session_id, summary_message_id, model,
					prompt_tokens, completion_tokens, cache_read_tokens, cost, pricing_unknown, finished_at,
					todos_json, last_input_tokens,
					session_id, forked_from_id, rollout_path, history_mode,
					source, originator, cli_version, first_user_message, preview,
					archived, archived_at, is_pinned, recency_at,
					git_branch, git_sha, agent_role, agent_nickname, agent_depth, ephemeral,
					permission_mode, session_allowed_tools
				) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, 0, 0, 0, 0, 0, NULL, NULL, 0, ?, ?, ?, 'paginated', ?, ?, ?, '', '', ?, ?, 0, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
				id, nullString(meta.ParentID), title, meta.Cwd, created, created,
				nullString(meta.ParentSessionID), nullString(meta.Model),
				rootID, meta.ForkedFromID, dr.Path,
				meta.Source, meta.Originator, meta.CLIVersion,
				archVal, archAt, created,
				meta.GitBranch, meta.GitSHA, meta.AgentRole, meta.AgentNickname, meta.AgentDepth,
				meta.PermissionMode, encodeAllowedTools(meta.SessionAllowedTools),
			)
			if insErr != nil {
				return nil, insErr
			}
			imported = true
			report.SessionsImported++
			report.SessionIDs = append(report.SessionIDs, id)
		} else {
			archVal := 0
			if dr.Archived {
				archVal = 1
			}
			if existing.RolloutPath != dr.Path || existing.Archived != dr.Archived {
				_, _ = s.db.Exec(
					`UPDATE sessions SET rollout_path = ?, archived = ?, history_mode = 'paginated' WHERE id = ?`,
					dr.Path, archVal, id,
				)
			}
		}

		st, projErr := s.ProjectSession(id)
		if projErr == nil && st != nil {
			report.TurnsProjected += st.TotalTurns
			report.ItemsProjected += st.TotalItems
		}

		var msgCount int64
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id = ?`, id).Scan(&msgCount)
		if msgCount == 0 && (imported || st != nil) {
			_ = s.rebuildMessagesFromRollout(id, dr.Path)
		}
	}

	now := time.Now().UnixMilli()
	_, _ = s.db.Exec(
		`INSERT INTO backfill_state (id, status, last_run_at, sessions_scanned, sessions_imported, turns_projected, items_projected, last_error)
		 VALUES (1, 'complete', ?, ?, ?, ?, ?, '')
		 ON CONFLICT(id) DO UPDATE SET
			status = excluded.status,
			last_run_at = excluded.last_run_at,
			sessions_scanned = excluded.sessions_scanned,
			sessions_imported = excluded.sessions_imported,
			turns_projected = excluded.turns_projected,
			items_projected = excluded.items_projected,
			last_error = ''`,
		now, report.SessionsScanned, report.SessionsImported, report.TurnsProjected, report.ItemsProjected,
	)
	return report, nil
}

func (s *Store) rebuildMessagesFromRollout(sessionID, rolloutPath string) error {
	recs, _, _, err := rollout.ReadAll(rolloutPath)
	if err != nil {
		return err
	}
	var order []string
	byID := make(map[string]*schema.Message)
	synthIdx := 0

	for _, rec := range recs {
		if rec.Type != rollout.TypeResponseItem {
			continue
		}
		var p rollout.ResponseItemPayload
		if json.Unmarshal(rec.Payload, &p) != nil {
			continue
		}
		mid := p.MessageID
		if mid == "" {
			synthIdx++
			mid = fmt.Sprintf("msg_%s_%d", sessionID, synthIdx)
		}
		msg, ok := byID[mid]
		if !ok {
			role := schema.Role(p.Role)
			if role == "" {
				role = schema.RoleAssistant
			}
			msg = &schema.Message{
				ID:          mid,
				SessionID:   sessionID,
				Role:        role,
				TimeCreated: parseRolloutTimestampMs(rec.Timestamp),
			}
			byID[mid] = msg
			order = append(order, mid)
		}
		ptID := p.ItemID
		if ptID == "" {
			ptID = fmt.Sprintf("%s#%d", mid, len(msg.Parts))
		}
		nowMs := parseRolloutTimestampMs(rec.Timestamp)
		var pt schema.Part
		switch p.ItemType {
		case "reasoning":
			pt = schema.Part{ID: ptID, Type: schema.PartReasoning, Text: p.Content, Time: nowMs}
		case "tool_call":
			var parsedArgs any
			if p.Input != "" {
				_ = json.Unmarshal([]byte(p.Input), &parsedArgs)
			}
			pt = schema.Part{ID: ptID, Type: schema.PartToolCall, CallID: p.CallID, Tool: p.Name, Args: parsedArgs, Time: nowMs}
		case "tool_result":
			pt = schema.Part{ID: ptID, Type: schema.PartToolResult, CallID: p.CallID, Tool: p.Name, Output: p.Output, IsError: p.IsError, Time: nowMs}
		case "attachment":
			pt = schema.Part{ID: ptID, Type: schema.PartAttachment, Path: p.Content, Mime: p.Name, Time: nowMs}
		case "finish":
			pt = schema.Part{ID: ptID, Type: schema.PartFinish, Reason: schema.FinishReason(p.Content), Time: nowMs}
		default:
			if p.Content == "" && len(msg.Parts) > 0 {
				continue
			}
			pt = schema.Part{ID: ptID, Type: schema.PartText, Text: p.Content, Time: nowMs}
		}
		msg.Parts = append(msg.Parts, pt)
	}

	for _, mid := range order {
		if err := s.appendMessageInternal(byID[mid], false); err != nil {
			return err
		}
	}
	return nil
}

// GetBackfillState returns the last recorded backfill run summary.
func (s *Store) GetBackfillState() (*schema.BackfillReport, error) {
	var r schema.BackfillReport
	var lastRun int64
	var lastErr string
	err := s.db.QueryRow(
		`SELECT status, last_run_at, sessions_scanned, sessions_imported, turns_projected, items_projected, last_error
		 FROM backfill_state WHERE id = 1`,
	).Scan(&r.Status, &lastRun, &r.SessionsScanned, &r.SessionsImported, &r.TurnsProjected, &r.ItemsProjected, &lastErr)
	if errors.Is(err, sql.ErrNoRows) {
		return &schema.BackfillReport{Status: "idle"}, nil
	}
	return &r, err
}

// MigrateRollouts inspects or converts legacy sessions into JSONL rollout + SQLite paginated projection.
// When apply == false it performs a non-mutating dry run reporting candidates.
func (s *Store) MigrateRollouts(apply bool, sessionIDs []string) (*schema.MigrationReport, error) {
	report := &schema.MigrationReport{Applied: apply}
	rows, err := s.db.Query(
		fmt.Sprintf(`SELECT %s FROM sessions WHERE ephemeral = 0 ORDER BY time_created ASC`, sessionColsAll),
	)
	if err != nil {
		return nil, err
	}
	var all []*schema.Session
	for rows.Next() {
		sess, err := scanSessionFull(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, sess)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	filterSet := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		if strings.TrimSpace(id) != "" {
			filterSet[strings.TrimSpace(id)] = true
		}
	}

	var candidates []*schema.Session
	for _, sess := range all {
		if len(filterSet) > 0 && !filterSet[sess.ID] {
			continue
		}
		needsMigration := sess.HistoryMode != "paginated" || (s.DataDir() != "" && sess.RolloutPath == "")
		if !needsMigration && sess.RolloutPath != "" {
			if _, statErr := os.Stat(sess.RolloutPath); errors.Is(statErr, os.ErrNotExist) {
				needsMigration = true
			}
		}
		if !needsMigration {
			report.Skipped++
			continue
		}
		candidates = append(candidates, sess)
		report.SessionIDs = append(report.SessionIDs, sess.ID)
	}
	report.Candidates = len(candidates)
	if !apply {
		return report, nil
	}

	dataDir := s.DataDir()
	for _, sess := range candidates {
		fromMode := sess.HistoryMode
		if fromMode == "" {
			fromMode = "legacy"
		}
		rp := sess.RolloutPath
		if rp == "" && dataDir != "" {
			rp = s.ensureSessionRolloutPath(sess)
		}
		var recCount int64
		if rp != "" {
			if _, statErr := os.Stat(rp); errors.Is(statErr, os.ErrNotExist) {
				var ord int64
				created := time.UnixMilli(sess.TimeCreated).UTC()
				if sess.TimeCreated == 0 {
					created = time.Now().UTC()
				}
				ord, _, err = rollout.AppendRecord(rp, ord, rollout.TypeSessionMeta, rollout.SessionMetaPayload{
					ID:                  sess.ID,
					SessionID:           sess.SessionID,
					ForkedFromID:        sess.ForkedFromID,
					ParentID:            sess.ParentID,
					ParentSessionID:     sess.ParentSessionID,
					Title:               sess.Title,
					Timestamp:           created.Format(time.RFC3339Nano),
					Cwd:                 sess.ProjectDir,
					Source:              sess.Source,
					Originator:          sess.Originator,
					CLIVersion:          sess.CLIVersion,
					Model:               sess.Model,
					GitBranch:           sess.GitBranch,
					GitSHA:              sess.GitSHA,
					AgentRole:           sess.AgentRole,
					AgentNickname:       sess.AgentNickname,
					AgentDepth:          sess.AgentDepth,
					PermissionMode:      sess.PermissionMode,
					SessionAllowedTools: sess.SessionAllowedTools,
					HarnessVersion:      sess.HarnessVersion,
				})
				if err != nil {
					return nil, err
				}
				recCount++

				msgs, histErr := s.History(sess.ID, true)
				if histErr == nil {
					turnNum := 0
					var activeTurnID string
					for _, m := range msgs {
						mTime := time.UnixMilli(m.TimeCreated).UTC().Format(time.RFC3339Nano)
						if m.Role == schema.RoleUser || activeTurnID == "" {
							if activeTurnID != "" {
								ord, _, _ = rollout.AppendRecord(rp, ord, rollout.TypeEventMsg, rollout.EventMsgPayload{
									TurnID:    activeTurnID,
									EventType: "turn_completed",
									Status:    "completed",
								})
								recCount++
							}
							turnNum++
							activeTurnID = fmt.Sprintf("turn_%s_%d", sess.ID, turnNum)
							var userPrompt string
							for _, pt := range m.Parts {
								if pt.Type == schema.PartText {
									userPrompt += pt.Text
								}
							}
							ord, _, _ = rollout.AppendRecord(rp, ord, rollout.TypeTurnContext, rollout.TurnContextPayload{
								TurnID:    activeTurnID,
								Cwd:       sess.ProjectDir,
								Model:     sess.Model,
								UserInput: userPrompt,
								Timestamp: mTime,
							})
							recCount++
						}
						for idx, pt := range m.Parts {
							ord, _, _ = rollout.AppendRecord(rp, ord, rollout.TypeResponseItem, partToRolloutPayload(activeTurnID, m.ID, m.Role, idx, pt))
							recCount++
						}
					}
					if activeTurnID != "" {
						// The updated ordinal is consumed by the next message iteration.
						//lint:ignore SA4006 ordinal sequencing intentionally carries forward
						ord, _, _ = rollout.AppendRecord(rp, ord, rollout.TypeEventMsg, rollout.EventMsgPayload{
							TurnID:    activeTurnID,
							EventType: "turn_completed",
							Status:    "completed",
						})
						recCount++
					}
				}
			}
			_, _ = s.ProjectSession(sess.ID)
			s.syncSessionIndex(sess)
		}

		_, err = s.db.Exec(
			`UPDATE sessions SET history_mode = 'paginated', rollout_path = ? WHERE id = ?`,
			rp, sess.ID,
		)
		if err != nil {
			return nil, err
		}
		_, _ = s.db.Exec(
			`INSERT OR REPLACE INTO rollout_migration_state (session_id, from_mode, to_mode, migrated_at, rollout_path, record_count)
			 VALUES (?, ?, 'paginated', ?, ?, ?)`,
			sess.ID, fromMode, time.Now().UnixMilli(), rp, recCount,
		)
		report.Migrated++
	}
	return report, nil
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
	if err == nil {
		for rows.Next() {
			var mid string
			if rows.Scan(&mid) == nil {
				allowedMsgs[mid] = true
			}
		}
		rows.Close()
	}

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

// escapeLike escapes LIKE wildcards so user input such as "____" or "%%%%"
// is matched literally as an ID prefix (used with ESCAPE '\').
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
