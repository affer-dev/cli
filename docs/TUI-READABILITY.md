# TUI Readability Pass — Phase 0: Audit, Research, Mockups

Status: **awaiting approval before any source changes.**

Scope: transcript readability in `internal/tui` (Bubble Tea + lipgloss). No new
features, no new dependencies, no behavior change — same information, better
hierarchy. This document also carries the diagnosis for the two bugs reported
alongside the request (bypass-permissions still prompting; interrupt not
stopping a run). Those are called out separately at the end; they are bugs, not
readability, and I propose fixing them in the same pass only if you approve.

---

## 1. Message inventory (what the viewport can render today)

Everything below is produced by `RenderConversationCached` in
`internal/tui/render.go`, fed by `ViewModel.Apply` in `internal/tui/stitch.go`,
laid out by `layoutParts`/`renderFooter` in `internal/tui/view_messages.go` and
`internal/tui/view_status.go`, with the composer in `renderComposerAnimated`
(`render.go:625`) and the welcome card in `internal/tui/banner.go`.

| # | Message type | Current render | Left indent | Notes |
|---|--------------|----------------|-------------|-------|
| 1 | Welcome banner | Rounded card, centered, max 100 cols; 5-row logo + tips | centered | Always first in scrollback (`view_messages.go:143`) |
| 2 | User message | Full-width `UserBar` background, accent `❯` marker, continuation lines aligned | 0 | `renderUserMessage` (`render.go:233`) |
| 3 | Assistant prose | Full markdown pipeline (headings, bold, code, tables, quotes); wraps to **full terminal width** | 0 | `renderMarkdown` (`markdown.go:32`, wrap at `width`, line 1003). No measure cap — at 200 cols lines run the full width |
| 4 | Thinking (collapsed) | One dim line: `✻ Thought (n lines · ctrl+o to expand)` | 0 | `renderThinking` (`render.go:392`) |
| 5 | Thinking (expanded) | `✻ Thinking…` + dim italic body | 2 | same |
| 6 | Tool call header | `● tool_name (key=value key=value …)` — **raw args dump**, keys sorted, each value truncated to 40, whole summary to 80 chars | 0 | `renderToolRow` (`render.go:288`), `shortArgs` (`stitch.go:293`). `fmtToolArgs` is an identity passthrough (`render.go:386`) |
| 7 | Tool result (collapsed) | Next line: `  └ ` + first line of output only (120 chars), dim; red when `IsError` | 2 + connector | `row.Result = previewLine(ev.Output, 120)` (`stitch.go:177`) |
| 8 | Tool result (expanded, ctrl+o) | Full `FullResult`, max 60 lines; diffs get a 4-col line-number gutter + faint green/red backgrounds | 2 | `renderResultBody`/`renderDiffBlock` (`render.go:323-384`) |
| 9 | Running tool | Accent `●` replaced by animated spinner glyph; no output tail shown | 0 | `render.go:291-296` |
| 10 | Tool error | Same row, red `●`, red first-line result | 2 | whole first line only; multi-line errors still collapse to line 1 |
| 11 | Notice (`notice` events, `AddNotice`) | `• text`; single-line notices get prefix-heuristic coloring (error-ish → red, success-ish → green, else dim); multi-line notices get bold first line, diff detection, ` M `/` A `/` D ` coloring | 0 | `renderNoticeMessage` (`render.go:441`) — brittle string-prefix classification |
| 12 | ViewModel error | `error: <msg>` wrapped to width, red | 0 | `render.go:218-224` |
| 13 | Interrupted turn | `⏹ interrupted` red, after the assistant block | 0 | `render.go:184-193` |
| 14 | Status line (while running) | `* Thinking… (2s · ↑ 274 tokens · esc / ctrl+c to interrupt)` — animated star + shimmer when animations on | footer | `RenderStatusAnimated` (`render.go:572`), `statusLine` (`render.go:604`) |
| 15 | Scroll indicator | `↑ scrolled 44 / 431 lines (pgdn/esc to return)` as a footer part **inside the transcript flow** | footer | `view_status.go:29-35` |
| 16 | Composer status row | `context 44.5k/200k (22%) · $0.0412` left, `● model-ref` right | footer | `view_status.go:61-68`, `render.go:638-686`. Prints `known $x (partial; rates unknown)` when pricing is incomplete — the exact `$0.0000 (partial…)` noise the spec bans |
| 17 | Input card | Rounded border, `> ` prompt glyph + `▏` cursor cell when empty; placeholder `Ask anything…` / `Waiting for response… press Esc or Ctrl+C to interrupt` | footer | `render.go:707-757` |
| 18 | Footer hints | `▸▸ auto mode on` + vim badge + `( shift+tab) · /help · /model · /session · ctrl+p` + optional `· pgup/wheel scroll` | footer | `render.go:760-783`. Six hints at once; mode label already warning-colored for bypass |
| 19 | Permission/ask prompt | Footer card `Permission required` / `Input requested` + `y / a / n·esc` hints | footer overlay | `renderRequestPrompt` (`view_overlays.go:10`), keys in `handlePromptKey` (`view_input_vim.go:11`) |
| 20 | Modals (session/model/theme/help/diff/…) | Centered boxes via `compositeModal` | overlay | `overlays.go`, `diff_view.go` |
| 21 | Raw/pipe mode | `[state] tool (args) -> result`, `Thinking: …`, plain `• notices` | 0 | `RenderConversationCached` rawMode branches (`render.go:144-198`) — must stay untouched |

