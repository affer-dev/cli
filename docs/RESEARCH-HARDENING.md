# Hardening Pass Research & Architecture Decisions

Date: 2026-12-08
Target: `github.com/affer-dev/affer` (`CGO_ENABLED=0`, Go 1.27.4, 6 direct dependencies)

This document records the Phase 0 research, primary-source comparisons, architectural decisions, and rejected tradeoffs across all five hardening workstreams prior to code changes.

---

## Workstream 1 — OS-Level Sandbox for Command Execution (`internal/sandbox`)

### Problem in Current Codebase
`affer` executes shell commands from two call sites (`runForeground` and `runBackground`) inside [`internal/tools/shell.go`](../internal/tools/shell.go), both routing through `shellCommand(ctx *Context, command string) *exec.Cmd`. Although `internal/permissions` evaluates read/write/command safety rules in Go before invocation, once a shell command starts it inherits the user's full filesystem and network privileges. Prompt injection or unexpected subcommands (e.g., `rm -rf ~`, `curl ...`, symlink traversal) cannot be halted by Go-level string checks alone.

### Primary Sources & Licenses Studied
- **OpenAI Codex CLI** (`github.com/openai/codex`, **Apache-2.0**, `docs/sandbox.md`): Uses OS-native containment per host platform rather than daemonized containers — Apple Seatbelt (`sandbox-exec` with dynamically generated SBPL rules) on macOS, Bubblewrap (`bwrap`) + seccomp-bpf (and historically Landlock) on Linux, confining writes to the workspace while keeping OS libraries readable and blocking outbound network by default.
- **Bubblewrap** (`github.com/containers/bubblewrap`, **LGPL-2.1-or-later**): External CLI binary invoked over `exec.Command` (no Go code import or linking dependency). Sets up unprivileged mount and network namespaces (`--ro-bind`, `--bind`, `--tmpfs /tmp`, `--proc /proc`, `--dev /dev`, `--unshare-net`, `--die-with-parent`, `--new-session`).
- **Linux Kernel Landlock LSM** (`docs.kernel.org/userspace-api/landlock.html`): Stackable unprivileged LSM controlled through `landlock_create_ruleset`, `landlock_add_rule`, and `landlock_restrict_self` (with `PR_SET_NO_NEW_PRIVS` and ABI probe `LANDLOCK_CREATE_RULESET_VERSION`). Directly reachable via `golang.org/x/sys/unix` (already in `go.mod`).
- **Apple Seatbelt (`sandbox-exec` / SBPL)**: Scheme-like `(version 1)` profile language starting with `(deny default)` and selectively granting `process-fork`, `process-exec`, `file-read*`, scoped `file-write*` (`subpath` / `literal`), and conditional `network*`. Marked deprecated by Apple upstream, but still functional on macOS and shipped by both Codex CLI and Claude Code.
- **Claude Code Sandboxing & Permissions Docs** (`code.claude.com/docs/en/permissions`, `code.claude.com/docs/en/sandboxing`): Separates declarative tool permissions (`deny` -> `ask` -> `allow` precedence) from OS-level command containment (Seatbelt on macOS, bubblewrap on Linux/WSL2) restricting workspace writes and network egress.

