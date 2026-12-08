# AFFER Autonomy — Research

## Verified competitor surface (this cycle)
Full command inventories captured for grok 2.0.13, claude 2.1.337,
codex-cli 0.174.0 via `--help` + official docs. See `../analysis/`.

Key differentiators observed:
- Claude Code: strongest hook/lifecycle system, subagents, /btw-style side
  queries, permission modes, checkpoint rewind.
- Codex CLI: sandboxed exec model, `codex exec` headless parity, MCP, goals.
- Grok Build: /loop-style recurring runs, effort tiers, compact UX.

## AFFER existing strengths (from code inspection)
- Pure-Go, CGO=0; SQLite store; MCP + LSP + hooks + subagents + skills already
  implemented (`internal/mcp`, `internal/lsp`, `internal/hooks`,
  `internal/subagents`, `internal/skills`).
- Layered harness prompt customization (`internal/harness`).
- Headless `affer run` + HTTP `affer serve` parity with TUI.
- Declarative slash-command registry with arg completion (`internal/tui/commands.go`).

## Open research questions
- Does affer dedupe/compact tool results before model context? (inspect tools)
- Retry classification on provider 429/5xx vs tool-arg errors?
- Cross-session memory: what does RSI persist vs what's session-scoped?
