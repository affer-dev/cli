# AFFER Autonomy — State

## Current objective
Continuously improve AFFER CLI into a top-tier agentic coding harness:
reliability, context engineering, tool execution, DX. Evidence-driven; no
feature garbage.

## Current phase
Improvement cycle 2 — post competitor-UX port.

## Baseline (verified)
- `go build ./...` clean; `go vet ./...` clean; `go test -race` clean on
  agent/tui/tools; full `go test ./...` green.
- Commits this session: 9a60201 (feature commands), 997697b (tests+README),
  bd15cb5 (PipedMode fix — real bug: runPiped was unreachable dead code),
  18e3f5b (`affer run` slash-command parity: custom expand / builtin reject).

## Active task
Cycle 2 complete pending commit of SPEC.md count fix. Next: continue
discovery — candidates: semantic search quality (backlog #4), cross-session
memory depth (#8), or eval-task fixtures for EVALUATIONS.md (#3).

## Findings so far
- Agent loop already has: retry classification w/ OnRetry on all providers,
  parallel read/task batches, permission+hook gates, failure-signal telemetry,
  invalid-args abort (3 rounds), tool-loop detection, 64KiB output cap,
  gitignore-aware walks via `git ls-files`, symlink-safe memory imports.
- Layered harness (`internal/harness`) renders prompt layers cleanly (`base.md`,
  `plan.md`, `tools.md`, `recovery.md`, `models/<family>.md`).
- Repo: `C:/Users/arkyyf/Documents/affer-v5/affer`, Go module
  `github.com/affer-dev/affer`, CGO=0, Bubble Tea TUI, headless `affer run`,
  HTTP `affer serve`. Commands in `internal/cli`, slash commands in `internal/tui`.
- Competitor analysis docs: `../analysis/*.md` (grok-build, claude-code,
  codex-cli, affer-current, comparison).

## Active task
Phase B deficiency scan of agent execution loop (`internal/agent`,
`internal/tools`, `internal/harness`, `internal/context`, `internal/compact`).

## Last completed task
- Ported competitor UX commands (/effort /copy /goal /loop /btw /recap
  /feedback /rename) — committed as 9a60201, all tests green.

## Outstanding blockers
- None. (rea-agents npm frida install-script still pending allow-scripts —
  non-blocking; binary REA not needed for source work.)

## Last verification results
- `go test ./...`: all ok (cached tui/agent, fresh cli 15s, rsi 24s, gates 10s).

## Next recommended action
Inspect agent loop error/retry handling and tool-result truncation; pick P1
item from BACKLOG.md.
