<div align="center">

<img src="https://raw.githubusercontent.com/affer-dev/affer-cli/main/docs/assets/banner.png" alt="affer banner" width="100%" />

<br />

# affer (`@affer-dev/cli`)

**A fast, zero-CGO Go coding agent CLI and interactive terminal UI — with durable sessions, split-pane diffs, extensible MCP/LSP/hooks, and an offline self-improving harness loop.**

[![npm](https://img.shields.io/npm/v/@affer-dev/cli?style=flat-square&logo=npm&logoColor=white&color=CB3837)](https://www.npmjs.com/package/@affer-dev/cli)
[![Go 1.27+](https://img.shields.io/badge/Go-1.27+-00ADD8?style=flat-square&logo=go&logoColor=white)](https://go.dev/)
[![Single Static Binary](https://img.shields.io/badge/CGO-0%20(SQLite%20WAL)-9ECE6A?style=flat-square)](https://github.com/affer-dev/affer-cli/blob/main/go.mod)
[![Themes](https://img.shields.io/badge/Themes-4%20Built--in-E07A5F?style=flat-square)](#themes)
[![License: MIT](https://img.shields.io/badge/License-MIT-A6ACB8?style=flat-square)](https://github.com/affer-dev/affer-cli/blob/main/LICENSE)

[Quick Start](#quick-start) · [Interactive TUI](#interactive-tui) · [Split-Pane Diff](#split-pane-diff-viewer) · [Self-Improvement (RSI)](#recursive-self-improvement-rsi) · [CLI Reference](#cli-reference) · [Architecture](#architecture) · [Security](SECURITY.md)

</div>

---

<p align="center">
  <img src="https://raw.githubusercontent.com/affer-dev/affer-cli/main/docs/assets/tui-workspace.png" alt="affer interactive terminal UI workspace showing gradient sunrise welcome card, tool execution, markdown reply, and single-row composer" width="92%" />
</p>

## Why affer?

`affer` compiles to a **single dependency-free binary** (pure-Go SQLite via `modernc.org/sqlite`, `CGO_ENABLED=0`) designed for local software engineering across Windows, macOS, and Linux:

- **Connected-first model resolution:** No forced baked-in default model — picks your configured model or most recently used connected provider automatically (`/connect`, `/model`).
- **Interactive Bubble Tea TUI + Headless CLI + HTTP API:** Seamlessly switch between full-screen TUI (`affer`), one-shot scripted runs (`affer run`), and a local NDJSON streaming server (`affer serve`).
- **Durable sessions & checkpoints:** SQLite WAL + JSONL rollouts with `/fork`, `/rewind`, `/queue`, `/resume`, and full turn history.
- **Built-in Recursive Self-Improvement (RSI):** Harvests real tool/permission/model friction into a SIM ledger, layers prompt specs (`embedded -> global -> project`), verifies edits via a **\$0 offline deterministic eval gate**, and auto-rolls back any regression.

---

## Quick Start

### Install via npm (Recommended)

Prebuilt static binaries are published on npm as [`@affer-dev/cli`](https://www.npmjs.com/package/@affer-dev/cli) (requires **Node.js >= 18**; no Go toolchain needed):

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
go install ./cmd/affer
```

Or build locally:

```bash
go build -o affer ./cmd/affer    # Windows: affer.exe
npm run build:npm                # Cross-compile all npm dist/ binaries
```

### Connect a Provider & Launch

```bash
# Store an API key or use standard provider env vars (ANTHROPIC_API_KEY, GEMINI_API_KEY, OPENAI_API_KEY, OPENROUTER_API_KEY, etc.)
affer auth login openrouter <your-api-key>

# Launch the interactive TUI
affer

# Or run one-shot in headless / CI mode
affer run "explain the repository layout"
```

On the first launch in a folder, `affer` asks whether you trust it before the TUI starts; choosing **No** exits. Trust is remembered per folder and approves that folder's `affer.json` (hooks, MCP servers, LSPs, providers, permission rules). Non-interactive runs skip the prompt and load the project config in stripped form; pre-approve a workspace with `affer trust`.

Verify your setup anytime with:

```bash
affer doctor
```

---

## Telemetry

`affer` ships with **anonymous usage telemetry off by default**. Nothing is exported until you opt in, so the project only sees workflows, providers, and harness versions from users who chose to share them. Telemetry never sends prompts, model responses, source code, file paths, repository names, API keys, or environment values.

Opt in with `affer telemetry enable` (persisted to your global config) or `AFFER_TELEMETRY=remote affer ...` for one process. A project `affer.json` cannot turn telemetry on or redirect it unless you run `affer trust` for that workspace.

**Collected:** CLI / slash-command name, exit code, duration, OS, CPU architecture, CLI version, terminal program, an anonymous random install UUID, provider and model family, token/cost totals, latency, error class, and RSI harness version. Signatures are sanitized (paths, UUIDs, and key-shaped strings stripped) before they leave the process. The collector applies a strict field allowlist, per-IP rate limits, and deletes everything older than **90 days**.

**Never collected:** prompt or response text, source code, file contents, file paths, repository or branch names, hostnames, usernames, API keys, environment variables, IP addresses (only used transiently for rate limiting, never stored).

Leave it off — or turn it back off — at any time:

```text
/telemetry off                          # TUI — writes telemetry.enabled=false to ~/.config/affer/affer.json
affer telemetry disable --global        # CLI equivalent
AFFER_TELEMETRY=off affer ...           # one process / CI
DO_NOT_TRACK=1 affer ...                # standard privacy env var
affer --no-telemetry ...                # one invocation
```

`/telemetry on`, `/telemetry local`, and `/telemetry remote` switch it back. Full field list and retention details: [PRIVACY.md](https://github.com/affer-dev/affer-cli/blob/main/PRIVACY.md). To self-host the collector: [telemetry-worker/README.md](https://github.com/affer-dev/affer-cli/blob/main/telemetry-worker/README.md).

---

## Interactive TUI

Launch `affer` (or `affer tui`) in any workspace for the updated transparent terminal interface — featuring a centered half-block gradient sunrise card (with responsive single-column stacking below 80 columns), unified terracotta (`#E07A5F`) & amber (`#E5A93C`) accents, a single-row left/right `context` + `● model` status bar, and an accent-highlighted input composer:

<p align="center">
  <img src="https://raw.githubusercontent.com/affer-dev/affer-cli/main/docs/assets/tui-welcome.png" alt="affer centered welcome screen with 3-shade warm sunrise emblem, highlighted tips, single-row status bar, focused input box, and warning mode indicator" width="92%" />
</p>

### Split-Pane `/diff` Viewer

Run `/diff` inside a Git repository to open a dedicated two-pane review workspace with tracked hunks, untracked file previews, reviewed checkmarks (`space`), `All` / `File` mode (`tab` / `f`), and horizontal panning (`←` / `→`).

<p align="center">
  <img src="https://raw.githubusercontent.com/affer-dev/affer-cli/main/docs/assets/tui-diff.png" alt="affer interactive split-pane /diff viewer showing sidebar file list, review checkmark, and shaded unified hunks" width="92%" />
</p>

### Built-in Tools & Capabilities

`affer` ships with 15 built-in tools plus native extension points:

| Category | Built-in Support |
|---|---|
| **Files & Search** | `read`, `write`, `edit`, `patch`, `glob`, `grep`, `ls` |
| **Shell & Tasks** | `bash`, `bash_output`, `kill_shell`, `todo`, `task` |
| **Web, LSP & Prompts** | `fetch`, `diagnostics`, `ask` |
| **Extensions** | `AFFER.md` memory, `.affer/commands/*.md`, `.affer/skills/*/SKILL.md`, `.affer/agents/*.md`, MCP (stdio & Streamable HTTP), LSP servers, 8-event shell hooks |

### Keybindings & Slash Commands

| Shortcut / Command | Action |
|---|---|
| `Ctrl+P` / `Ctrl+K` | Open command palette |
| `F2` / `Alt+M` | Open model selector |
| `Shift+Tab` | Cycle permission mode (`default` · `acceptEdits` · `plan` · `bypassPermissions`) |
| `Ctrl+T` | Open theme picker (`affer` · `catppuccin` · `gruvbox` · `tokyonight`) |
| `Ctrl+O` | Expand / collapse thinking blocks |
| `Tab` (while running) | Queue follow-up prompt |
| `Esc` / `Ctrl+C` | Interrupt active run (`Ctrl+C` ×2 quits) |
| `/diff` · `/plan` · `/rewind` · `/fork` | Workspace diff review, read-only planning, checkpoint rewind, and conversation fork |
| `/connect` · `/session` · `/compact` · `/cost` | Manage provider keys, sessions, context compaction, and token/cost totals |
| `/effort` · `/goal` · `/loop` | Session reasoning effort, persistent goal reminders, and recurring prompts (`/loop 30m <prompt>`) |
| `/copy` · `/btw` · `/recap` · `/feedback` · `/rename` | Clipboard copy of replies, transcript-free side questions, session recap, feedback log, session rename |

---

## Recursive Self-Improvement (RSI)

`affer` includes an offline, deterministic harness engineering pipeline inside `affer rsi` that turns observed session friction into verified Tier-1 prompt guardrails — with **zero API cost** during evaluation and strict rollback protection:

<p align="center">
  <img src="https://raw.githubusercontent.com/affer-dev/affer-cli/main/docs/assets/rsi-loop.png" alt="affer rsi harness show, loop, and offline deterministic eval gate output" width="92%" />
</p>

1. **Harvest (Phase 1):** `affer rsi harvest` scans SQLite session transcripts into a deduplicated Self-Improvement Memory ledger (`<dataDir>/sim/ledger.jsonl`), classifying signals (`plan_mode_denial`, `permission_denial`, `invalid_tool_args`, `tool_error`, `tool_loop`, `hook_block`, `finish_error`).
2. **Externalized Layered Harness (Phase 2):** Prompt layers resolve in order `embedded -> ~/.config/affer/harness -> <root>/.affer/harness` across `base.md`, `plan.md`, `tools.md`, `recovery.md`, and `models/<family>.md`. Every composition stamps a deterministic `hrn_<12-hex>` `harness_version` onto sessions, turns, rollouts, and SIM entries.
3. **Offline Deterministic Eval Gate (Phase 3):** `affer rsi eval run --from-sim --compare-default` executes built-in gates, custom JSON suites (`evals/*.json`), and SIM-generated replay cases inside isolated sandboxes against scripted mock providers — catching regressions before anything ships.
4. **Bounded Loop & Auto-Rollback (Phase 4):** `affer rsi loop` (or `propose` / `apply` / `rollback`) synthesizes bounded Tier-1 patches under strict path/byte limits and `PLAN MODE ACTIVE` invariants, gates them against baseline evals, promotes verified SIM entries, or automatically restores pre-apply file snapshots on any regression.

```bash
# Inspect active layered harness and resolved version
affer rsi harness show

# Scaffold editable .affer/harness/ templates and starter evals
affer rsi harness init
affer rsi eval init

# Harvest failures from session history and run the bounded verification loop
affer rsi harvest --all
affer rsi loop --from-sim --dry-run
affer rsi loop --from-sim
```

---

## CLI Reference

| Command | Purpose |
|---|---|
| `affer` / `affer tui` | Interactive terminal UI |
| `affer run [flags] [prompt]` | One-shot agent run (`--print`, `--output-format json\|stream-json`, `--permission-mode`, `--max-turns`) |
| `affer resume` / `affer fork` | Resume or fork an existing session (`--last`, `--before-turn`) |
| `affer sessions <action>` | Manage sessions (`list`, `show`, `fork`, `archive`, `pin`, `rename`, `revert`, `turns`, `queue`, `backfill`, `migrate`) |
| `affer rsi <subcommand>` | `harvest`, `status`, `show`, `mark`, `harness`, `eval`, `propose`, `proposals`, `apply`, `rollback`, `loop` |
| `affer models` | List catalog models & provider availability |
| `affer auth <login\|logout\|status\|list>` | Manage provider credentials (`anthropic`, `openai`, `gemini`, `groq`, `deepseek`, `openrouter`, `ollama`) |
| `affer config <list\|show\|get\|set>` | Inspect or edit JSONC configuration (`~/.config/affer/affer.json` & project `affer.json`) |
| `affer mcp <list\|add\|remove\|get\|serve-proxy>` | Configure stdio / Streamable HTTP MCP servers |
| `affer trust` / `affer untrust` | Trust or revoke project `affer.json` in the current folder |
| `affer telemetry <action>` | Inspect/toggle telemetry (`status`, `enable`, `disable`, `stats`, `rsi`, `inspect`, `clear`, `flush`) |
| `affer serve [--port 3457]` | Start local REST + NDJSON streaming HTTP API |
| `affer doctor` / `affer upgrade` / `affer completion` | Environment checks, release updates, & shell completions (`bash`, `zsh`, `fish`) |

---


## Security & Permission Model

`affer` can edit files and execute shell commands. Keep the default permission mode for normal use; use `acceptEdits` or `bypassPermissions` only in trusted workspaces. The CLI flags `--allowed-tools` and `--disallowed-tools` adjust permission rules for a run: `--allowed-tools` is an allow rule, not a hard whitelist of every tool exposed to the model. Subagent definitions may additionally use a hard exposure filter for their own tool surface.

Project `affer.json` files are untrusted until explicitly approved with `affer trust`. Untrusted project configuration cannot enable hooks, custom shells, MCP/LSP servers, provider redirects, telemetry endpoints, or looser permission rules. Trusting a project means accepting executable configuration in that project: hooks and MCP/LSP servers can run local programs. affer filters credential-shaped variables from subprocess environments by default, but explicitly configured server/hook environment variables are still passed as configured.

Provider keys are resolved from environment variables, then the owner-only `auth.json`, then plaintext config keys (with warnings where applicable). Configuration and credential files are created owner-only (`0600`).

For vulnerability reports, see [SECURITY.md](SECURITY.md).

## Themes

Switch themes live with `/theme <name>` or `Ctrl+T`:

- **`affer`** — Native terminal surface with warm terracotta (`#E07A5F`), amber warning (`#E5A93C`), and 3-tier neutral slate text (`#ECEEF2` · `#A6ACB8` · `#636976`)
- **`catppuccin`** — Mocha palette (`#1E1E2E`) with lavender (`#CBA6F7`) & green (`#A6E3A1`)
- **`gruvbox`** — Retro dark (`#282828`) with warm orange (`#FE8019`) & yellow (`#B8BB26`)
- **`tokyonight`** — Deep indigo (`#1A1B26`) with cyan (`#7DCFFF`) & cobalt (`#7AA2F7`)

Also respects `NO_COLOR`.

### Motion

The TUI animates lightly while it works: a ~1.4s logo intro on launch, a spinner on running tool rows, a breathing star with a shimmer on the activity line, and a breathing composer border while a response streams. Every animated shade is mixed from the active theme's own palette, and animation ticks stop whenever nothing is moving.

Turn motion off with any of `AFFER_NO_ANIMATION=1`, `AFFER_REDUCED_MOTION=1`, `NO_COLOR`, `TERM=dumb`, or `"tui": { "animations": false }` in `affer.json`.

---


## Release Verification

Release workflows cross-compile the npm binaries, smoke-test the Linux binary, publish `SHA256SUMS.txt`, and publish a `provenance.json` manifest containing the package version, commit, workflow run, target names, and byte sizes. After downloading a release asset, verify it with:

```bash
tar -xzf affer-dev-cli-*.tgz
cp SHA256SUMS.txt package/
(cd package && sha256sum --check SHA256SUMS.txt)
```

Reproducible end-to-end byte-for-byte builds are not yet guaranteed across platforms/toolchains, but every distributed binary has a checksum and machine-readable build provenance.

## Architecture

Unidirectional package layering across a single Go module (`github.com/affer-dev/affer`):

```text
cmd/affer/               # Binary entrypoint (cli.Main)
internal/
├── schema/              # Domain types, JSONC parser, rollout & session contracts
├── paths/               # Project root discovery & XDG config/data/SIM/eval paths
├── config/              # Layered JSONC loader, validation, dot-path mutations, auth store
├── eventbus/            # In-process pub/sub, secret scrubbing, rotating logs
├── ai/                  # Provider adapters (Anthropic, OpenAI-compatible, Gemini), SSE, catalog
├── modelselect/         # Connected-first & recent-first model resolution
├── store/               # Pure-Go SQLite (WAL) store & embedded migrations
├── rollout/             # JSONL rollout persistence & reconciliation
├── harness/             # Layered Tier-1 prompt specs & deterministic hrn_* hashing
├── rsi/                 # SIM ledger, failure harvester, offline eval runner, bounded propose/apply/rollback loop
├── permissions/         # Interactive/plan/allow/deny rule evaluation & bash safety checks
├── context/             # AFFER.md hierarchy & @import token budget management
├── compact/             # Conversation windowing & context compaction
├── hooks/               # 8-event shell hook runner (POSIX + Windows)
├── mcp/ & lsp/          # MCP client/bridge and LSP diagnostics manager
├── skills/ & subagents/ # SKILL.md modules and isolated subagent definitions
├── tools/               # 15 built-in tools & LCS unified diff
├── agent/               # Core streaming turn loop & parallel read-only tool dispatch
├── server/              # Local HTTP REST + NDJSON streaming API
├── tui/                 # Bubble Tea + Lip Gloss interactive UI & split-pane /diff viewer
└── cli/                 # CLI parser, completions, live output & subcommands
test/
├── gates/               # End-to-end milestone gate tests
└── mockapi/             # Stateless SSE mock servers for offline integration tests
```

Run verification locally:

```bash
go vet ./...
go test -count=1 ./...
```

---

## License

[MIT](https://github.com/affer-dev/affer-cli/blob/main/package.json)