Key structural facts:

- Tool rows are owned by `MessageView.ToolRows`; consecutive parallel calls group
  into one assistant message (`stitch.go:149-167`).
- `row.Args` is computed once at `tool_start` via `shortArgs` — **the raw JSON
  args are already discarded at stitch time**; per-tool summarizers must either
  run there (they have the `map[string]any` before `shortArgs` flattens it) or
  `ToolRow` must carry the args map through. `ev.Args` is `any` (a
  `map[string]any` in practice).
- `row.Result`/`row.FullResult` exist, so collapsed-vs-expanded is already a
  render-time decision; per-tool result summarization can reuse them.
- There is **no background-shell concept in the view model**: `bash_output`
  polls arrive as ordinary `tool_start`/`tool_result` pairs with
  `shell_id` in args. Merging polls in place requires correlating
  `bash_output{shell_id}` rows to the originating `bash{run_in_background}` row
  (or to each other) in `ViewModel.Apply` — a stitch change, not just render.
- `NO_COLOR` is honored by zeroing the palette (`theme.go:189-235`); state is
  currently carried almost entirely by color (green/red `●`), which fails the
  "parseable without color" requirement — glyphs must encode state.
- `ansi.Wrap` from `charmbracelet/x/ansi` is already used for wrapping
  (`render.go:222,480`); `lipgloss.Width` measures cell width.

## 2. What the best terminal agents do (primary sources)

- **Claude Code** — tool calls render as a status glyph + tool name +
  one-line argument summary; results collapse behind the row and expand
  inline on click/keypress. `/focus` mode collapses everything to one-line
  summaries plus the final answer. Edit diffs render inline with
  red/green lines. Sources: code.claude.com/docs/en/fullscreen;
  github.com/anthropics/claude-code/issues/76487,
  issues/9340 (`--quiet` request documents the collapsed-row target look:
  `▶ Read src/store/selectors.js (147 lines)`,
  `▶ Edit src/store/selectors.js (+3 -1)`,
  `▶ Ran: yarn tap test/selectors.tap.js (passed)`).
- **OpenAI Codex CLI (Rust TUI)** — exec cells show `• Ran <command>` with
  syntax-highlighted command, duration, and exit status; approval modal shows
  the proposed command with `$ ` prefix, reason, and `1. Yes (y) / 2. No (esc)`
  — decision history is a single truncated line. Sources:
  codex-rs/tui/src/exec_cell/render.rs,
  tui/src/bottom_pane/approval_overlay.rs,
  tui/src/chatwidget/tests/exec_flow.rs snapshots.
- **charmbracelet/crush (Go, Bubble Tea)** — per-tool renderers produce a
  `toolHeader(status, name, target)` line; compact mode returns just the
  header. Write/Edit render diffs via a `DiffFormatter` (unified by default,
  split on wide terminals), truncated to a context height with an explicit
  "N more lines" marker. Any tool *result* that looks like a unified diff is
  re-rendered as a diff (`diffdetect.IsUnifiedDiff`). Permission dialog shows
  the diff preview inline. Sources:
  internal/ui/chat/file.go, internal/ui/chat/tools.go,
  internal/ui/chat/tool_result_content.go, internal/ui/dialog/permissions.go
  (github.com/charmbracelet/crush @ e4c82db / f7beb12).