### Decision
Create `internal/sandbox` defining:
- `Sandbox` interface with `Prepare(ctx context.Context, spec Spec) (ExecSpec, func(), error)`.
- `Spec{WorkspaceRoot string, Mode Mode, AllowNetwork bool, ExtraWritable []string}` and modes `read-only | workspace-write | danger-full-access`.
- **Linux (`sandbox_linux.go`)**:
  1. Primary driver: `bwrap` (`--ro-bind / /`, `--dev /dev`, `--proc /proc`, `--tmpfs /tmp`, `--die-with-parent`, `--new-session`, `--unshare-net` unless `AllowNetwork`, plus `--bind <path> <path>` for `WorkspaceRoot` and `ExtraWritable` only when `Mode == workspace-write`, resolving realpaths first). Note: ensure `WorkspaceRoot` (and parent dirs) work seamlessly even when `/tmp` is mounted as `tmpfs` (e.g., if `WorkspaceRoot` itself sits inside `/tmp` during tests, bind `WorkspaceRoot` *after* `--tmpfs /tmp` and mount `--ro-bind / /` first).
  2. Fallback driver: if `bwrap` is absent, probe kernel Landlock ABI (`unix.LANDLOCK_CREATE_RULESET_VERSION`); if supported, wrap execution through a self re-exec helper mode (`affer __sandbox-landlock ...`) where the child locks the current OS thread (`runtime.LockOSThread`), sets `PR_SET_NO_NEW_PRIVS`, installs a Landlock filesystem ruleset granting read/exec across root `/` and write/create/remove/truncate/rename rights solely to `WorkspaceRoot` / `ExtraWritable` / tmp dirs (when `workspace-write`, and zero workspace writes when `read-only`), and `syscall.Exec`s the target shell — never restricting the parent `affer` process. Emit a clear warning if Landlock lacks network namespaces (on kernels below Landlock network ABI or when `AllowNetwork == false` without netns).
  3. **Fail closed:** if both `bwrap` and usable Landlock are unavailable and `Mode != danger-full-access`, return an explicit error detailing both missing prerequisites. Never silently fall back to unsandboxed execution.
- **macOS (`sandbox_darwin.go`)**:
  - Generate an SBPL `(version 1)` profile beginning with `(deny default)`, allowing `process-fork`, `process-exec`, `signal (target self)`, `mach-lookup`, `sysctl-read`, broad `file-read*` for toolchain execution, scoped `file-write*` strictly to realpath-resolved `WorkspaceRoot` (only in `workspace-write`), `ExtraWritable`, `/tmp`, `/private/tmp`, `$TMPDIR`, user cache dirs, and `/dev/null`, plus `network*` rules only when `AllowNetwork == true`. Run via `/usr/bin/sandbox-exec -f <temp.sb>` with deterministic cleanup. Annotate clearly as deprecated-but-working (matching Codex CLI).
- **Windows (`sandbox_windows.go`)**:
  - Return passthrough `ExecSpec` plus a one-line warning surfaced to the session UI / event bus and document the Windows gap prominently in `SECURITY.md`.
- **Wiring & Observability**:
  - Integrate solely at `shellCommand` in `internal/tools/shell.go` (shared by foreground & background bash), add `--sandbox=<mode>` flag, `affer.json` `"sandbox"` configuration (stripped when workspace project is untrusted via `stripUntrustedProject`), and publish denial/sandbox failure diagnostics onto the session `eventbus`.

### Tradeoffs Rejected
- **Container engine (`docker` / `podman`)**: Rejected due to heavy daemon/runtime assumptions, slow command startup, bind-mount UID mismatch, and breaking zero-dependency UX.
- **`libseccomp` C bindings**: Rejected because linking `libseccomp` requires `CGO_ENABLED=1` and breaks static cross-compilation.
- **Go `SysProcAttr` pre-exec hook for Landlock**: Rejected because Go runtime callbacks between `fork` and `exec` are unsafe under arbitrary locks; re-exec via `os.Executable()` + `LockOSThread` + `syscall.Exec` is race-free and keeps the parent completely unrestricted.

---

## Workstream 2 — Context Index / Repo Map (`internal/context/index`)

### Problem in Current Codebase
`affer` currently relies on ad-hoc `glob`, `grep`, and `read` calls alongside `AFFER.md` memory files (`internal/context/memory.go`). Without an upfront structural index, each session burns discovery tool turns and context tokens just locating core packages, types, and entrypoints.

### Primary Sources & Licenses Studied
- **Aider Repo Map** (`github.com/Aider-AI/aider`, **Apache-2.0**): Extracts structural definitions and references, builds a file-to-file reference graph ranked via PageRank centrality (boosted by active/mentioned files), binary-searches / fills a strict token budget, and caches file signatures keyed by modification time.
- **Cline Context Management** (`github.com/cline/cline`, **Apache-2.0**): Uses explicit file/symbol mentions and structured `ContextManager` budget pruning to keep prompt state bounded.
- **OpenCode** (`github.com/anomalyco/opencode` / `sst/opencode`, **MIT**): Version 1 ran inline multi-language LSP servers; version 2 shifted away from always-on inline LSP navigation toward project build/typecheck/lint verification due to language-server startup overhead and environment brittleness. (`affer` already owns `internal/lsp` for post-edit diagnostics, so index generation should stay fast, local, and server-free.)
- **`wazero` + Tree-sitter Wasm** (`github.com/tetratelabs/wazero`, **Apache-2.0**): Preserves `CGO_ENABLED=0`, at the expense of adding an external Wasm runtime dependency and embedding multi-megabyte `.wasm` grammar blobs.

