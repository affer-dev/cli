// Package store persists sessions, messages, parts and file snapshots
// in a SQLite database (modernc.org/sqlite, CGO-free).
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Store is a handle to the affer session database.
type Store struct {
	db            *sql.DB
	mu            sync.Mutex
	sessMu        map[string]*sync.Mutex
	activeTurnsMu sync.Mutex
	activeTurns   map[string]string
}

// Open opens (creating if necessary) the database at dbPath, applies
// pragmas and runs embedded migrations in order.
func Open(dbPath string) (*Store, error) {
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("store: create db dir: %w", err)
			}
		}
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	for _, pragma := range []string{
		`PRAGMA busy_timeout = 5000`,
		`PRAGMA journal_mode = WAL`,
		`PRAGMA synchronous = NORMAL`,
		`PRAGMA foreign_keys = ON`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("store: %s: %w", pragma, err)
		}
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.activeTurnsMu.Lock()
	s.activeTurns = nil
	s.activeTurnsMu.Unlock()
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB exposes the underlying handle (read-only use).
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS _migrations(
		name TEXT PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("store: create _migrations: %w", err)
	}
	for _, m := range migrations {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM _migrations WHERE name = ?`, m.name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if err := execMigration(tx, m.sql); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: migration %s: %w", m.name, err)
		}
		if _, err := tx.Exec(`INSERT INTO _migrations(name, applied_at) VALUES(?, ?)`, m.name, time.Now().UnixMilli()); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: record migration %s: %w", m.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit migration %s: %w", m.name, err)
		}
	}
	return nil
}

type migration struct {
	name string
	sql  string
}

// execMigration runs each statement of a migration inside the given
// transaction, tolerating duplicate-column ALTER errors so migrations
// are safe to re-run against partially upgraded databases.
func execMigration(tx *sql.Tx, script string) error {
	for _, stmt := range splitStatements(script) {
		if stmt == "" {
			continue
		}
		if _, err := tx.Exec(stmt); err != nil {
			if strings.Contains(err.Error(), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// splitStatements splits a SQL script on semicolons outside single-quoted
// strings, double-quoted identifiers, -- line comments, and /* ... */ block comments.
func splitStatements(script string) []string {
	var out []string
	var cur strings.Builder
	inString := false
	inIdent := false
	inLineComment := false
	inBlockComment := false
	for i := 0; i < len(script); i++ {
		c := script[i]
		if inLineComment {
			if c == '\n' {
				inLineComment = false
				cur.WriteByte(c)
			}
			continue
		}
		if inBlockComment {
			if c == '*' && i+1 < len(script) && script[i+1] == '/' {
				inBlockComment = false
				cur.WriteByte(' ')
				i++
			}
			continue
		}
		if inString {
			cur.WriteByte(c)
			if c == '\'' {
				if i+1 < len(script) && script[i+1] == '\'' {
					cur.WriteByte('\'')
					i++
				} else {
					inString = false
				}
			}
			continue
		}
		if inIdent {
			cur.WriteByte(c)
			if c == '"' {
				if i+1 < len(script) && script[i+1] == '"' {
					cur.WriteByte('"')
					i++
				} else {
					inIdent = false
				}
			}
			continue
		}
		if c == '-' && i+1 < len(script) && script[i+1] == '-' {
			inLineComment = true
			i++
			continue
		}
		if c == '/' && i+1 < len(script) && script[i+1] == '*' {
			inBlockComment = true
			i++
			continue
		}
		switch c {
		case '\'':
			inString = true
			cur.WriteByte(c)
		case '"':
			inIdent = true
			cur.WriteByte(c)
		case ';':
			if s := strings.TrimSpace(cur.String()); s != "" {
				out = append(out, s)
			}
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}

// migrations are applied in order; each in one transaction.
var migrations = []migration{
	{
		name: "0001_init",
		sql: `
CREATE TABLE IF NOT EXISTS sessions(
	id TEXT PRIMARY KEY,
	parent_id TEXT,
	title TEXT,
	project_dir TEXT NOT NULL,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_project ON sessions(project_dir, time_updated);
CREATE TABLE IF NOT EXISTS messages(
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	role TEXT NOT NULL,
	time_created INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_session ON messages(session_id);
CREATE TABLE IF NOT EXISTS parts(
	id TEXT PRIMARY KEY,
	message_id TEXT NOT NULL,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	type TEXT NOT NULL,
	call_id TEXT,
	data TEXT NOT NULL,
	time_created INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS parts_session ON parts(session_id);
CREATE INDEX IF NOT EXISTS parts_message ON parts(message_id);
`,
	},
	{
		name: "0002_v02_schema",
		sql: `
ALTER TABLE sessions ADD COLUMN parent_session_id TEXT;
ALTER TABLE sessions ADD COLUMN summary_message_id TEXT;
ALTER TABLE sessions ADD COLUMN model TEXT;
ALTER TABLE sessions ADD COLUMN prompt_tokens INTEGER DEFAULT 0;
ALTER TABLE sessions ADD COLUMN completion_tokens INTEGER DEFAULT 0;
ALTER TABLE sessions ADD COLUMN cache_read_tokens INTEGER DEFAULT 0;
ALTER TABLE sessions ADD COLUMN cost REAL DEFAULT 0.0;
ALTER TABLE sessions ADD COLUMN finished_at INTEGER;
ALTER TABLE sessions ADD COLUMN todos_json TEXT;
CREATE INDEX IF NOT EXISTS sessions_parent ON sessions(parent_session_id);
CREATE TABLE IF NOT EXISTS files(
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	path TEXT NOT NULL,
	content TEXT NOT NULL,
	version TEXT NOT NULL,
	time_created INTEGER NOT NULL,
	UNIQUE(path, session_id, version)
);
CREATE INDEX IF NOT EXISTS files_session ON files(session_id, path);
`,
	},
	{
		name: "0003_last_input_tokens",
		sql: `
ALTER TABLE sessions ADD COLUMN last_input_tokens INTEGER DEFAULT 0;
`,
	},
	{
		name: "0004_files_message_id",
		sql: `
ALTER TABLE files ADD COLUMN message_id TEXT;
`,
	},
}