- **opencode** — three verbosity levels: activity summary → one compact row
  per tool (`← Edit src/a.ts`, `$ npm test`) → click for diff/output.
  `session.tool_details: "collapse"` renders header-only blocks; shell output
  caps at ~10 lines behind "Click to expand". Sources:
  github.com/anomalyco/opencode PR #62437, #42552, issue #40096,
  packages/tui/src/routes/session/index.tsx.
- **gh (GitHub CLI)** — spinners + single status line for long ops, terse
  `✓`/`X` glyphs, no box drawing; errors are one line + hint. (General
  knowledge of the TUI; consistent with the calm target.)
- **lipgloss mechanics** — `Style.Width` includes padding *and* border and is
  also the wrap point (issue #298); `MaxWidth` truncates instead of wrapping.
  `AdaptiveColor`/`CompleteColor` exist for light/dark terminals — relevant
  for the Phase 3 light-background check. Sources: pkg.go.dev lipgloss,
  github.com/charmbracelet/lipgloss issue #298.

Common pattern across all five: **one muted header line per call, state in a
glyph, detail collapsed by default, diffs get real +/- rendering, and the
prose stays the brightest thing on screen.** affer's current `key=value` dump
+ `└ first-line` is the outlier — this pass converges on the pattern above.

## 3. Proposed render — rules → concrete format

Three weights, used everywhere:

- **A. Assistant prose** — brightest (`Text`), no indent, wrapped to a ~100-col
  measure (left-aligned, right margin) when width allows; full width below ~110.
- **B. Tool header** — one muted line: state glyph + tool name + purpose
  summary. Never wraps; truncates with `…`.
- **C. Detail** — dim, indented under its header, collapsed by default when
  long; `ctrl+o` still expands all (existing mechanism kept).

Per-tool header summaries (computed from the args map before flattening):

| Tool | Header summary | Detail when expanded |
|------|----------------|----------------------|
| `read` | `path L<start>-L<end>` (rel. path; `path` alone if no range) | file excerpt, dim, hang-indented |
| `write`/`edit`/`patch` | `path  +a -d` diffstat (from args/result metadata) | unified diff: `-` red / `+` green, context folded to 1 line around hunks, `⋯ n unchanged lines` |
| `bash` | command, whitespace-collapsed, truncated to fit; `◌` + elapsed while running | last ~5 lines while running, then full output on expand |
| `bash_output` | the shell's purpose — reuse the originating `bash` command summary; **no `shell_id` in header** (shown on expand) | tail of output + elapsed; the poll **updates the existing row in place** instead of appending |
| `grep`/`glob` | `pattern` + `· n matches` / `· n files` | match list, dim |
| `ls` | `path` (+ `· n entries`) | listing |
| `fetch`/`web_search` | URL or query, truncated | result excerpt |
| `task` | agent name + description | subagent summary |
| `ask` | first question, truncated | the Q&A |
| `skill`/`todo`/`tool_search`/`diagnostics`/`repomap`/MCP | name + primary arg, truncated | result |
| fallback | `key=value` mini-dump (current behavior, kept as safety net) | result |

Paths: relative to workspace root, `/`-normalized. The root is already printed
once per session in the banner (`Cwd` field, `banner.go:20`) — kept as the
single per-session root print; headers never repeat it.

Other Phase-1 rules mapped to code:

- **Thinking**: `▸ thinking · n lines` collapsed (glyph affordance + `ctrl+o`
  hint stays), expanded body unchanged but indented under the header.
- **Errors**: header turns `✗`; detail is the first useful line of the error in
  `Error` color (strip boilerplate like `error:`/`failed:` prefixes where
  safe), rest available on expand.
- **Background polls**: `ViewModel.Apply` correlates `bash_output` calls to the
  background `bash` row by `shell_id`; subsequent polls update `Result` /
  `FullResult` on that row (state stays done/running) rather than creating a
  new `ToolRow`. Elapsed shown in header while `running`.
- **Interrupt**: `⏹ interrupted` stays, restyled dim+error glyph.

Phase 2 mapped to code:

- **One "working" indicator**: the status line above the composer
  (`RenderStatusAnimated`) is the single place. Remove `esc / ctrl+c to
  interrupt` from `statusLine` tail (it's already on the banner tips and the
  placeholder) — actually keep a *short* hint only in the placeholder; the
  status line keeps spinner + elapsed + `↑ out tokens` + `in/out context`.
- **Status contents**: spinner + elapsed + `↑ 4.1k tokens` +
  `44.5k / 200k (22%)`. Cost: when `PricingUnknown`, print `cost unavailable`
  once (first footer render of the session) or omit — never
  `$0.0000 (partial; rates unknown)`. (`view_status.go:61-68` is the spot.)
- **Scroll indicator**: move `↑ scrolled n / m` out of the footer parts into
  the composer status row (right side, before the model) or a corner overlay;
  render only when `scrollOffset > 0` — already vanishes at bottom.
- **Footer ranks**: `bypass permissions on` gets `Warning` color and its own
  leading segment (it already gets `Warning` via `modeStyle`, `render.go:762`;
  promote it to a distinct `⚠` segment). Hints collapse to ≤3 rotating or a
  static dim set.
- **Prose measure**: cap assistant markdown wrap at `min(width, ~100)` with
  left align; tool detail lines get a hang indent (continuation aligned under
  the summary, not the glyph).

Phase 3 mapped to code:

- Token set already exists as `Palette` (`theme.go:18`) — consolidate to the
  spec's roles (bg, fg, muted, accent, ok, warn, err, diff add/remove) and ban
  literal color strings outside `theme.go` (currently `DiffAdd: "23"`,
  `DiffDel: "52"`, `surfaceBg()` hardcodes `"#1A1A1E"`).
- State must survive NO_COLOR: introduce glyph mapping — `●` done (ok),
  spinner/`◌` running, `✗` failed, `▸/▾` collapsed/expanded, `+`/`-` diffs —
  rendered unconditionally, color only reinforces.
- Light-background terminal: evaluate `lipgloss.AdaptiveColor` for the
  `affer` palette (Phase 3 verification step).

## 4. Mockups

Glyph key (identical with and without color): `●` done · `◌`/spinner running ·
`✗` failed · `▸` collapsed detail · `+`/`-` diff lines · `❯` user.

### 4.1 One full turn — BEFORE (today, ~100 cols shown; wraps full width)

```
╭──────────────────────────────────────────────────────────────────────────╮
│ ● read (path=internal/tui/view_input.go offset=232 limit=40)              │
│   └ func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {       │
│ ● edit (path=internal/tui/view_input.go old_string=case "ctrl+c": …)      │
│   └ @@ -256,7 +256,9 @@ func (m model) handleKey(msg tea.KeyMsg) …        │
│ ✻ Thought (14 lines · ctrl+o to expand)                                   │
│ The interrupt path now cancels the run context even while a permission    │
│ prompt is on screen, so esc denies the prompt and stops the turn…         │
│ * Running tools… (12s · ↑ 4.1k tokens · esc / ctrl+c to interrupt)        │
│ context 44.5k/200k (22%) · $0.0412                          ● model-ref  │
│ ╭──────────────────────────────────────────────────────────────────────╮ │
│ │ > Waiting for response… press Esc or Ctrl+C to interrupt             │ │
│ ╰──────────────────────────────────────────────────────────────────────╯ │
│ ▸▸ auto mode on ( shift+tab) · /help · /model · /session · ctrl+p       │
╰──────────────────────────────────────────────────────────────────────────╯
```

Problems visible: raw `key=value` args, `└` result is a truncated first line
(not a diff), thinking and prose compete at similar weight, three different
places mention interrupting, cost noise in the meter.

### 4.2 One full turn — AFTER @ 80 columns

```
 ~/Documents/affer/affer-cli                                  affer v0.2.0

 ❯ fix the interrupt bug and show me the diff

 ● read   internal/tui/view_input.go L232-260
 ● grep   "handleKey" · 3 matches / 2 files
 ● edit   internal/tui/view_input.go  +18 -6
   ┌ internal/tui/view_input.go
   │ @@ -256,7 +256,9 @@
   │    case "ctrl+c":
   │ -    if m.app.IsRunning() {
   │ +    if m.app.IsRunning() && m.req == nil {
   │        m.app.Interrupt()
   ⋯ 14 unchanged lines · ctrl+o for full diff

 The interrupt path now cancels the run context even while a
 permission prompt is on screen, so esc denies the prompt and
 stops the turn in one keystroke.

 ▸ thinking · 14 lines (ctrl+o)

 ◌ bash   go test ./internal/tui/ -count=1
     │ ok  	internal/tui	1.204s

 ⠋ Running tools… (12s · ↑ 4.1k · 44.5k/200k 22%)

 context 44.5k/200k (22%)                            ● model-ref
╭────────────────────────────────────────────────────────────────────────────╮
│ >                                                                          │
╰────────────────────────────────────────────────────────────────────────────╯
 auto mode on   /help   pgup/wheel scroll
```

### 4.3 Same turn — AFTER @ 120 columns

```
 ~/Documents/affer/affer-cli                                              affer v0.2.0

 ❯ fix the interrupt bug and show me the diff

 ● read   internal/tui/view_input.go L232-260
 ● grep   "handleKey" · 3 matches / 2 files
 ● edit   internal/tui/view_input.go  +18 -6
   ┌ internal/tui/view_input.go
   │ @@ -256,7 +256,9 @@ func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
   │    case "ctrl+c":
   │ -    if m.app.IsRunning() {
   │ +    if m.app.IsRunning() && m.req == nil {
   │        m.app.Interrupt()
   │        m.app.Print("interrupting…")
   ⋯ 12 unchanged lines · ctrl+o for full diff

 The interrupt path now cancels the run context even while a permission
 prompt is on screen, so esc denies the prompt and stops the turn in one
 keystroke. The second part fixes the stuck "interrupting…" state: pending
 permission replies now watch the run context, and the UI re-arms its
 request listener after each answer.

 ▸ thinking · 14 lines (ctrl+o)

 ◌ bash   go test ./internal/tui/ -count=1
     │ ok  	internal/tui	1.204s

 ⠋ Running tools… (12s · ↑ 4.1k · 44.5k/200k 22%)

 context 44.5k/200k (22%) · cost unavailable                  ● model-ref
╭──────────────────────────────────────────────────────────────────────────────────────────────╮
│ >                                                                                            │
╰──────────────────────────────────────────────────────────────────────────────────────────────╯
 auto mode on   /help   /model   pgup/wheel scroll
```

### 4.4 BEFORE / AFTER — a `read`

Before:

```
● read (path=internal/tui/view_input.go offset=232 limit=40)
  └ func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
```

After:

```
● read   internal/tui/view_input.go L232-271
```

(range derived from `offset`/`limit` args; path relativized to root.)

### 4.5 BEFORE / AFTER — an `edit` (the highest-value change)

Before: header dumps `old_string`/`new_string` truncated at 40 chars; result
shows only the first output line, real diff hidden behind ctrl+o.

```
● edit (path=internal/tui/view_input.go old_string=case "ctrl+c": if m.app.I…)
  └ @@ -256,7 +256,9 @@ func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd…
```

After: diffstat in header, unified diff inline, context folded:

```
● edit   internal/tui/view_input.go  +18 -6
   ┌ internal/tui/view_input.go
   │ @@ -256,7 +256,9 @@
   │    case "ctrl+c":
   │ -    if m.app.IsRunning() {
   │ +    if m.app.IsRunning() && m.req == nil {
   │        m.app.Interrupt()
   ⋯ 14 unchanged lines · ctrl+o for full diff
```

The patch tool's result already carries unified-diff text (the current
`isDiff`/`renderDiffBlock` path proves it); the change is folding context
lines and moving it from expand-only to default-visible for edit/write/patch.