### Decision
Build `internal/context/index` with zero new external dependencies (`CGO_ENABLED=0` preserved, 6 direct deps unchanged):
1. **Symbol & Reference Extraction**:
   - **Go (`.go`)**: stdlib `go/parser`, `go/ast`, `go/token` for exact imports, packages, types, methods, functions, exported constants, one-line doc role summaries, and identifier/import references.
   - **TS/JS (`.ts`, `.tsx`, `.js`, `.jsx`, `.mjs`), Python (`.py`), Rust (`.rs`)**: documented lightweight deterministic scanner/extractors (stripping comments/strings, extracting imports/`use` paths, classes/structs/traits/interfaces/enums/functions/exported consts, and identifier tokens for reference matching). Document the `wazero` vs. lightweight-extractor decision in `docs/DECISIONS-HARDENING.md`.
2. **Graph Centrality Ranking**:
   - Build directed file graph from resolved local imports and cross-file symbol definition/reference hits.
   - Run iterative damped centrality (`d = 0.85`, 20 iterations), weighted by normalized `git log` commit churn (graceful zero-weight fallback outside git repos) and recency (file mtime + session recently touched files).
3. **Token-Budgeted Formatting & Incremental Cache**:
   - Render compact lines `"path — top symbols — one-line role"` truncated strictly within `--map-budget` (default `1500` tokens, ~4 bytes/token heuristic).
   - Walk files using gitignore-aware `tools.gitFileWalk` / `tools.pruneWalk` conventions so `.git`, `node_modules`, `vendor`, `dist`, `target`, etc. are never traversed.
   - Cache parsed index snapshots in `<dataDir>/index/<repoHash>.json`, keyed by `git HEAD` + `(relPath, size, mtimeUnixNano)` for incremental refresh.
4. **Prompt Injection & Read-Only Tool**:
   - Inject the budgeted repo map into system runtime context cleanly at session build time (`--map-budget`, `affer.json` `"mapBudget"`).
   - Expose read-only parallel-safe tool `repomap` (`permissions.readOnly`, `agent.parallelReadTools`) for on-demand refresh or directory/query filtering.

### Tradeoffs Rejected
- **`go-tree-sitter` (CGO)**: Violates `CGO_ENABLED=0` static cross-compilation across Windows/macOS/Linux CI matrix.
- **`wazero` + embedded `.wasm` grammars**: Rejected for Phase 1 hardening because bundling Wasm runtime + multiple C-compiled `.wasm` grammar binaries inflates the static binary and adds a new dependency purely to obtain top-level signatures and import/reference tokens (easily revisited later behind the same `Extractor` interface if full CST queries are needed).
- **LSP-based repo map**: Rejected because most local repos/environments lack installed LSP binaries for every language, stalling session startup.

---

## Workstream 3 — Single Deep Differentiator: Chosen Wedge `(a) Truly Local-First`

### Candidate Evaluation
- **(b) Session interop (Claude Code / Codex import & resume)**: High utility for migrations, yet tied to undocumented upstream session JSONL schemas and overlapping partially with `affer`'s existing Codex rollout projection (`internal/rollout`).
- **(c) Review-first workflow (diff/checkpoint/fork/rewind loop)**: `affer` already implements `/diff`, SQLite checkpoints, `/fork`, and `/rewind`; polishing this still leaves `affer` positioned as a cloud-first Claude Code clone.
- **(a) Truly local-first (SELECTED)**: Neither Claude Code (Anthropic-bound) nor Codex CLI (OpenAI cloud-bound) treats constrained local inference (`Ollama`, `llama.cpp`, `vLLM`), strict offline guarantees, and small-context budget adaptation as first-class primitives. Combined with WS1 (`--unshare-net` sandbox), WS2 (100% offline local repo map), and WS4 (removing opaque remote/RSI assumptions), `(a) Truly local-first` turns `affer`'s existing single static CGO-free Go binary + embedded SQLite into a purpose-built air-gapped / local-model coding agent.

