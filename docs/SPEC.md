# affer CLI (Go) — Complete Build Specification

## 1. Purpose & Instructions for the Implementing AI Agent

This document is a self-contained engineering specification for building **affer** (`v0.0.3-beta`) in **Go** as a single, dependency-free static binary with full feature, CLI, storage, and protocol parity with the TypeScript/Bun reference implementation—while baking in every security, correctness, and cross-platform fix discovered during auditing.

### Agent Execution Rules
1. **Build strictly milestone-by-milestone** (M0 → M8 in Section 15). Do not start a downstream milestone until `go test -race ./...` and the current milestone's gate tests pass with zero warnings.
2. **Single static binary, zero CGO**: Target **Go 1.27.4+** with `CGO_ENABLED=0` across Linux, macOS, and Windows. Use pure-Go SQLite (`modernc.org/sqlite`), never `mattn/go-sqlite3`.
3. **Wire & storage compatibility**: The SQLite schema, `affer.json` JSONC config format, `auth.json` store, HTTP API endpoints, and `stream-json` NDJSON envelopes must match the contracts in this spec verbatim.
4. **No silent fallbacks or swallowed errors**: Every config validation failure must report exact `file:line:col` positions; every truncated stream, permission denial, or crashed tool must surface honestly.
5. **Cross-platform discipline**: Handle UTF-8 BOM, CRLF line endings, Windows `.exe`/backslash paths, `NO_COLOR`, and process-group termination on both POSIX and Windows.

---

## 2. Architecture & Go Package Layout

Use a single Go module (`module github.com/affer-dev/affer` or local module name) with strict unidirectional dependency boundaries:

```text
affer/
├── go.mod
├── cmd/
│   └── affer/
│       └── main.go                 # Thin entrypoint; calls cli.Main(os.Args[1:]) -> os.Exit(code)
├── internal/
│   ├── schema/                     # Zero internal deps: domain types, Part union, Usage math, JSONC parser, validator, JSON Schema
│   ├── paths/                      # Project root discovery, XDG config/data dirs, defaultDbPath(dataDir)
│   ├── config/                     # Layered config loader, dot-path get/set, auth.json store, resolver
│   ├── eventbus/                   # In-process pub/sub, secret scrubbing, rotating log ring + file logger
│   ├── ai/                         # Provider adapters (anthropic, openai-responses, openai-compatible, gemini), SSE, retry, catalog, pricing
│   ├── store/                      # SQLite (WAL) wrapper, embedded migrations, SessionStore
│   ├── checkpoint/                 # File snapshot history & code/conversation rewind
│   ├── permissions/                # Modes, CC rule engine, bash injection detector, diff previews, config persistence
│   ├── context/                    # AFFER.md hierarchy, root-bounded @imports, lazy subtree memory, token budget
│   ├── compact/                    # Summarizer windowing, /compact, auto-compact (80%), deterministic truncation fallback
│   ├── hooks/                      # 8-event shell hook dispatcher (60s timeout, exit-2 blocking, JSON decision)
│   ├── subagents/                  # .affer/agents/*.md frontmatter loader & CRUD
│   ├── commands/                   # .affer/commands/**/*.md custom slash commands & safe expansion
│   ├── mcp/                        # MCP client (stdio JSON-RPC + Streamable HTTP/SSE), tool bridge, config mutator
│   ├── lsp/                        # LSP client (Content-Length stdio JSON-RPC), didOpen/didChange/didSave, multi-server diagnostics
│   ├── tools/                      # 15 built-in tools + registry + LCS unified diff + pruned file walker
│   ├── agent/                      # Core agent loop, parallel read-only/task execution, crash repair, title generation
│   ├── server/                     # Local net/http REST + NDJSON streaming API with bearer token auth
│   ├── tui/                        # Bubble Tea + Lip Gloss + Glamour interactive TUI, 52-color themes, 53 slash commands
│   └── cli/                        # CLI parser, help/completions, live ANSI run renderer, 10 subcommands
└── test/
    ├── mockapi/                    # Stateless SSE mock server (Anthropic, OpenAI, Gemini) + JSON scenarios
    ├── mockmcp/                    # Fixture stdio JSON-RPC MCP server (`echo`, `fail`)
    └── gates/                      # Automated gate tests: gate1_test.go .. gate8_test.go
```

### Recommended Go Dependencies

| Concern | Package | Rationale |
|---|---|---|
| SQLite (pure Go) | `modernc.org/sqlite` | Zero CGO, single static binary, full WAL + `busy_timeout` support |
| TUI framework | `github.com/charmbracelet/bubbletea` | Elm-architecture Model/Update/View matching affer's reducer design |
| TUI styling & layout | `github.com/charmbracelet/lipgloss` | Truecolor + ANSI256 + `NO_COLOR` adaptive colors, borders, modals |
| TUI widgets | `github.com/charmbracelet/bubbles` | Viewport, textinput/textarea, list, spinner for dialogs and scroll |
| Markdown rendering | `github.com/charmbracelet/glamour` | Terminal markdown rendering with syntax highlighting |
| Glob matching | `github.com/bmatcuk/doublestar/v4` | Full `**` glob support matching Bun.Glob semantics |
| UUIDs | `github.com/google/uuid` | Session IDs, message IDs, part IDs, Gemini call IDs |
| CLI & HTTP | Go stdlib (`net/http`, custom flag parser) | Keeps exact flag/completion parity with affer's single flag registry |

---

## 3. Core Domain Contracts (`internal/schema`)

All packages communicate through immutable domain types defined in `internal/schema`.

### 3.1 Message & Part Union
Every message has `Role` (`"user"` | `"assistant"`) and a slice of `Part` structs discriminated by `Type`:

| `Part.Type` | Fields | Notes |
|---|---|---|
| `"text"` | `Text string` | Plain or markdown text |
| `"tool_call"` | `CallID, Tool string`, `Args any`, `InvalidArgs string`, `ExtraContent any` | If model emitted invalid JSON, `Args` is `{}` and `InvalidArgs` holds raw string |
| `"tool_result"` | `CallID, Output string`, `IsError bool` | Stored on the following `"user"` message; converted to `function_call_output` for Responses, `role:"tool"` for Chat Completions, and `functionResponse` for Gemini |
| `"finish"` | `Reason FinishReason`, `Time int64` | Reasons: `end_turn`, `max_tokens`, `tool_use`, `canceled`, `error`, `permission_denied`; never replayed |
| `"reasoning"` | `Text string`, `ExtraContent any` | Text is stored for display. Provider signatures and ordered encrypted Responses output in `ExtraContent` support continuation with the original provider |
| `"attachment"` | `Path, Mime string` | Disk path + sniffed MIME (`image/png`, `image/jpeg`, `image/webp`); encoded to base64 at wire conversion |