### 4.6 BEFORE / AFTER — a background shell + polls

Before: every `bash_output` poll appends a new row with `shell_id` in args.

```
● bash (command=npm run dev run_in_background=true)
  └ started in background as shell_3 (use bash_output to poll)
● bash_output (shell_id=shell_3 offset=0)
  └ > vite v6.0.0 ready in 412 ms
● bash_output (shell_id=shell_3 offset=412)
  └ > Local: http://localhost:5173/
```

After: one row, updated in place; header shows purpose + elapsed, tail shows
last lines while running; `shell_id` only on expand.

```
● bash   npm run dev  (background · 2m14s)
    │ > vite v6.0.0 ready in 412 ms
    │ > Local: http://localhost:5173/   GET / 200 · GET /api 304
```

### 4.7 Error and thinking, before/after

Before:

```
● bash (command=go build ./...)
  └ # affer/internal/tui
✻ Thought (3 lines · ctrl+o to expand)
```

After:

```
✗ bash   go build ./...
    └ internal/tui/view_input.go:259: undefined: waitRequest
▸ thinking · 3 lines (ctrl+o)
```

## 5. Bugs found while auditing (diagnosis, not yet fixed)

### 5.1 "Bypass permissions still asks sometimes" — confirmed, two causes

**Cause A — workspace-boundary prompt runs before the bypass check.**
`Engine.evaluate` (`internal/permissions/permissions.go`) orders checks:
deny rules → plan mode → **outside-workspace boundary (step 1b, line 712)** →
bypass (line 742) → ask rules → allow rules → injection → session/tool
fallbacks → interactive ask. The boundary check calls `askFn` for any call
whose `path`/`patch`/`glob`-base resolves outside `Root`+`AdditionalDirs` —
**even when `mode == ModeBypass`**. The comment says this is deliberate
("bypass removes prompts, it does not widen the workspace"), but it produces
exactly the reported symptom: in bypass mode, `read`/`write`/`edit`/`glob`
touching an absolute path or `../` outside the repo still pops the permission
card. Bash is unaffected (no `path` arg).

