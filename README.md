<div align="center">

<img src="https://raw.githubusercontent.com/affer-dev/affer-cli/main/docs/assets/banner.png" alt="affer banner" width="100%" />

<br />

# affer (`@affer-dev/cli`)

**A single-binary, zero-CGO Go coding agent CLI and interactive TUI — built for local-first engineering with durable SQLite sessions, split-pane diffs, OS command sandboxing, and zero cloud lock-in.**

[![npm](https://img.shields.io/npm/v/@affer-dev/cli?style=flat-square&logo=npm&logoColor=white&color=CB3837)](https://www.npmjs.com/package/@affer-dev/cli)
[![Go 1.27+](https://img.shields.io/badge/Go-1.27+-00ADD8?style=flat-square&logo=go&logoColor=white)](https://go.dev/)
[![Single Static Binary](https://img.shields.io/badge/CGO-0%20(SQLite%20WAL)-9ECE6A?style=flat-square)](https://github.com/affer-dev/affer-cli/blob/main/go.mod)
[![Direct Deps](https://img.shields.io/badge/Direct%20Deps-6-E5A93C?style=flat-square)](https://github.com/affer-dev/affer-cli/blob/main/go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-A6ACB8?style=flat-square)](https://github.com/affer-dev/affer-cli/blob/main/LICENSE)

[Quick Start](#quick-start) · [Local-First & Offline](#local-first--offline) · [Interactive TUI](#interactive-tui) · [Split-Pane Diff](#split-pane-diff-viewer) · [CLI Reference](#cli-reference) · [Sandbox & Security](#security--sandbox-model) · [Architecture](#architecture)

</div>

---

<p align="center">
  <img src="https://raw.githubusercontent.com/affer-dev/affer-cli/main/docs/assets/tui-workspace.png" alt="affer interactive terminal UI workspace showing gradient sunrise welcome card, tool execution, markdown reply, and single-row composer" width="92%" />
</p>

## Why affer? (Real Talk)

Most coding agents either require a heavy Node/Python runtime, assume every model has a 200k-token cloud window, or break when you cut internet access. `affer` takes a minimal, inspectable path:

- **6 direct Go dependencies, `CGO_ENABLED=0`:** Compiles to one static executable with pure-Go SQLite (`modernc.org/sqlite` in WAL mode + JSONL rollouts), Bubble Tea, and Lip Gloss. No runtime dependencies for the binary itself (the npm package `@affer-dev/cli` is just a thin Node wrapper launching the prebuilt native binary).
- **Local-first runtime probing (`internal/local`) + `--offline`:** Talks directly to **Ollama**, **`llama.cpp` (`llama-server`)**, and **`vLLM`** and reads live context sizes, tool support, vision, and reasoning capabilities instead of assuming cloud defaults. `--offline` hard-blocks outbound non-local HTTP while keeping `localhost` and private-LAN inference working.
- **AST + lexical repo map (`repomap`) without Wasm bloat:** Indexes Go via stdlib `go/parser` and TypeScript/JavaScript, Python, and Rust via deterministic lexical scanners — keeping binary size down and avoiding embedded Tree-sitter `.wasm` cold-start overhead.
- **Connected-first model resolution:** No forced vendor lock-in. Picks your configured model or most recently used connected provider automatically (`/connect`, `/model`).
- **Durable sessions & checkpoints:** SQLite WAL + JSONL rollouts with `/fork`, `/rewind`, `/queue`, `/resume`, and full turn history.
- **Interactive TUI + Headless CLI + HTTP API:** Switch between full-screen TUI (`affer`), one-shot scripted runs (`affer run`), and a local NDJSON streaming server (`affer serve`).

### Tradeoffs & What `affer` Deliberately Does Not Do

- **No embedded GGUF / CUDA / Metal engine:** Embedding C/C++ inference bindings would break `CGO_ENABLED=0` cross-compilation. Run Ollama, `llama.cpp`, or `vLLM` locally and point `affer` at it.
- **No self-modifying RSI loop:** The old experimental `rsi` subsystem was removed (`affer rsi` prints a notice). Prompt behavior lives transparently in plain Markdown under `.affer/harness/*.md`.
- **Windows has no OS command sandbox yet:** Linux (`bubblewrap` / Landlock) and macOS (`sandbox-exec`) confine spawned commands at the OS level; Windows runs commands unsandboxed and enforces safety through the permission engine, workspace-boundary prompts, and banned-command checks.

---

## Quick Start

### Install via npm (Recommended)

Prebuilt static binaries are published on npm as [`@affer-dev/cli`](https://www.npmjs.com/package/@affer-dev/cli) (requires **Node.js >= 18** for the launcher; no Go toolchain needed):

```bash
# Install globally
npm install -g @affer-dev/cli

# Or run directly without installing globally
npx @affer-dev/cli
```

Verify the `affer` command is installed:

```bash
affer --version
```

Prebuilt targets bundled in `@affer-dev/cli`: `win32-x64` (Windows x64), `win32-arm64` (Windows ARM64), `linux-x64`, `linux-arm64`, `darwin-x64` (macOS Intel), and `darwin-arm64` (macOS Apple Silicon).

### Install from Source (Go 1.27+)

```bash
git clone https://github.com/affer-dev/affer-cli.git
cd affer-cli
go install ./cmd/afference
```

Or build locally:

```bash
go build -o afference ./cmd/afference    # Windows: afference.exe
npm run build:npm                # Cross-compile all npm dist/ binaries
```

### Connect a Provider & Launch

```bash
# Cloud provider via auth store (or standard env vars: ANTHROPIC_API_KEY, OPENAI_API_KEY, GEMINI_API_KEY, OPENROUTER_API_KEY, ...)
affer auth login openrouter <your-api-key>

# Launch the interactive TUI
affer

# Run one-shot in headless / CI mode
affer run "explain the repository layout"

# Run strictly offline against a local Ollama / llama.cpp / vLLM server
affer --offline --map-budget 1000
```

On the first launch in a folder, `affer` asks whether you trust it before the TUI starts; choosing **No** exits. Trust is remembered per folder and approves that folder's `affer.json` (hooks, MCP servers, LSPs, providers, permission rules). Non-interactive runs skip the prompt and load project config in stripped form; pre-approve a workspace with `affer trust`.

Verify your setup anytime with:

```bash
affer doctor
```

---

## Local-First & Offline

`affer` treats local inference servers as first-class targets rather than second-rate OpenAI shims:

- **Runtime inspection (`internal/local`):** Probes Ollama (`/api/tags`, `POST /api/show`), `llama.cpp` (`/props`, `/v1/models`), and `vLLM` (`/v1/models` `max_model_len`) to determine real `ContextWindow`, vision support, tool calling, and reasoning support.
- **Family-aware budgets:** Blends live server metadata with curated family profiles (`qwen2.5-coder`, `qwen3`, `deepseek-r1`, `deepseek-coder`, `llama3.x`, `gemma4`, `codestral`, `devstral`, `phi4`, `gpt-oss`), automatically scaling `--map-budget`, max output tokens, and compaction thresholds for 8k–32k local KV-cache budgets.
- **Zero-egress `--offline` mode:** Passing `--offline` (or `"offline": true` in `affer.json`) locks telemetry off, blocks remote catalog fetches and `affer upgrade`, and refuses external HTTP in `fetch` / `web_search` while permitting `localhost`, `127.0.0.1`, `[::1]`, `*.local`, and RFC1918 LAN endpoints.

---

## Telemetry

`affer` ships with **anonymous usage telemetry off by default**. Nothing leaves your machine unless you opt in (`affer telemetry enable` or `AFFER_TELEMETRY=remote`). A project `affer.json` cannot turn telemetry on or redirect it unless you run `affer trust` for that workspace.

**Collected when opted in:** CLI / slash-command name, exit code, duration, OS, CPU architecture, CLI version, terminal program, a random install UUID, provider and model family, token/cost totals, latency, error class, and harness version. Signatures strip file paths, UUIDs, and key-shaped tokens before leaving the process. The hosted collector applies a strict field allowlist, per-IP rate limits, and deletes rows older than **90 days**.

**Never collected:** prompt or response text, source code, file contents, file paths, repository or branch names, hostnames, usernames, API keys, environment variables, or stored IP addresses.

Turn it off (or keep it off) anytime:

```text
/telemetry off                          # TUI — writes telemetry.enabled=false to ~/.config/affer/affer.json
affer telemetry disable --global        # CLI equivalent
AFFER_TELEMETRY=off affer ...           # one process / CI
DO_NOT_TRACK=1 affer ...                # standard privacy env var
affer --no-telemetry ...                # one invocation
```

`/telemetry on`, `/telemetry local` (local JSONL only), and `/telemetry remote` switch modes. Full field list and retention details: [PRIVACY.md](https://github.com/affer-dev/affer-cli/blob/main/PRIVACY.md). To self-host the collector: [telemetry-worker/README.md](https://github.com/affer-dev/affer-cli/blob/main/telemetry-worker/README.md).

---

## Interactive TUI

Launch `affer` (or `affer tui`) in any workspace for the transparent Bubble Tea interface — featuring a centered sunrise welcome card (stacking cleanly below 80 columns), compact per-state tool rows (`○` / spinner / `●` / `✗`), inline folded diffs, collapsed thinking headers (`Ctrl+O` to expand), a single-row `context` + cost + model meter, and prompt-cache hit-rate / savings reporting in `/cost`, `/tokens`, `/recap`, and `/status`.

<p align="center">
  <img src="https://raw.githubusercontent.com/affer-dev/affer-cli/main/docs/assets/tui-welcome.png" alt="affer centered welcome screen with 3-shade warm sunrise emblem, highlighted tips, single-row status bar, focused input box, and warning mode indicator" width="92%" />
</p>

### Split-Pane `/diff` Viewer

Run `/diff` inside a Git repository to open a dedicated two-pane review workspace with tracked hunks, untracked file previews, reviewed checkmarks (`space`), `All` / `File` mode (`tab` / `f`), and horizontal panning (`←` / `→`).

<p align="center">
  <img src="https://raw.githubusercontent.com/affer-dev/affer-cli/main/docs/assets/tui-diff.png" alt="affer interactive split-pane /diff viewer showing sidebar file list, review checkmark, and shaded unified hunks" width="92%" />
</p>

### Built-in Tools & Extensions

`affer` registers **19 built-in tools** plus native extension points:

| Category | Built-in Support |
|---|---|
| **Files & Search** | `read`, `write`, `edit`, `patch`, `glob`, `grep`, `ls`, `repomap` |
| **Shell & Tasks** | `bash`, `bash_output`, `kill_shell`, `todo`, `task` |
| **Web, LSP, Skills & Prompts** | `fetch`, `web_search`, `diagnostics`, `ask`, `skill`, `tool_search` |
| **Extensions** | Embedded `frontend-design-skill`, `AFFER.md` memory, `.affer/commands/*.md`, `.affer/skills/*/SKILL.md`, `.affer/agents/*.md`, MCP (stdio & Streamable HTTP with lazy `tool_search` deferral), LSP servers, 8-event shell hooks |

On Windows, `bash` executes through **Git Bash** (not PowerShell or `cmd.exe`) and drains stdout/stderr through `os.Pipe` so background grandchildren leaving pipes open cannot stall `Wait` until tool timeout.

### Keybindings & Slash Commands

| Shortcut / Command | Action |
|---|---|
| `Ctrl+P` / `Ctrl+K` | Open command palette |
| `F2` / `Alt+M` | Open model selector |
| `Shift+Tab` | Cycle permission mode (`default` · `acceptEdits` · `plan` · `bypassPermissions`) |
| `Ctrl+T` | Open theme picker (`affer` · `catppuccin` · `gruvbox` · `tokyonight`) |
| `Ctrl+O` | Expand / collapse thinking blocks and full tool results |
| `Enter` / `Tab` (while running) | Queue follow-up prompt (temporary notice removes itself once sent) |
| `Esc` / `Ctrl+C` | Interrupt active run or pending permission prompt (`Ctrl+C` ×2 quits) |
| `/diff` · `/plan` · `/rewind` · `/fork` | Workspace diff review, read-only planning, checkpoint rewind, and conversation fork |
| `/connect` · `/session` · `/compact` · `/cost` | Manage provider keys, sessions, context compaction, and token/cache/cost totals |
| `/effort` · `/goal` · `/loop` | Session reasoning effort, persistent goal reminders, and recurring prompts (`/loop 30m <prompt>`) |
| `/copy` · `/btw` · `/recap` · `/feedback` · `/rename` | Clipboard copy of replies, transcript-free side questions, session recap, feedback log, session rename |

---

## Layered Harness Prompts

Prompt layers resolve in order `embedded -> ~/.config/affer/harness -> <root>/.affer/harness` across `base.md`, `plan.md`, `tools.md`, `recovery.md`, and `models/<family>.md`. Every composition stamps a deterministic `hrn_<12-hex>` `harness_version` onto sessions, turns, and rollouts; edit `.affer/harness/*.md` directly to customize behavior for your workspace or model family.

---

## CLI Reference

Global flags accepted before a subcommand: `--config <path>`, `--data-dir <path>`, `--sandbox <mode>`, `--map-budget <tokens>`, `--offline`, `--no-telemetry`, `-c`/`--continue`, `--version`/`-V`.

| Command | Purpose |
|---|---|
| `affer` / `affer tui` | Interactive terminal UI |
| `affer run [flags] [prompt]` | One-shot agent run (`--print`, `--output-format json\|stream-json`, `--permission-mode`, `--sandbox`, `--map-budget`, `--offline`, `--max-turns`, `--usage`) |
| `affer resume` / `affer fork` | Resume or fork an existing session (`--last`, `--before-turn`) |
| `affer sessions <action>` | Manage sessions (`list`, `show`, `fork`, `archive`, `unarchive`, `pin`, `unpin`, `delete`, `rename`, `revert`, `turns`, `items`, `queue`, `backfill`, `migrate`) |
| `affer queue` / `affer archive` / `affer delete` | Direct session queue and lifecycle shortcuts |
| `affer models` | List catalog models & provider availability |
| `affer auth <login\|logout\|status\|list>` | Manage provider credentials (`anthropic`, `openai`, `gemini`, `groq`, `deepseek`, `openrouter`, `ollama`) |
| `affer config <list\|show\|get\|set\|schema>` | Inspect or edit JSONC configuration (`~/.config/affer/affer.json` & project `affer.json`) |
| `affer mcp <list\|add\|remove\|get\|serve-proxy>` | Configure stdio / Streamable HTTP MCP servers |
| `affer trust` / `affer untrust` | Trust or revoke project `affer.json` in the current folder |
| `affer telemetry <action>` | Inspect/toggle telemetry (`status`, `enable`, `disable`, `stats`, `inspect`, `clear`, `flush`) |
| `affer migrate-rollouts` | Migrate rollout transcripts into SQLite |
| `affer serve [--port 3457]` | Start local REST + NDJSON streaming HTTP API |
| `affer doctor` / `affer upgrade` / `affer completion` | Environment checks, release updates, & shell completions (`bash`, `zsh`, `fish`) |

---

## Security & Sandbox Model

### OS Command Sandbox (`--sandbox`)

`affer` supports three sandbox modes (`read-only`, `workspace-write` default, `danger-full-access`):

- **Linux:** Runs commands inside `bubblewrap` (`bwrap`) when available; otherwise falls back to kernel **Landlock** via `affer __sandbox-landlock` (pure-Go `golang.org/x/sys/unix` syscalls — ABI v1–v3 filesystem rules, ABI v4+ TCP rules). Refuses to run unsandboxed if neither `bwrap` nor Landlock is available.
- **macOS:** Generates and applies an Apple `sandbox-exec` SBPL profile. Refuses to run unsandboxed if `sandbox-exec` is unavailable.
- **Windows:** OS-level command sandboxing is **not available yet**. `affer` logs a warning (`sandbox: OS command sandbox unavailable on Windows; running unsandboxed`) and enforces boundaries via the permission engine, outside-workspace prompts, and banned-command denylist.

### Permissions & Workspace Trust

`affer` can edit files and execute shell commands. Keep `default` permission mode for normal use; use `acceptEdits` or `bypassPermissions` only in trusted workspaces (note: `bypassPermissions` skips interactive tool approval within the workspace, while outside-workspace boundary checks still prompt). `--allowed-tools` and `--disallowed-tools` adjust permission rules for a run; subagent definitions may additionally filter their exposed tool surface.

Project `affer.json` files are untrusted until approved with `affer trust`. Untrusted project configuration cannot enable hooks, custom shells, MCP/LSP servers, provider redirects, telemetry endpoints, or looser permission rules. Provider keys resolve from environment variables, then owner-only (`0600`) `auth.json`, then plaintext config.

For vulnerability reports, see [SECURITY.md](SECURITY.md).

---

## Themes

Switch themes live with `/theme <name>` or `Ctrl+T`:

- **`affer`** — Native terminal surface with warm terracotta (`#E07A5F`), amber warning (`#E5A93C`), and 3-tier neutral slate text (`#ECEEF2` · `#A6ACB8` · `#636976`)
- **`catppuccin`** — Mocha palette (`#1E1E2E`) with lavender (`#CBA6F7`) & green (`#A6E3A1`)
- **`gruvbox`** — Retro dark (`#282828`) with warm orange (`#FE8019`) & yellow (`#B8BB26`)
- **`tokyonight`** — Deep indigo (`#1A1B26`) with cyan (`#7DCFFF`) & cobalt (`#7AA2F7`)

Respects `NO_COLOR`.

### Motion

The TUI animates lightly while it works: a ~1.4s logo intro on launch, a spinner on running tool rows, a breathing star with a shimmer on the activity line, and a breathing composer border while a response streams. Animation ticks stop whenever nothing is moving.

Turn motion off with any of `AFFER_NO_ANIMATION=1`, `AFFER_REDUCED_MOTION=1`, `NO_COLOR`, `TERM=dumb`, or `"tui": { "animations": false }` in `affer.json`.

---

## Release Verification

Release workflows cross-compile the npm binaries, smoke-test the Linux binary, publish `SHA256SUMS.txt`, and publish a `provenance.json` manifest containing the package version, commit, workflow run, target names, and byte sizes. After downloading a release asset, verify it with:

```bash
tar -xzf affer-dev-cli-*.tgz
cp SHA256SUMS.txt package/
(cd package && sha256sum --check SHA256SUMS.txt)
```

---

## Architecture

Unidirectional package layering across a single Go module (`github.com/affer-dev/affer`, 6 direct dependencies):

```text
cmd/affer/               # Binary entrypoint (cli.Main)
internal/
├── schema/              # Domain types, JSONC parser, usage/cache math, session contracts
├── version/             # Build version metadata
├── paths/               # Project root discovery & XDG config/data paths
├── procenv/             # Subprocess credential-variable filtering
├── config/              # Layered JSONC loader, validation, dot-path mutations, auth store
├── eventbus/            # In-process pub/sub, secret scrubbing, rotating logs
├── ai/                  # Provider adapters (Anthropic, OpenAI-compatible, Gemini), SSE, catalog
├── local/               # Ollama / llama.cpp / vLLM runtime probing & capability profiles
├── modelselect/         # Connected-first & recent-first model resolution
├── store/               # Pure-Go SQLite (WAL) store & embedded migrations
├── rollout/             # JSONL rollout persistence & reconciliation
├── checkpoint/          # Pre/post-edit file snapshots & /rewind support
├── harness/             # Layered prompt specs & deterministic hrn_* hashing
├── permissions/         # Interactive/plan/allow/deny rule evaluation & bash safety checks
├── sandbox/             # OS command confinement (bwrap, Landlock, sandbox-exec, Windows notice)
├── context/             # AFFER.md hierarchy, @import budgets & AST/lexical repo-map index
├── compact/             # Conversation windowing & context compaction
├── hooks/               # 8-event shell hook runner (POSIX + Windows)
├── mcp/ & lsp/          # MCP client/proxy and LSP diagnostics manager
├── skills/ & subagents/ # Embedded + SKILL.md modules and isolated subagent definitions
├── tools/               # 19 built-in tools, os.Pipe bash handling & LCS unified diff
├── agent/               # Core streaming turn loop & parallel read-only tool dispatch
├── server/              # Local HTTP REST + NDJSON streaming API
├── telemetry/           # Opt-in usage metrics & sanitization
├── commands/            # Custom .affer/commands/*.md loader & argument expansion
├── tui/                 # Bubble Tea + Lip Gloss interactive UI & split-pane /diff viewer
└── cli/                 # CLI parser, completions, live output & subcommands
test/
├── gates/               # End-to-end milestone gate tests
└── mockapi/             # Stateless SSE mock servers for offline integration tests
```

Run full verification locally:

```bash
go vet ./...
go test -count=1 ./...
```

---

## License

[MIT](https://github.com/affer-dev/affer-cli/blob/main/LICENSE)
