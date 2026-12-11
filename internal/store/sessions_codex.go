package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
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

// ListSessionsFilter controls Codex-parity filtering and sorting in ListSessionsWithFilter.
type ListSessionsFilter struct {
	ProjectDir       string
	AllProjects      bool
	IncludeArchived  bool
	ArchivedOnly     bool
	IncludeEphemeral bool
	PinnedOnly       bool
	Query            string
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
	if q := strings.TrimSpace(f.Query); q != "" {
		pat := "%" + escapeLike(q) + "%"
		conds = append(conds, `(LOWER(title) LIKE LOWER(?) ESCAPE '\' OR EXISTS (SELECT 1 FROM parts p WHERE p.session_id = sessions.id AND LOWER(p.data) LIKE LOWER(?) ESCAPE '\') OR EXISTS (SELECT 1 FROM files fl WHERE fl.session_id = sessions.id AND LOWER(fl.path) LIKE LOWER(?) ESCAPE '\'))`)
		args = append(args, pat, pat, pat)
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

// escapeLike escapes LIKE wildcards so user input such as "____" or "%%%%"
// is matched literally as an ID prefix (used with ESCAPE '\').
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