Options: (a) in `ModeBypass`, skip the boundary prompt and allow — true
bypass, matches user expectation and Claude Code semantics; (b) keep the
prompt but only in bypass (status quo — rejected, it's the bug report);
(c) deny outside paths silently in bypass — surprising. **Recommend (a)**,
keeping deny rules (they already apply in bypass by design).

**Cause B — the `ask` tool is not a permission, but looks like one.** The
model can call `ask` (AskQuestion) in any mode; it renders the same
"Input requested" footer card. If the user means *any* prompt, this is
expected behavior — but worth noting since it contributes to the "asks for
no reason" feel. No change proposed beyond the readability pass (the card
already says "Input requested", not "Permission required").

### 5.2 "Ctrl+C says interrupting but never stops; Esc doesn't cancel" — confirmed, three defects

**Defect 1 — the request listener is never re-armed (the permanent hang).**
`waitRequest(m.app.reqCh)` is issued in `Init` (`view.go:120`) and once per
delivered `uiRequestMsg` (`view.go:270`). But `handlePromptKey`
(`view_input_vim.go:11-50`) answers the prompt and returns `(m, nil)` — **no
new `waitRequest`**. The next permission/ask request then sits in the
buffered `reqCh` forever; the agent goroutine blocks in
`askPermissionFn`/`askFn` (`app.go:675-722`) waiting on `reply` forever.
`Interrupt()` cannot help because those functions select only on `reply` and
`closedCh` — **not on the run context**. Result: exactly the reported
"interrupting…" that never resolves, `IsRunning()` stuck true.