### 3.2 Events
* **`AiEvent`** (emitted by `ai.Provider.Chat` over `<-chan AiEvent`): `text_delta`, `reasoning_delta`, `tool_call`, `usage`, `end` (`StopReason`: `end_turn` | `tool_use` | `max_tokens` | `other` | `truncated`), `error` (`Message`, optional HTTP `Status`).
* **`AgentEvent`** (emitted by `agent.RunSession`): `session`, `user_message`, `text_delta`, `reasoning_delta`, `status` (`AgentPhase`: `thinking` | `tool` | `generating` | `waiting-permission` | `done` | `error`), `tool_start`, `tool_result`, `round_end`, `compact`, `notice`, `complete` (`done` | `aborted` | `error` | `max_rounds` | `max_tokens`), `error`.

### 3.3 Usage & Cost Accounting
`ModelPrice` fields (USD per 1M tokens + metadata): `Input`, `Output`, `CacheIn`, `CacheOut`, `ContextWindow`, `DefaultMaxTokens`, `CanReason`, `SupportsAttachments`, `PricingUnknown`. Unknown rates contribute zero to the known-dollar subtotal and carry `PricingUnknown` through usage and session totals. The CLI and TUI display that uncertainty. Verified free models have zero rates with `PricingUnknown` false.

When both `Input` and `Output` token counts are known, compute cost as:

```text
cacheWriteRate = price.CacheIn  (fallback: price.Input * 1.25)
cacheReadRate  = price.CacheOut (fallback: price.Input * 0.10)
cost = (input*price.Input + output*price.Output + cacheCreation*cacheWriteRate + cacheRead*cacheReadRate) / 1e6
```

Prompt-cache health comes from the same accounting: `Usage.CacheHitRate()` is `cacheRead / (input + cacheCreation + cacheRead)`, and `Usage.CacheSavings(price)` is the USD avoided by billing those reads at `cacheReadRate` instead of `Input`. `/cost`, `/tokens`, `/status`, `/recap` and `affer run --usage` report the session hit rate and, when the model is priced, the dollars saved.

---

## 4. Configuration, JSONC & Auth (`internal/schema`, `internal/config`, `internal/paths`)

### 4.1 Position-Aware JSONC Parser
Implement a dedicated recursive-descent JSONC parser (`internal/schema/jsonpos.go`) supporting:
* Automatic UTF-8 BOM (`\uFEFF`) stripping.
* `//` line comments, `/* ... */` block comments, and trailing commas in objects and arrays.
* Exact 1-based `Line` and `Col` recorded on every AST node and object key so validation errors format as `<source>:<line>:<col>: <path>: <message>`.
* Plain-map conversion must never mutate prototypes or allow forbidden keys (`__proto__`, `prototype`, `constructor`) in dot-path get/set.

### 4.2 Layered Merge & Resolution Precedence
Layers merge left-to-right (later wins):
1. Built-in defaults (`DEFAULT_MODEL = "anthropic/claude-sonnet-5-5"`, `DEFAULT_SMALL_MODEL = "groq/openai/gpt-oss-20b"`, `autoCompact = true`, `theme = "affer"`).
2. Global config: `$XDG_CONFIG_HOME/affer/affer.json` (fallback `~/.config/affer/affer.json`).
3. Project config: nearest `affer.json` walking up from `cwd` (stopping at `.git` or `package.json` for project root discovery).
4. Extra config: `--config <path>` or `$AFFER_CONFIG`.
5. Environment overrides: `$AFFER_MODEL`, `$AFFER_SMALL_MODEL`, `$AFFER_LOCAL_ENDPOINT`, `$AFFER_DATA_DIR`.
6. CLI flags (`--model`, `--permission-mode`, `--allowed-tools`, `--disallowed-tools`, `--dangerously-skip-permissions`, `--add-dir`, `--mcp-config`).

**Critical invariant**: `data.directory` in `affer.json` resolves `Config.DataDir`. Every DB caller (`run`, `sessions`, `config show`, `doctor`, `tui`, `server`) MUST call `paths.DefaultDBPath(cfg.DataDir)`.

### 4.3 Top-Level `affer.json` Schema
Validate strictly (`additionalProperties: false`) against:
`$schema`, `model` (string `"provider/id"` or `{provider, id}`), `smallModel`, `agents` (`main`, `coder`, `task`, `title`, `summarizer` each with `model`, `maxTokens`, `reasoningEffort`), `providers` (`type`: `anthropic` | `openai-responses` | `openai-compatible` | `gemini`, `baseURL`, `apiKey`, `disabled`, `models`, `headers` with `${VAR}` env expansion), `permissions` (per-tool modes, `modes`, `bashAllow`, `rules: {allow, ask, deny}`, `additionalDirectories`, `defaultMode`), `contextPaths`, `autoCompact`, `tui: {theme}`, `shell: {path, args}`, `bash: {banned, safeRead, defaultTimeoutMs, maxTimeoutMs}`, `mcpServers`, `lsp`, `hooks`, `data: {directory}`.