### Primary Sources Studied
- **Ollama REST API**: `GET /api/tags` (installed local models) and `POST /api/show` (returns `capabilities` such as `completion`/`tools`/`thinking`/`vision`, `details.parameter_size`, `details.quantization_level`, and `model_info.<arch>.context_length`).
- **`llama.cpp` `llama-server`**: `GET /props` (`default_generation_settings.n_ctx`, chat template capabilities, `model_path`) and OpenAI-compatible `GET /v1/models`.
- **`vLLM`**: OpenAI-compatible `GET /v1/models` exposing `max_model_len` and loaded model IDs.

### Decision (`docs/POSITIONING.md` + `internal/local`)
Implement `internal/local` and integrate end-to-end:
- First-class provider presets for **`ollama`** (`http://localhost:11434/v1`), **`llamacpp`** (`http://localhost:8080/v1`), and **`vllm`** (`http://localhost:8000/v1`), plus endpoint discovery/probing via `/api/tags`, `/api/show`, `/props`, and `/v1/models`.
- **Model-capability profiles (`CapabilityProfile`)**: resolve `ContextWindow`, `SupportsTools`, `SupportsThinking`, `SupportsVision`, `RecommendedMapTokens`, `CompactThresholdRatio`, `Family`, `ParameterSize`, `Quantization` from live server probes + curated local model family heuristics (Qwen2.5/Qwen3, DeepSeek-R1/V3, Llama 3.x, Gemma, Mistral/Codestral, Phi). Adapt WS2 `repomap` budget and session auto-compaction thresholds to local context sizes (e.g., 8k/16k/32k windows) instead of assuming 200k cloud windows.
- **Zero-telemetry / Strict Offline enforcement (`--offline`, `"offline": true`)**: Enforce loopback-only egress across AI provider resolution, remote catalog fetches, telemetry flushes, and update checks — guaranteeing zero unexpected network egress paths. Expose probe/status checks in `affer doctor` and `affer models`.
- Author `docs/POSITIONING.md` stating clearly who this serves, what differentiates it from Claude Code / Codex, and what was deliberately excluded.

### Tradeoffs Rejected
- **Bundling GGUF/llama inference in-process**: Rejected because CGO/CUDA/Metal bindings destroy `CGO_ENABLED=0` portability; talking over localhost HTTP to Ollama/`llama-server`/vLLM gives full GPU acceleration with zero binary weight.
- **Building two partial wedges**: Rejected per mission constraints (`do not half-build two`).

---

## Workstream 4 — Delete RSI Subsystem Completely

### Problem & Inspection Findings
The legacy RSI package (`7` source files, `5` test files) and `internal/cli/rsi.go` implemented speculative prompt-rewriting, eval harnesses, and ledger/proposal workflows. Notably, `TestEvalSeedPathRejectsEscapes` in the RSI package's `review_fixes_test.go` failed on Windows.
Code inspection confirms:
- Only `internal/cli/rsi.go` and `internal/cli/cli_test.go` imported the RSI package.
- `internal/paths/paths.go` defined `simDataFile`, `SimEvalHistoryPath`, `SimProposalsPath`, `SimLedgerPath` solely for RSI.
- `internal/telemetry` contains RSI comparison types (`HarnessImpactStat`, `RSIVersionDelta`, `LocalReport.HarnessImpact`, `LocalReport.RSIComparison`) and `affer telemetry rsi` CLI reporting (`internal/cli/telemetry.go`). However, **`internal/agent/agent.go` actively calls `opts.Telemetry.RecordFailureSignal(...)`** on provider/tool errors and `telemetry.Summarize` aggregates `Hotspots` for `affer telemetry stats` — therefore `RecordFailureSignal` has non-RSI producers and is **retained** cleanly (stripping only RSI comparison code and RSI docstring references).
- `internal/harness` layered prompts (`base.md`, `plan.md`, `tools.md`, `recovery.md`, `models/<family>.md`) power normal sessions and are **retained** intact.