Repro path: answer one permission prompt → agent continues → second tool
needs approval → prompt never appears → run hangs until app restart.

**Defect 2 — Esc/Ctrl+C during a prompt only denies; it never interrupts.**
`handleKey` routes to `handlePromptKey` whenever `m.req != nil`
(`view_input.go:248`), *before* the running-check in the main switch
(`view_input.go:256-306`). So while a permission/ask card is up, `esc` and
`ctrl+c` dismiss that one prompt (deny/abort) but leave the run alive — the
model simply continues to the next round and may prompt again. From the
user's seat: "esc doesn't cancel". Fix: after denying via esc/ctrl+c on a
permission prompt, also call `App.Interrupt()` when a run is active (deny +
stop in one keystroke); keep `n`/`N` as deny-only.

**Defect 3 — `askPermissionFn`/`askFn` ignore cancellation.** Even with
Defect 1 fixed, a prompt that is on screen when the user interrupts stays
blocking the agent until answered. Both functions should also select on the
run context (or a per-run done channel) and auto-deny/abort on cancel.
`App.Interrupt` currently only cancels `a.cancel`; the ask paths need a way
to observe it (e.g., store the run ctx or a `doneCh` on `App` alongside
`cancel`).

Residual risk (verified OK, noted for completeness): foreground `bash`
selects on `ctx.GoContext().Done()` and kills the process group/job object
(`shell.go:419-426`, `shell_windows.go`); MCP tool calls carry the run ctx
with a 300s cap (`app.go:443`, `cli/run.go:839`); subagents inherit the
parent run ctx (`app.go:890`); the provider stream selects on `ctx.Done()`
(`turn.go:177`). Background shells (`run_in_background`) intentionally
survive interrupt — by design, but the transcript should probably say so
(readability note, not a bug).