### 4.4 API Key Store (`auth.json`)
* Stored at `<globalConfigDir>/auth.json` with mode `0600` (enforced on both load and save).
* Key resolution order: environment variable (`AFFER_<NAME>_API_KEY`, then preset env vars like `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `GOOGLE_API_KEY`, `GROQ_API_KEY`, `DEEPSEEK_API_KEY`, `OPENROUTER_API_KEY`) → `auth.json` → config file literal (emit warning when literal is used).

---

## 5. AI Provider Layer (`internal/ai`)

### 5.1 Native Adapter Families & Built-in Presets
1. **`anthropic`**: Native Messages API (`POST <baseURL>/v1/messages`, `anthropic-version: 2023-06-01`, `x-api-key`). Supports ephemeral `cache_control` on system prompt, last tool, and last 2 messages (`anthropic-beta: prompt-caching-2024-07-31`), plus `thinking: {type:"enabled", budget_tokens}` (enabled by explicit agent `reasoningEffort` through a token budget on older models, or adaptive thinking plus `output_config.effort` on Opus/Sonnet 4.6+).
2. **`openai-compatible`**: Chat Completions API (`POST <baseURL>/chat/completions`, `Authorization: Bearer <key>`, `stream_options: {include_usage: true}`). Uses `max_completion_tokens` (instead of `max_tokens`) for `o1*`, `o3*`, `o4*`, and `gpt-5*` models. Handles parallel tool call chunks keyed by `id` (not just `index`) to support OpenAI-compat gateways that reuse `index: 0`. Computes `input = max(0, prompt_tokens - cached_tokens)`. Never replays `ReasoningPart` into `assistant.content`.
3. **`openai-responses`**: Native Responses API (`POST <baseURL>/responses`, `Authorization: Bearer <key>`, `stream: true`, `store: false`). Uses `instructions`, `max_output_tokens`, flat function definitions, and `function_call_output` items. Persists ordered output items, including encrypted reasoning, message phase, and tool identifiers, in namespaced `ExtraContent` for stateless continuation after reload. Waits for a terminal response event before executing complete function calls. Reports cached input separately and counts reasoning tokens once in output usage.
4. **`gemini`**: Native Gemini v1beta API (`POST <baseURL>/models/<id>:streamGenerateContent?alt=sse`, `x-goog-api-key`). Uses `systemInstruction`, `tools[0].functionDeclarations` (stripping `$schema` and `additionalProperties`), and model-specific `generationConfig.thinkingConfig`. Preserves `thoughtSignature` in `ExtraContent` (`{google:{thought_signature}}`) for verbatim replay. Generates collision-free call IDs (`call_g_<12-hex-uuid>`) so resumed sessions never collide in `collectToolNames`. Sums `outputTokens = candidatesTokenCount + thoughtsTokenCount` whenever either field is present.

**Built-in presets**: `anthropic`, `openai`, `gemini` (`https://generativelanguage.googleapis.com/v1beta`), `groq`, `deepseek`, `openrouter`, `ollama` (`http://localhost:11434/v1`, no key required). If a custom `gemini` provider points at a `/openai` baseURL, route it to `openai-compatible`; if it omits `baseURL`, default to `https://generativelanguage.googleapis.com/v1beta`.

The built-in `openai` preset uses `openai-responses`. Explicit `type: "openai-compatible"` selects Chat Completions for compatible gateways. Catalog consumers merge built-in and cached metadata with `EffectiveCatalog`; partial live discovery preserves verified rates and model capabilities through `MergeCatalog`.

Agent tuning: `agents.main.reasoningEffort` and `maxTokens` are passed through CLI, TUI, and server runs. Helpers inherit them unless overridden by `agents.<profile>`. Accepted effort settings are `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, and `ultra`; adapters map them to the selected model's documented limits. Unset effort preserves provider defaults. Responses and OpenRouter use `reasoning.effort`; compatible Chat Completions endpoints use `reasoning_effort`. Gemini uses a token budget or thinking level according to model capability.

### 5.2 Wire Normalization, Replay Capping & HTTP Resilience
* **Self-healing history normalization**: Before wire conversion, insert synthetic `is_error` `tool_result` parts immediately after any assistant `tool_call` lacking a matching `tool_result` so providers never reject the conversation.
* **Bounded tool results and replay**: The registry returns at most `11,500` bytes of text per result before events or history persistence. Larger results are saved under the tool context's output directory; the UTF-8-safe excerpt identifies the saved file and omitted line range for paged recovery. Save failures are reported explicitly. This stays below the adapters' `12,000`-byte replay cap.
* **SSE reader**: CRLF-tolerant, ignores `:` comment lines, enforces a 4 MB max single-event buffer cap, and reports `StopReason = "truncated"` if EOF occurs without a clean stop/finish signal.
* **Fail-fast credentials**: Before sending HTTP requests to non-local endpoints (not `localhost`, `127.*`, `10.*`, `192.168.*`, `172.16-31.*`, `*.local`, bare hostnames), verify API key or auth header is present; otherwise emit an immediate `401` error event with the exact env var hint.
* **Context clamping & adaptive retry**: Pre-clamp `max_tokens` against `contextWindow - estimatedInputTokens` (floor `1024`, safety margin `1000`); emit recoverable `status: 413` if exhausted. Retry up to **8 attempts** on HTTP `429`, `529`, `5xx`, rate-limit body strings, or transient network errors with exponential backoff `2000ms * 2^(n-1) + up to 20% jitter` (capped at `60s`, honoring `Retry-After`). On HTTP `400`/`422` context overflow errors, parse reported token counts and shrink `max_tokens` (up to 3 adaptations).
* **Catalog & local discovery**: Cache merged pricing/metadata in `<dataDir>/model-catalog.json` (12h TTL), refresh asynchronously in TUI (disabled in one-shot CLI runs), and support `/v1/models` + Ollama `/api/show` discovery for `AFFER_LOCAL_ENDPOINT`.

---

## 6. SQLite Storage & Checkpoints (`internal/store`, `internal/checkpoint`)

### 6.1 Database & Embedded Migrations
Open a single global database at `<dataDir>/state.db` with:
* `PRAGMA journal_mode = WAL;`
* `PRAGMA busy_timeout = 5000;`
* `PRAGMA foreign_keys = ON;`

Apply ordered migrations recorded in `_migrations(name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`:

```sql
-- 0001_init
CREATE TABLE IF NOT EXISTS sessions (
  id TEXT PRIMARY KEY,
  parent_id TEXT,
  title TEXT,
  project_dir TEXT NOT NULL,
  time_created INTEGER NOT NULL,
  time_updated INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_project ON sessions (project_dir, time_updated);

CREATE TABLE IF NOT EXISTS messages (
  id TEXT PRIMARY KEY,
  session_id TEXT NOT NULL,
  role TEXT NOT NULL,
  time_created INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_session ON messages (session_id);

CREATE TABLE IF NOT EXISTS parts (
  id TEXT PRIMARY KEY,
  message_id TEXT NOT NULL,
  session_id TEXT NOT NULL,
  type TEXT NOT NULL,
  call_id TEXT,
  data TEXT NOT NULL,
  time_created INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS parts_session ON parts (session_id);
CREATE INDEX IF NOT EXISTS parts_message ON parts (message_id);

-- 0002_v02_schema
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

CREATE TABLE IF NOT EXISTS files (
  id TEXT PRIMARY KEY,
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  path TEXT NOT NULL,
  content TEXT NOT NULL,
  version TEXT NOT NULL,
  time_created INTEGER NOT NULL,
  UNIQUE(path, session_id, version)
);
CREATE INDEX IF NOT EXISTS files_session ON files(session_id, path);

-- 0003_last_input_tokens
ALTER TABLE sessions ADD COLUMN last_input_tokens INTEGER DEFAULT 0;
```

### 6.2 Store Behavioral Invariants
* **Idempotent `CreateSession`**: If an explicit `id` already exists, return the existing row.
* **Recursive `DeleteSession`**: Delete the session and all fork (`parent_id`) and subagent (`parent_session_id`) descendants across `parts`, `messages`, `files`, and `sessions` in one transaction.
* **`History(sessionID, includeBeforeSummary)`**: Order by `rowid`. When `summary_message_id` is set and `includeBeforeSummary == false`, slice starting at `summary_message_id`. Always use `includeBeforeSummary == true` for `sessions show`, `sessions export`, `forkSession`, and `rewind`.
* **`ForkSession`**: Collapse stacked titles (`"Foo"` → `"Foo (fork)"` → `"Foo (fork ×2)"` → `"Foo (fork ×3)"`). Copy all messages atomically, remap `summary_message_id` to the corresponding new message ID, and copy `todos_json`.
* **`AddUsage(..., updateLastInput bool)`**: Always increment cumulative `prompt_tokens`, `completion_tokens`, `cache_read_tokens`, `cost`. Only overwrite `last_input_tokens` when `updateLastInput == true` (pass `false` for subagent rollups and compaction summarizer calls).
* **`RepairTrailingToolCalls`**: If the last stored message is `"assistant"` with `tool_call` parts, append a `"user"` message with synthetic `isError: true` `tool_result` parts.

### 6.3 Checkpoints & Rewind (`internal/checkpoint`)
* Every `write`, `edit`, and `patch` (including `Move to` destinations—checking whether the destination already exists on disk!) calls `SnapshotBefore` then `SnapshotAfter`.
* Distinguish nonexistent files from pre-existing empty files: store `version = "initial:absent"` when the file did not exist (`diskContent == nil`) and `version = "initial"` when it existed (even if empty `""`). Record an intermediate `vN` if disk content drifted from the latest snapshot.
* **`Rewind(mode: "code"|"conversation"|"both", checkpointID, messageID)`**:
  * For `"code"`/`"both"`, seed `targetByPath` with the initial snapshot of **every** path touched in the session, then overlay snapshots up to `cutoffIdx` (when `checkpointID` is given). This ensures files created or modified *after* the target checkpoint are cleanly deleted (`initial:absent`) or reverted (`initial`), while pre-existing empty files are restored rather than deleted.
  * For `"conversation"`/`"both"`, truncate messages after `messageID`, or after the last message with `time_created <= checkpoint.time_created`.

---

## 7. Agent Loop, Compaction, Memory, Hooks & Extensions

### 7.1 Agent Loop (`internal/agent`)
* Guard concurrency per `sessionID` with an in-memory `activeSessions` mutex/map.
* Lifecycle: `SessionStart` hook → `UserPromptSubmit` hook (can block) → `RepairTrailingToolCalls` → persist user message + attachments → loop up to `MaxRounds` (default `100`). Exhaustion reports incomplete work; the final three rounds include a remaining-budget instruction. Each user turn adds a bounded snapshot of the OS, Bash environment, project/current directory, local time, and scoped Git status.
* Stream `provider.Chat(...)`. Extract `<thought>`, `<thinking>`, `<think>` tags into `ReasoningPart` **only** when properly closed and **outside** fenced code blocks (`` ```...``` ``).
* Persist assistant turn atomically (`text`, `tool_call`s, `reasoning`, `finish`).
* If provider emits `status: 413` or a context-overflow error body (`ai.IsContextOverflow`: "prompt is too long", "exceeds model context", …), compact while keeping the active user turn, emit a `compact` event, and retry. If the retry still does not fit, fold the active turn too, up to `compact.RecoveryLevels` passes before reporting "context window exhausted again after recovery".
* For `session_turn_limit_exceeded`, compact the active tool exchange while retaining the current user request, rotate the provider cache key with the summary boundary, and retry once. A repeated limit reports a `/new` recovery action. Cache keys stay within 64 characters; gateway reset behavior depends on the provider.
* When `len(toolCalls) == 0`:
  * Dispatch `Stop` hook; if blocked with a reason, append `[Stop Hook Feedback]: <reason>` as a user message and continue.
  * Check auto-compact (`autoCompact != false && !isSubagent && contextTokens >= floor(contextWindow * 0.80)`).
  * If `stopReason == "max_tokens"`, return `reason: "max_tokens"` with an explicit truncation error.
  * Otherwise mark session finished, dispatch `SessionEnd` hook, and return `done`.
* Tool execution:
  * Parallelize batches of `read`/`glob`/`grep`/`ls` (concurrency cap 4) or `task` (cap 3); run mutating batches sequentially.
  * **Serialize `AskFn` calls with a mutex** so parallel batches never race on stdin or the TUI permission modal; re-check `roundDenied` inside the lock so a denied permission cancels remaining calls in the round.
  * Stop early if `3` consecutive rounds consist solely of `invalidArgs` tool calls.
  * Lazily load subtree `AFFER.md`/`CLAUDE.md` files whenever a tool touches a `path` argument.

### 7.2 Compaction (`internal/compact`)
* `AUTO_COMPACT_THRESHOLD = 0.80`.
* `BuildSummarizerWindow` caps input to `50%` of `contextWindow` (min `16,000` chars, `8,000` chars per message head+tail) while retaining any prior `[Conversation Summary]` message and prepending an honest omission notice if earlier messages were dropped.
* Store `[Conversation Summary]\n...` as an assistant message, update `summary_message_id`, record summarizer usage with `updateLastInput=false`, and call `SetLastInputTokens(sessionID, estimateTokens(summary))`.
* If the summarizer request itself overflows the model window, re-fold at half width (`shrinkingRetries = 2`, floor `4,000` bytes), including single-message truncation. CLI and TUI summarizers propagate streamed provider errors and cancellation. Canceled compaction leaves history and the summary boundary unchanged.
* If the summarizer fails or returns empty text, fall back to deterministic `TruncateSessionContext` (builds a digest of dropped user prompts, tool counts, touched files, and flattened recent turns).
* `Options.NoKeepLastUserTurn` folds the whole thread (summary only), used by the escalating recovery pass.

### 7.3 Memory Hierarchy (`internal/context`)
Load in order (deduplicated by resolved path):
1. `~/.config/affer/AFFER.md`
2. Parent directories up to `.git` root (`AFFER.md`, `CLAUDE.md`)
3. Project root `AFFER.md` + `contextPaths` (default: `AFFER.md`, `CLAUDE.md`, `AGENTS.md`, `.cursorrules`, `.github/copilot-instructions.md`)
4. Additional directories (`--add-dir`)
5. Lazy subdirectory `AFFER.md` / `CLAUDE.md` on file touch

Expand `@path` imports recursively up to depth 5, **strictly bounded** inside the originating memory file's directory (`isWithinBoundary`) so cloned repos cannot exfiltrate `/etc/passwd` or `~/.ssh/*`. Guard `contextWindow <= 0` in `ComputeContextBudget`.

### 7.4 Hooks, Subagents & Custom Commands
* **Hooks (`internal/hooks`)**: 8 events (`PreToolUse`, `PostToolUse`, `UserPromptSubmit`, `Stop`, `SubagentStop`, `PreCompact`, `SessionStart`, `SessionEnd`). Match optional regex against `tool_name` (or `event`). Spawn shell with JSON payload on stdin and `AFFER_PROJECT_DIR` in env, 60s timeout. Exit code `2` or stdout JSON `{"decision":"block"}` / `{"permissionDecision":"deny"}` blocks.
* **Subagents (`internal/subagents`)**: Built-in `task` agent + `~/.config/affer/agents/*.md` + `.affer/agents/*.md` (YAML-like frontmatter: `name`, `description`, `tools`, `model`, `maxRounds`; body = system prompt). Reject any `name` containing `/`, `\`, or `..` when saving. Child sessions have `parent_session_id` set, use a default 50-round budget and honor explicit positive `maxRounds` values, cannot spawn nested `task` calls, and roll up cost/tokens to the parent with `updateLastInput=false`. CLI and TUI return only the final assistant round. Limits, cancellation, missing completion, and failures return an error plus available partial findings; failed children are not marked completed.
* **Custom Commands (`internal/commands`)**: Load `*.md` recursively from `~/.config/affer/commands/` (`user:`) and `.affer/commands/` (`project:`), joining subdirs with `:`. Expand `$ARGUMENTS` and `$NAME` using literal replacement (no regex `$&`/`$1` expansion). Expand `@file` only within project root. Expand `` !`cmd` `` lines with optional `confirmShell` gate, 30s timeout, concurrent stdout+stderr draining, and OS-appropriate shell (`bash.exe` on Windows).

---

## 8. Built-In Tools (`internal/tools`)

Implement all 15 built-in tools with exact names and JSON Schemas:

| Tool | Key Parameters | Required Behavior & Safeguards |
|---|---|---|
| `read` | `path`, `offset` (1-based), `limit` (1..2000) | 10 KiB content pages plus explicit total-line/next-offset metadata, kept below the provider replay cap; offsets across the whole file, 2000-byte line cap, binary detection, image MIME sniff hint, similar-file suggestions on ENOENT, records `lastReadMtime` per session |
| `write` | `path`, `content` | `mkdir -p`, `0644`, refuses identical content, pre/post checkpoint snapshots, updates `lastReadMtime`, appends LSP `<file_diagnostics>` |
| `edit` | `path`, `oldText`/`old_string`, `newText`/`new_string`, `replaceAll`/`replace_all` | Empty `oldText` creates new file; enforces stale-read `mtime` guard; matches LF/CRLF equivalently and preserves unaffected line endings; requires unique match unless `replaceAll`; literal replacement; unified diff + checkpoint + LSP diagnostics |
| `patch` | `patch_text` (alias `patch`) | Multi-file `*** Begin Patch` / `*** End Patch` (`Update File`, `Add File`, `Delete File`, `Move to`); all-or-nothing in-memory validation; fuzz `0..2`; **preserves CRLF**; snapshots pre-existing `Move to` destination; checkpoints + LSP |
| `bash` | `command`, `timeout`/`timeout_ms`, `run_in_background`, `description` | Default 120s / max 600s timeout; 30,000-byte middle truncation; persists `cd` cwd across commands; banned commands (`curl`, `wget`, `nc`, etc.) scanned across wrappers (`sudo`/`env`/`xargs`/`timeout`), `bash -c`, subshells (`$(...)`, backticks, `<(...)`), and Windows `.exe`/backslash paths; **kills entire process group on timeout** and bounds reader drain so detached children cannot hang; background mode stores up to 256 KB ring buffer with 5m post-exit retention |
| `bash_output` | `shell_id` | Returns incremental unread stdout/stderr + running/exited status |
| `kill_shell` | `shell_id` | Terminates background process group and removes entry |
| `glob` | `pattern`, `path` | Git-aware enumeration with a pruned-walk fallback, literal-prefix and depth pruning, 100-result cap |
| `grep` | `pattern`, `path`, `include`, `literal`, `case_insensitive`, `output_mode` (`content`\|`files`\|`count`), `head_limit` | Respects Git ignore rules; counts all matching lines independently of `head_limit`; reports shown/total counts; supports `(?i)`, binary skip, 400-byte line cap, **handles single-file `path` directly** (not just directories) |
| `ls` | `path`, `ignore`, `depth` | Tree renderer (`├──` / `└──`), 1000-entry cap, traversal depth clamped to 1..3 |
| `fetch` | `url`, `format` (`markdown`\|`text`\|`html`), `timeout_s` (1..120) | HTTP/HTTPS only, `User-Agent: affer/0.0.3-beta`, streaming 5 MB cap (cancels body early), HTML→Markdown converter, 15m 64-entry LRU cache |
| `todo` | `todos: [{content, status, activeForm?}]` | Full replace, validates at most one `in_progress` item, persists to `sessions.todos_json` |
| `task` | `description`, `prompt`, `agent?` | Spawns read-only (or custom) subagent child session; rejects nested calls |
| `diagnostics` | `path?` | Normalizes `./` and absolute paths against `ctx.root`; returns `<file_diagnostics>`, `<project_diagnostics>`, `<diagnostic_summary>` |
| `ask` | `questions: [{question, header?, options?}]` | Interactive TUI question dialog; returns clear error in headless/print mode |
| `skill` | `name?` | List available instruction modules or load a full skill body; respects `disable-model-invocation` and project/user overrides |

File searches honor turn cancellation and stop after 20 seconds or 250,000 visited entries, returning a partial-result note in every output mode. The fallback walk preserves dotfiles and skips `.git`, dependency folders, and Windows profile debris (`AppData`, `$RECYCLE.BIN`, `System Volume Information`); `include_ignored` permits dependency folders and profile debris. Directory reads run in batches, grep checks cancellation between file chunks and lines, and shallow globs/listings avoid deeper traversal.

The binary embeds `frontend-design-skill`. CLI, TUI, and eligible subagents receive skill names and descriptions with instructions to load matching guidance before beginning work. Project skills override user skills, which override built-ins; user instructions take precedence over skill guidance. `/reload` refreshes the next agent run's catalog. Explicit-only skills remain available through `/skills` while being hidden from model invocation.

---

## 9. Permissions & Safety Engine (`internal/permissions`)

Evaluate in strict priority order:
1. **`bypassPermissions`** flag or mode → allow immediately.
2. **`plan`** mode → allow only read-only tools (`read`, `glob`, `grep`, `ls`, `diagnostics`, `todo`, `ask`, `task`, `bash_output`); deny all mutating tools without prompting.
3. **Explicit rules** (`deny` → `ask` → `allow`, tie-broken by specificity):
   * Rule syntax: `Tool` or `Tool(spec)` (case-insensitive aliases: `WebFetch`→`fetch`, `TodoWrite`→`todo`, `Agent`→`task`, `AskUserQuestion`→`ask`, `View`→`read`, `mcp__server` prefix matching).
   * `Bash(prefix:*)` MUST enforce a **word boundary** (exact `prefix` or `prefix` followed by space/tab—never `ls*` matching `lsof`).
   * `Patch(glob)` MUST parse `patch_text` via `parsePatchText` and test every affected `path` and `moveTo`: `deny`/`ask` match if **any** path matches; `allow` matches only if **all** paths match.
   * `WebFetch(domain:example.com)` matches exact host or subdomains (`.example.com`).
4. **Bash injection detection (`HasBashInjection`)**: Detect `$(...)`, backticks, `<(`/`>(`, output/input redirections (`>`, `>>`, `<`, `<<`), and single `&` backgrounding outside quotes. Strip only true FD duplications `/\d*>&\s*(?:\d+|-)/` so `>& file` is **never** stripped and always caught. If injection is detected, bypass `allow` rules, `sessionAllowed`, and `bashAllow`, forcing an interactive prompt (or denial if non-interactive).
5. **Session allow set** (`allow_session`) → **`acceptEdits`** mode (auto-allows `read`, `write`, `edit`, `patch`, `ls`, `glob`, `grep`, `todo`, `diagnostics` unless matched by an `ask` rule) → **per-tool `modes`** fallback → **`bashAllow`** patterns → **`AskFn`** prompt (with capped 80-line unified diff preview for `write`/`edit`).
6. **Persistence tiers**: `allow` (once), `allow_session` (in-memory), `allow_project` (write validated rule to project `affer.json` without wiping JSONC comments/other keys on parse error), `allow_user` (global `affer.json`), `deny`.

---

## 10. MCP & LSP Clients (`internal/mcp`, `internal/lsp`)

### 10.1 MCP Client
* Transports: `stdio` (newline-delimited JSON-RPC 2.0 over stdin/stdout with background stderr tail drainer capped at 32 KB) and `http`/`sse` (POST JSON-RPC 2.0 with `Accept: application/json, text/event-stream`, tracking `Mcp-Session-Id` header, and parsing either JSON or SSE `data:` responses).
* Concurrent `ConnectAll` with per-server init budget (`AFFER_MCP_INIT_BUDGET`, default `1500ms`), `initialize` (`protocolVersion: "2024-11-05"`), `notifications/initialized`, `tools/list`, and optional `prompts/list` (`AFFER_MCP_PROMPTS=1`).
* Expose tools as `mcp__<server>__<tool>` with 300s call timeout and 30,000-byte middle truncation.
* `Close()` MUST reject all in-flight pending RPC promises immediately before killing the child process.

### 10.2 LSP Client
* `Content-Length: <bytes>\r\n\r\n` binary-safe framing over stdio with background stderr draining.
* Track `openedUris` and monotonically increasing `docVersions` per connection: send `textDocument/didOpen` (with accurate `languageId` for `.ts`, `.tsx`, `.js`, `.jsx`, `.go`, `.py`, `.rs`, `.json`, `.md`, `.sh`, `.c`, `.cpp`, `.java`, `.yaml`) on first touch, and `textDocument/didChange` + `textDocument/didSave` on subsequent edits.
* Store diagnostics keyed by `(serverName, relPath)` so multiple LSP servers never overwrite each other's diagnostics for the same file.
* `Close()` MUST reject all pending requests and clear open-document state.

---

## 11. CLI Surface & Local HTTP Server (`internal/cli`, `internal/server`)

### 11.1 Exit Codes
`0` ok · `1` error · `2` usage · `130` aborted (`SIGINT`).

### 11.2 Commands
* `affer` / `affer tui` — launch interactive Bubble Tea TUI.
* `affer run [flags] [prompt]` — one-shot headless/interactive agent run (accepts piped stdin). Flags: `--model`, `--resume [id]`, `--fork [id]`, `--continue`/`-c`, `--session-id <uuid>`, `--print`/`-p`, `--quiet`, `--usage`, `--output-format text|json|stream-json`, `--input-format text|stream-json`, `--max-turns <n>`, `--permission-mode`, `--allowed-tools`, `--disallowed-tools`, `--append-system-prompt`, `--system-prompt`, `--add-dir <dir>` (repeatable), `--mcp-config <path|json>`, `--dangerously-skip-permissions`, `--include-partial-messages`, `--config <path>`.
  * **Title generation**: Instantiate a provider for `cfg.Agents.Title.Model.Provider` (never reuse the primary provider when providers differ), bounded by a 3s wait with clean timer cancellation on exit.
  * **`stream-json` slicing**: Track the pre-run last message ID (`prevLastMsgID`) rather than message count so post-compaction runs still emit all new messages.
* `affer sessions [list|show|delete|export]` — table or NDJSON (`--json`), `--all`, `--limit`, `--force`; `show`/`export` include pre-compaction history (`includeBeforeSummary: true`).
* `affer models [--provider <name>] [--all] [--json] [--refresh]` — defaults to active provider, sorted by key presence + popularity order.
* `affer mcp [list|add|remove|get]` — auto-inserts `--` before server args on `add` (`--transport`, `--url`, `--env KEY=val`, `--header KEY=val`).
* `affer auth [login|logout|list]` — live key validation before saving, supports piped stdin for CI, reports the exact overriding env var name, suggests `provider/model` format when active model is unavailable, syncs catalog on login.
* `affer config [show|get|set|schema]` — `--global` for `set`, displays `defaultDbPath(cfg.DataDir)`.
* `affer doctor [--json]` — checks config (including warnings), database (using `cfg.DataDir`), active model + live key reachability, model limits, catalog freshness, MCP server startup, `AFFER.md`, LSP (`cfg.LSP` map keys), `git`, shell, and Go runtime. Exits `1` if any check fails.
* `affer serve [--port 3457]` — starts local HTTP API server.
* `affer upgrade` — checks latest release using semver comparison where prereleases sort **below** releases (`1.0.0-rc < 1.0.0`).
* `affer completion [bash|zsh|fish]` — generated from the same flag registry used by the parser.

### 11.3 Local HTTP Server (`internal/server`)
* Uses Go stdlib `net/http` bound to `127.0.0.1:<port>` (default `3457`).
* Bearer token persisted at `<globalConfigDir>/server-token` (`0600`), compared with `crypto/subtle.ConstantTimeCompare`.
* Endpoints:
  * `GET /health` (unauthenticated) → `{"ok":true,"service":"affer-server","version":"0.0.3-beta"}`
  * `GET /sessions` → project sessions JSON
  * `GET /sessions/{id}` → `{session, messages}` (with `includeBeforeSummary: true`)
  * `POST /run` → executes `runSession` with auto-deny `AskFn` (returns HTTP `403 {"error":"permission_required","session_id":...}` if permission was requested), otherwise streams NDJSON (`system/init` + `result`).

---

## 12. Interactive TUI (`internal/tui`)

Build on **Bubble Tea** (`tea.Model`) with a headless testable controller (mirroring `TuiSessionController`) so all UI states, dialogs, and rendering can be verified without a live TTY.

### 12.1 Layout & Rendering
* **Pages**: `chat` (header + scrollable transcript + right sidebar showing session/cost/context/todos/modified files `+A -D` + composer + contextual shortcut footer) and `logs` (live scrubbed runtime logs).
* **Keyed message render cache**: Cache rendered message lines by `(messageID, width, expanded, toolResultFingerprint)` so scrolling 1,000+ lines stays at 60fps.
* **Inline shortcuts**: `# <note>` appends directly to project `AFFER.md`; `! <cmd>` runs a shell command (disabled in `plan`/untrusted mode) with a **60s timeout** and error handling.
* **Image attachments**: `Ctrl+F` or `@path/to/image.png`, sniffing magic bytes (`PNG`/`JPEG`/`WebP`), 5 MB max size guard, compact placeholder rendering.

### 12.2 52-Color Theme Contract & 4 Built-In Themes
Implement `affer` (default), `catppuccin`, `gruvbox`, and `tokyonight`, each providing adaptive dark/light hex values for all 52 semantic tokens:
* **Base (3)**: `primary`, `secondary`, `accent`
* **Status (4)**: `error`, `warning`, `success`, `info`
* **Text (3)**: `text`, `textMuted`, `textEmphasized`
* **Background (3)**: `background`, `backgroundSecondary`, `backgroundDarker`
* **Border (3)**: `borderNormal`, `borderFocused`, `borderDim`
* **Diff (13)**: `diffAdded`, `diffRemoved`, `diffContext`, `diffHunkHeader`, `diffHighlightAdded`, `diffHighlightRemoved`, `diffAddedBg`, `diffRemovedBg`, `diffContextBg`, `diffLineNumber`, `diffAddedLineNumberBg`, `diffRemovedLineNumberBg`, `diffFileHeader`
* **Markdown (14)**: `markdownText`, `markdownHeading`, `markdownLink`, `markdownLinkText`, `markdownCode`, `markdownBlockQuote`, `markdownEmph`, `markdownStrong`, `markdownHorizontalRule`, `markdownListItem`, `markdownListEnumeration`, `markdownImage`, `markdownImageText`, `markdownCodeBlock`
* **Syntax (9)**: `syntaxComment`, `syntaxKeyword`, `syntaxFunction`, `syntaxVariable`, `syntaxString`, `syntaxNumber`, `syntaxType`, `syntaxOperator`, `syntaxPunctuation`

### 12.3 All 28 Built-In Slash Commands
`/connect`, `/help`, `/new`, `/clear`, `/compact`, `/context`, `/cost`, `/usage`, `/model`, `/sessions`, `/resume`, `/permissions`, `/agents`, `/mcp`, `/memory`, `/init`, `/editor`, `/export`, `/theme`, `/thinking`, `/vim`, `/add-dir`, `/status`, `/doctor`, `/todos`, `/rewind`, `/exit`, `/quit` (plus dynamic `/project:*`, `/user:*`, and `/mcp__*__*` commands).

### 12.4 Keybindings
* **Global/Navigation**: `?` / `Ctrl+H` (help), `Ctrl+K` / `Ctrl+P` (command palette), `Ctrl+S` (session switcher), `Ctrl+N` (new session), `Ctrl+M` (model picker), `Ctrl+T` (theme picker), `Ctrl+L` (logs page), `Ctrl+B` (background shells), `Ctrl+O` (expand/collapse thinking & tools), `Shift+Tab` (cycle permission mode), `Esc` (cancel/abort), `Esc Esc` within 500ms (checkpoint rewind picker), `Ctrl+C` (abort/quit confirm), `PgUp`/`Ctrl+U` & `PgDn`/`Ctrl+D` & `Shift+Up`/`Shift+Down` (scroll).
* **Composer**: `Enter` (send), `Shift+Enter` (newline), `Tab` (slash-command autocomplete), `Up`/`Down` (prompt history when empty), `Left`/`Right`/`Home`/`Ctrl+A`/`End`/`Ctrl+E`/`Del` (caret editing), `Ctrl+F` (attach image), `x` (expand last message when empty).
* **Session Switcher**: `Ctrl+D` (mark/confirm permanent deletion).

---

## 13. Event Bus & Secret Scrubbing (`internal/eventbus`)

* Synchronous non-blocking subscriber delivery (never drop events based on listener count).
* Retained log ring of `256` entries (`64 * 4`, drop-oldest with `DroppedCount()` counter) plus optional rotating log file.
* `ScrubSecrets(text)` MUST redact:
  * OpenAI/Anthropic keys (`sk-[A-Za-z0-9_-]{8,}`)
  * Groq keys (`gsk_[A-Za-z0-9_-]{12,}`)
  * Google/Gemini keys (`AIza[0-9A-Za-z_-]{20,}`)
  * Bearer tokens (`Bearer <token>`)
  * Header secrets (`x-api-key: ...`, `x-goog-api-key: ...`)

---

## 14. Security & Correctness Invariants (Regression Guardrails)

The Go implementation must include unit tests asserting every one of these invariants:
1. `HasBashInjection("ls >& /tmp/out")` returns `true`; `HasBashInjection("ls 2>&1")` returns `false`.
2. `Patch(.env)` in `permissions.rules.deny` blocks a `patch` call modifying `.env`, and `Patch(src/**)` in `allow` does NOT allow a multi-file patch touching both `src/a.go` and `.env`.
3. `Bash(ls:*)` matches `ls` and `ls -la`, but does NOT match `lsof` or `lsblk`.
4. `CheckBannedCommand` catches `curl` inside `echo $(curl ...)`, `` `curl ...` ``, `<(curl ...)`, `sudo -u root curl ...`, and `C:\Windows\System32\curl.exe`.
5. `Rewind` to checkpoint 1 deletes files created in checkpoint 2, restores files modified in checkpoint 2, and preserves pre-existing empty files (`""`).
6. `patch` preserves `\r\n` line endings on CRLF files and snapshots pre-existing `Move to` destinations.
7. `grep` works when `path` is a single file, not just a directory.
8. `bash` timeout kills the entire process group and returns promptly even if a child holds stdout/stderr open.
9. `AFFER.md` `@import` rejects paths escaping the memory file's directory; `SaveSubagentDefinition` rejects `/` and `..` in agent names; `config set` rejects `__proto__`/`prototype`/`constructor`.
10. `forkSession` preserves `summary_message_id` and `todos`; `addUsage` for subagents/compaction does not overwrite `last_input_tokens`.

---

## 15. Phased Milestones & Verification Gates

Implement and verify in order. Every gate must run with `go test -race ./test/gates/...` using the in-process `test/mockapi` and `test/mockmcp` servers (zero external network calls required):

| Milestone | Scope | Verification Gate (`test/gates/`) |
|---|---|---|
| **M0** | Module init, `paths`, `eventbus`, `schema` core types | `go build ./cmd/affer` & `go test ./internal/schema/...` |
| **M1** | Position-aware JSONC parser, validator, layered merger, `affer-schema.json`, `auth.json` | `gate1_test.go`: bad configs report exact `file:line:col`, BOM/comments/trailing commas pass, layers merge, forbidden keys rejected |
| **M2** | `internal/ai` (Anthropic, OpenAI-compat, Gemini, SSE, retry/backoff, overflow clamp, normalize, replay cap, catalog) | `gate2_test.go`: streaming across all 3 families against `mockapi`, cost math, 429 retry + `Retry-After`, abort, bad-args, collision-free Gemini call IDs |
| **M3** | `internal/store`, `internal/checkpoint`, `internal/tools` (all 15), `internal/permissions`, `internal/agent` | `gate3_test.go`: multi-tool loop, crash repair + `--resume`, fork with summary/todos, bad-args recovery, all permission & security invariants |
| **M4** | `internal/cli` (all 10 subcommands, `run`, `sessions`, `models`, `mcp`, `auth`, `config`, `doctor`, `upgrade`, `completion`) | `gate4_test.go`: end-to-end binary execution, exit codes `0/1/2/130`, piped stdin, `data.directory` honored everywhere, semver prerelease ordering |
| **M5** | `internal/tui` (Bubble Tea model, 52-color themes, 53 slash commands, 32 keybindings, overlays, render cache) | `gate5_test.go`: headless controller tests for all 4 themes, onboarding, dialogs, slash commands, image MIME/5MB guard, 1,000-line scroll benchmark |
| **M6** | `internal/context`, `internal/compact`, `internal/hooks`, `internal/subagents`, `internal/commands`, `internal/server` | `gate6_test.go`: `json`/`stream-json` (including post-compact slicing), `plan` mode, `PreToolUse` exit-2 block, custom `.md` commands, subagent cost rollup, HTTP server `/health`, `/sessions`, `/run` (401/403/200) |
| **M7** | `internal/mcp`, `internal/lsp` | `gate7_test.go`: `mockmcp` stdio round-trip (`echo`, `fail`) + Streamable HTTP/SSE + close-rejects-pending; LSP `didOpen`/`didChange` + multi-server `<file_diagnostics>` |
| **M8** | Cross-platform hardening & final matrix | `gate8_test.go`: UTF-8 BOM config, CRLF preservation in `edit` & `patch`, stacked `(fork ×N)` titles, background bash + process-group timeout kill, full checkpoint rewind; `GOOS=windows GOARCH=amd64 go build ./cmd/affer` |
