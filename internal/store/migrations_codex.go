package store

func init() {
	migrations = append(migrations,
		migration{
			name: "0005_codex_sessions",
			sql: `
ALTER TABLE sessions ADD COLUMN session_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN forked_from_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN rollout_path TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN history_mode TEXT NOT NULL DEFAULT 'legacy';
ALTER TABLE sessions ADD COLUMN source TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN originator TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN cli_version TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN first_user_message TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN preview TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN archived INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN archived_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN is_pinned INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN recency_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN git_branch TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN git_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN agent_role TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN agent_nickname TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN agent_depth INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN ephemeral INTEGER NOT NULL DEFAULT 0;
UPDATE sessions SET session_id = id WHERE session_id = '';
UPDATE sessions SET recency_at = time_updated WHERE recency_at = 0;
CREATE INDEX IF NOT EXISTS idx_sessions_archived ON sessions(archived, is_pinned, recency_at);
CREATE INDEX IF NOT EXISTS idx_sessions_root_id ON sessions(session_id);
CREATE INDEX IF NOT EXISTS idx_sessions_forked_from ON sessions(forked_from_id);
`,
		},
		migration{
			name: "0006_projection_and_queue",
			sql: `
CREATE TABLE IF NOT EXISTS session_turns (
	session_id TEXT NOT NULL,
	turn_id TEXT NOT NULL,
	ordinal INTEGER NOT NULL,
	status TEXT NOT NULL DEFAULT 'in_progress',
	user_input TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL DEFAULT '',
	cwd TEXT NOT NULL DEFAULT '',
	started_at INTEGER NOT NULL,
	ended_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (session_id, turn_id)
);
CREATE INDEX IF NOT EXISTS idx_session_turns_order ON session_turns(session_id, ordinal);

CREATE TABLE IF NOT EXISTS session_items (
	session_id TEXT NOT NULL,
	turn_id TEXT NOT NULL DEFAULT '',
	message_id TEXT NOT NULL DEFAULT '',
	item_id TEXT NOT NULL,
	ordinal INTEGER NOT NULL,
	rollout_ordinal INTEGER NOT NULL DEFAULT 0,
	role TEXT NOT NULL DEFAULT '',
	item_type TEXT NOT NULL DEFAULT 'message',
	call_id TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL DEFAULT '',
	content TEXT NOT NULL DEFAULT '',
	input TEXT NOT NULL DEFAULT '',
	output TEXT NOT NULL DEFAULT '',
	is_error INTEGER NOT NULL DEFAULT 0,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (session_id, item_id)
);
CREATE INDEX IF NOT EXISTS idx_session_items_turn ON session_items(session_id, turn_id, ordinal);
CREATE INDEX IF NOT EXISTS idx_session_items_rollout ON session_items(session_id, rollout_ordinal);

CREATE TABLE IF NOT EXISTS session_projection_state (
	session_id TEXT PRIMARY KEY,
	next_rollout_byte_offset INTEGER NOT NULL DEFAULT 0,
	next_rollout_ordinal INTEGER NOT NULL DEFAULT 0,
	total_turns INTEGER NOT NULL DEFAULT 0,
	total_items INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS queued_items (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	prompt TEXT NOT NULL,
	mode TEXT NOT NULL DEFAULT 'followup',
	status TEXT NOT NULL DEFAULT 'pending',
	revision INTEGER NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL,
	dispatched_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_queued_items_session ON queued_items(session_id, status, created_at);

CREATE TABLE IF NOT EXISTS queued_session_revisions (
	session_id TEXT PRIMARY KEY,
	revision INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS session_spawn_edges (
	parent_session_id TEXT NOT NULL,
	parent_turn_id TEXT NOT NULL DEFAULT '',
	child_session_id TEXT NOT NULL PRIMARY KEY,
	agent_role TEXT NOT NULL DEFAULT '',
	agent_nickname TEXT NOT NULL DEFAULT '',
	depth INTEGER NOT NULL DEFAULT 1,
	status TEXT NOT NULL DEFAULT 'running',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_spawn_edges_parent ON session_spawn_edges(parent_session_id, created_at);

CREATE TABLE IF NOT EXISTS backfill_state (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	status TEXT NOT NULL DEFAULT 'idle',
	last_run_at INTEGER NOT NULL DEFAULT 0,
	sessions_scanned INTEGER NOT NULL DEFAULT 0,
	sessions_imported INTEGER NOT NULL DEFAULT 0,
	turns_projected INTEGER NOT NULL DEFAULT 0,
	items_projected INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS rollout_migration_state (
	session_id TEXT PRIMARY KEY,
	from_mode TEXT NOT NULL,
	to_mode TEXT NOT NULL,
	migrated_at INTEGER NOT NULL,
	rollout_path TEXT NOT NULL DEFAULT '',
	record_count INTEGER NOT NULL DEFAULT 0
);
`,
		},
		migration{
			name: "0007_session_permissions",
			sql: `
ALTER TABLE sessions ADD COLUMN permission_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN session_allowed_tools TEXT NOT NULL DEFAULT '';
`,
		},
		migration{
			name: "0008_harness_version",
			sql: `
ALTER TABLE sessions ADD COLUMN harness_version TEXT NOT NULL DEFAULT '';
ALTER TABLE session_turns ADD COLUMN harness_version TEXT NOT NULL DEFAULT '';
`,
		},
		migration{
			name: "0009_pricing_unknown",
			sql: `
ALTER TABLE sessions ADD COLUMN pricing_unknown INTEGER NOT NULL DEFAULT 0;
`,
		},
		migration{
			name: "0010_file_blobs",
			sql: `
CREATE TABLE IF NOT EXISTS file_blobs (
	hash TEXT PRIMARY KEY,
	content TEXT NOT NULL
);
ALTER TABLE files ADD COLUMN content_hash TEXT;
CREATE INDEX IF NOT EXISTS idx_files_content_hash ON files(content_hash);
`,
		},
	)
}