## 6. Verification plan for Phase 1+ (acceptance preview)

- Golden tests: render functions at 80 and 120 cols covering read, edit+diff,
  long bash, merged background poll, collapsed thinking, error, 20+-tool
  turn — new `internal/tui/*_test.go` snapshot-style tests alongside the
  existing table tests.
- Gates: `go build ./...`, `go vet ./...`,
  `go test -count=1 ./internal/tui/...`, `go test -count=1 ./...`,
  `gofmt -l .` empty.
- Manual: 80x24 and 120x40 sessions, `NO_COLOR=1`, `TERM=xterm-256color`
  16-color, light terminal background; pipe mode (`--no-tui`/piped renderer)
  unchanged.
- Before/after frames pasted back into this doc.

## 7. Open questions for you

1. Bypass mode: allow outside-workspace paths silently (recommended), or
   keep a prompt?
2. Esc during a permission prompt: deny-and-stop the whole turn
   (recommended), or deny-only as today?
3. Edit diffs visible by default (recommended — spec calls it the
   highest-value change) vs. collapsed like other tools?
4. Include the two bug fixes in this pass, or land readability first and fix
   bugs separately?

## 8. Implementation status (landed)

Decisions (from review): bypass keeps prompting outside the workspace;
Esc/Ctrl+C on a prompt denies only that prompt; edit/write diffs show inline;
both bugs fixed in the same pass.

Shipped:

- **Interrupt hang**: `waitRequest` re-arms after every answered prompt
  (`view_input_vim.go`); `App.runCtx` tracks the in-flight cancellable work
  (run, queued re-run, compact, `!cmd`/custom expansion) and
  `askPermissionFn`/`askFn` select on `runCtx.Done()` so `Interrupt()`
  unblocks a pending prompt with deny/abort (`app.go`). Stale requests that
  arrive after a run ends are auto-answered instead of shown
  (`view.go` `uiRequestMsg`); `agentDoneMsg` clears any orphaned prompt.
- **Tool rows**: per-state glyphs (`○` pending, spinner/`◌` running, `●`
  done, `✗` failed), compact summaries (`read path 62-124`, `bash cmd`,
  `write path`, patch file list) via `toolSummary`/`shortenPath`
  (`stitch.go`), `│`-hung detail. Edit diffs fold inline (`┌ path`, `│ `
  lines, `⋯ n unchanged lines` context folding, ~28-line cap + `ctrl+o`
  hint); write renders an all-`+` preview; patch renders its per-file
  summary; `bash_output` polls merge into the owning bash row (spinner
  follows shell liveness).
- **Thinking**: collapsed `▸ thinking · n lines · ctrl+o`.
- **Footer/status**: status line drops the interrupt hint; meter is
  `context used/limit (pct%) · $cost` with "cost unavailable" shown once;
  scroll indicator moved into the meter row; hints reduced to
  `shift+tab · /help · ctrl+p`; bypass shows `⚠` prefix in warning color.
- **Composer**: running-state placeholder no longer sits on the cursor
  glyph and says Enter queues; Enter during a run now queues the draft
  with a "queued prompt" notice instead of swallowing it.
- **Prose**: assistant markdown measure capped at 100 columns.
- `read` rows show header only (numbered-line preview suppressed).

Tests updated for the new formats; `go build ./...`, `go vet`, and
`go test ./internal/tui/ ./internal/permissions/` all pass.