### Primary Sources & Practices Studied
- **Cargo (`doc.rust-lang.org/cargo`) & GitHub CLI (`cli.github.com`) deprecation practices**: When a subcommand is removed after deprecation, invoking it should write a concise actionable error to `stderr` pointing users to the manual replacement and exit with a standard non-zero CLI usage status (exit code `2` in `affer`), never silently succeeding (`0`) or aliasing away breakage.

### Decision
- Delete the RSI package directory (all files) and `internal/cli/rsi.go`.
- Remove `"rsi"` from CLI `usageText`, `printSubcommandHelp`, `internal/cli/completion.go` (`afferCommands` and bash/zsh/fish completion branches), and remove `Sim*` helpers in `internal/paths/paths.go` (without touching any existing `<dataDir>/sim/` directory on disk).
- Remove `TestRSI*` and unused RSI import in `internal/cli/cli_test.go`; update docs (`README.md`, `PRIVACY.md`) to remove RSI commands/references while preserving user data guarantees.
- Remove `HarnessImpactStat`, `RSIVersionDelta`, `LocalReport.HarnessImpact`, `LocalReport.RSIComparison`, `affer telemetry rsi`, and RSI telemetry tests; retain `RecordFailureSignal` + `Hotspots`.
- Route the removed `rsi` subcommand in `internal/cli/cli.go` to print `"rsi was removed in v0.0.4; edit .affer/harness/*.md directly\n"` to `stderr` and return `ExitUsage` (`2`).

### Tradeoffs Rejected
- **Keeping `affer rsi` as a silent no-op or hidden alias**: Rejected because scripts/CI must see exit code `2` and an explicit remediation message on `stderr`.
- **Removing `RecordFailureSignal`**: Rejected because `internal/agent` actively emits failure signals surfaced in `affer telemetry stats`.

---

## Workstream 5 — Pay Down Monoliths (No Behavior Change)

### Problem in Current Codebase
Three files concentrate unrelated responsibilities and inflate cognitive load:
- `internal/agent/agent.go` (~53 KB, 1,616 lines): mixes constructor/Options, session loop, turn setup, tool dispatch, compaction, and retry/recovery; `Options` injects 8+ loose callback functions.
- `internal/store/sessions_codex.go` (~62 KB, 1,973 lines): mixes rollout item projection, turn lifecycle, steering/queue management, spawn edges, backfill, migration, and forking.
- `internal/tui/view.go` (~36 KB, 1,496 lines): renders header, viewport/message stream, composer/input, status footer, and modal overlays/pickers in one file.

### Decision
Pure structural refactor preserving package boundaries, exported APIs (beyond the requested `Hooks` unification), and runtime behavior:
1. **`internal/agent`**:
   - Split `agent.go` into `agent.go` (types, `Options`, `Hooks`, `New`), `loop.go` (`RunSession`, `run`, compaction loop), `turn.go` (turn state, prompt/harness/map/subtree assembly, token/cost recording), `dispatch.go` (parallel/serial `executeCalls`, `executeOne`, `runTool`, permission gating), and `recovery.go` (error classification, retry/backoff, truncation/empty continuation).
   - Consolidate the injected callbacks on `agent.Options` into a cohesive `Hooks` struct with documented nil-safe behavior across all production callers (`internal/cli`, `internal/tui`, `internal/server`) and tests (`agent/*_test.go`, `tui/*_test.go`, `test/gates/*`).
2. **`internal/store`**:
   - Split `sessions_codex.go` by responsibility (`codex_turns.go`, `codex_items.go`, `codex_queue.go`, `codex_migration.go`, `codex_fork.go` / aligned sections).
3. **`internal/tui`**:
   - Split `view.go` per pane (`view.go` layout & `View()`, `view_header.go`, `view_messages.go`, `view_input.go`, `view_status.go`, `view_overlays.go`).

### Tradeoffs Rejected
- **Splitting into multiple new Go sub-packages**: Rejected because tight shared state inside `agent`, `store`, and `tui` would force exporting internal fields and risking circular dependencies without improving external APIs.
- **Interface indirection via `any`/dynamic dispatch**: Rejected in favor of a strongly typed `Hooks` struct with explicit nil-safe helpers.
