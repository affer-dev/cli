package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// Status dot for tool row states.
const statusDot = "●"

// msgFingerprint captures every field that can affect a message's rendered
// output. Comparing fingerprints with == is O(1) to build and uses fast
// runtime string equality, so the cache stays correct even when view-model
// fields are mutated outside ViewModel.Apply.
type msgFingerprint struct {
	role        schema.Role
	text        string
	interrupt   bool
	hasThinking bool
	thinking    thinkingFingerprint
	rows        []rowFingerprint
}

func (a msgFingerprint) equal(b msgFingerprint) bool {
	if a.role != b.role || a.text != b.text || a.interrupt != b.interrupt ||
		a.hasThinking != b.hasThinking || a.thinking != b.thinking || len(a.rows) != len(b.rows) {
		return false
	}
	for i := range a.rows {
		if a.rows[i] != b.rows[i] {
			return false
		}
	}
	return true
}

type thinkingFingerprint struct {
	text     string
	expanded bool
}

type rowFingerprint struct {
	callID     string
	tool       string
	args       string
	state      ToolRowState
	result     string
	fullResult string // only compared when the row is expanded
	isError    bool
	expanded   bool
	spinner    string // spinner glyph, only set for running rows
}

type renderCacheEntry struct {
	fp   msgFingerprint
	text string
}

// RenderCache caches styled message blocks keyed by content fingerprint so
// 1,000+ line transcripts stay fast.
type RenderCache struct {
	entries  map[int]renderCacheEntry
	prefixes map[int]renderCacheEntry
	// cfg fingerprints the render-wide parameters (theme, width, modes).
	// A change resets the whole cache; spinnerFrame is per-row instead so
	// spinner ticks don't invalidate every message.
	cfg string
}

// NewRenderCache returns an empty render cache.
func NewRenderCache() *RenderCache {
	return &RenderCache{entries: map[int]renderCacheEntry{}}
}

func messageFingerprint(m *MessageView, spinnerFrame string) msgFingerprint {
	fp := msgFingerprint{role: m.Role, text: m.Text, interrupt: m.Interrupt}
	if m.Thinking != nil {
		fp.hasThinking = true
		fp.thinking = thinkingFingerprint{text: m.Thinking.Text, expanded: m.Thinking.Expanded}
	}
	for _, r := range m.ToolRows {
		rf := rowFingerprint{
			callID: r.CallID, tool: r.Tool, args: r.Args,
			state: r.State, result: r.Result,
			isError: r.IsError, expanded: r.Expanded,
		}
		if r.State == ToolRunning {
			rf.spinner = spinnerFrame
		}
		if r.Expanded {
			rf.fullResult = r.FullResult
		}
		fp.rows = append(fp.rows, rf)
	}
	return fp
}

// RenderConversation renders the stitched view model to a string.
// Pure: no terminal access. spinnerFrame is the current spinner glyph.
func RenderConversation(vm *ViewModel, t Theme, width int, spinnerFrame string) string {
	return RenderConversationCached(vm, t, width, spinnerFrame, nil, false, false)
}

// RenderConversationCached renders the view model using an optional per-message cache.
func RenderConversationCached(vm *ViewModel, t Theme, width int, spinnerFrame string, cache *RenderCache, rawMode, hideThinking bool) string {
	if width < 20 {
		width = 20
	}
	if cache != nil {
		cfg := fmt.Sprintf("%s|%v|%d|%v|%v", t.Palette.Name, t.NoColor, width, rawMode, hideThinking)
		if cache.cfg != cfg || len(vm.Messages) < len(cache.entries) {
			cache.entries = map[int]renderCacheEntry{}
			cache.prefixes = map[int]renderCacheEntry{}
			cache.cfg = cfg
		}
	}
	var b strings.Builder
	var prevMsg *MessageView
	for idx, m := range vm.Messages {
		if !messageVisible(m, rawMode, hideThinking) {
			continue
		}
		if prevMsg != nil && needsMessageGap(prevMsg, m) {
			b.WriteString("\n")
		}
		prevMsg = m

		fp := msgFingerprint{}
		if cache != nil {
			fp = messageFingerprint(m, spinnerFrame)
			if e, ok := cache.entries[idx]; ok && e.fp.equal(fp) {
				b.WriteString(e.text)
				continue
			}
		}
		var mb strings.Builder
		switch m.Role {
		case schema.RoleUser:
			if rawMode {
				mb.WriteString("> " + m.Text + "\n")
			} else {
				mb.WriteString(renderUserMessage(m.Text, t, width))
				mb.WriteString("\n")
			}
		case schema.RoleAssistant:
			if m.Thinking != nil && m.Thinking.Text != "" && !hideThinking {
				if rawMode {
					mb.WriteString("Thinking: " + m.Thinking.Text + "\n")
				} else {
					mb.WriteString(renderThinking(m.Thinking, t))
					mb.WriteString("\n")
				}
			}
			for ri, row := range m.ToolRows {
				if ri == 0 && mb.Len() > 0 {
					mb.WriteString("\n")
				}
				if rawMode {
					mb.WriteString(fmt.Sprintf("[%s] %s (%s) -> %s\n", row.State, row.Tool, row.Args, row.Result))
				} else {
					mb.WriteString(renderToolRow(row, t, spinnerFrame))
					mb.WriteString("\n")
				}
			}
			if rawMode {
				if strings.TrimSpace(m.Text) != "" {
					if mb.Len() > 0 {
						mb.WriteString("\n")
					}
					mb.WriteString(m.Text + "\n")
				}
			} else if txt := renderAssistantTextCached(idx, m.Text, t, width, cache); txt != "" {
				if mb.Len() > 0 {
					mb.WriteString("\n")
				}
				mb.WriteString(txt)
				mb.WriteString("\n")
			}
			if m.Interrupt {
				if mb.Len() > 0 {
					mb.WriteString("\n")
				}
				if rawMode {
					mb.WriteString("[interrupted]\n")
				} else {
					mb.WriteString(t.Error.Render("⏹ interrupted"))
					mb.WriteString("\n")
				}
			}
		case "":
			if strings.TrimSpace(m.Text) != "" {
				if rawMode {
					mb.WriteString("• " + m.Text + "\n")
				} else {
					mb.WriteString(renderNoticeMessage(m.Text, t, width))
					mb.WriteString("\n")
				}
			}
		}
		rendered := mb.String()
		if cache != nil {
			cache.entries[idx] = renderCacheEntry{fp: fp, text: rendered}
		}
		b.WriteString(rendered)
	}
	if vm.Notice != "" && !vm.noticeEmbedded {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(t.StatusMsg.Render("• " + vm.Notice))
		b.WriteString("\n")
	}
	if vm.Error != "" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(t.Error.Render(ansi.Wrap("error: "+vm.Error, max(20, width), " \t-")))
		b.WriteString("\n")
	}
	return b.String()
}

// renderUserMessage renders a user prompt as the full-width UserBar with an
// Accent "❯" marker on the first line (continuation lines are indented to
// align). Marker and body are styled separately with the same background so
// an inner reset never drops the bar color mid-line. NO_COLOR keeps the
// original plain bar.
func renderUserMessage(text string, t Theme, width int) string {
	if t.NoColor || t.Palette.UserBar == "" {
		return t.UserMsg.Width(width).Render(text)
	}
	const markerW = 3 // " ❯ "
	bar := lipgloss.NewStyle().Background(lipgloss.Color(t.Palette.UserBar))
	marker := bar.Foreground(lipgloss.Color(t.Palette.Accent)).Bold(true).Render(" ❯ ")
	cont := bar.Render(strings.Repeat(" ", markerW))
	body := bar.Foreground(lipgloss.Color(t.Palette.Text)).Width(max(8, width-markerW)).PaddingRight(1).Render(text)
	lines := strings.Split(body, "\n")
	for i := range lines {
		if i == 0 {
			lines[i] = marker + lines[i]
		} else {
			lines[i] = cont + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

func messageVisible(m *MessageView, rawMode, hideThinking bool) bool {
	if m == nil {
		return false
	}
	switch m.Role {
	case schema.RoleUser:
		return true
	case "":
		return strings.TrimSpace(m.Text) != ""
	case schema.RoleAssistant:
		if len(m.ToolRows) > 0 || m.Interrupt || strings.TrimSpace(m.Text) != "" {
			return true
		}
		return !hideThinking && m.Thinking != nil && m.Thinking.Text != ""
	default:
		return false
	}
}

func needsMessageGap(prev, cur *MessageView) bool {
	if prev == nil || cur == nil {
		return false
	}
	// Separate every user prompt, notice, thinking block, tool block, and assistant
	// text turn with 1 blank line so consecutive items never merge into a dense wall.
	_ = prev
	_ = cur
	return true
}

// renderToolRow renders one tool line in the Claude Code style: a
// status dot (green on success, red on error, dim while pending,
// accent while running), the tool name in the tool color, and the
// argument summary in dim parentheses. The result summary sits on the
// next line indented under a dim tree connector.
func renderToolRow(row *ToolRow, t Theme, spinnerFrame string) string {
	dot := t.Dim.Render(statusDot)
	switch row.State {
	case ToolRunning:
		dot = t.Accent.Render(statusDot)
		if spinnerFrame != "" && !t.NoColor {
			// Animated: the running row's dot becomes the spinner glyph.
			dot = t.Accent.Render(spinnerFrame)
		}
	case ToolDone:
		dot = t.Success.Render(statusDot)
	case ToolFailed:
		dot = t.Error.Render(statusDot)
	}
	line := dot + " " + t.ToolName.Render(row.Tool)
	if args := fmtToolArgs(row.Args); args != "" {
		line += " " + t.Dim.Render("("+args+")")
	}
	if row.Result == "" {
		return line
	}
	if row.Expanded {
		return line + "\n" + renderResultBody(row, t)
	}
	connector := "  " + t.Dim.Render("└ ")
	if row.IsError {
		return line + "\n" + connector + t.Error.Render(row.Result)
	}
	return line + "\n" + connector + t.Dim.Render(row.Result)
}

// renderResultBody renders an expanded tool result. When the content
// looks like a unified diff it gets a gutter of dim line numbers and
// faint green/red backgrounds on +/- lines; other content is indented
// and dimmed.
func renderResultBody(row *ToolRow, t Theme) string {
	raw := row.FullResult
	if raw == "" {
		raw = row.Result
	}
	body := strings.TrimSuffix(raw, "\n")
	lines := strings.Split(body, "\n")
	const maxExpandedLines = 60
	if len(lines) > maxExpandedLines {
		extra := len(lines) - maxExpandedLines
		lines = append(lines[:maxExpandedLines], fmt.Sprintf("… (%d more lines)", extra))
		body = strings.Join(lines, "\n")
	}
	if isDiff(lines) {
		return renderDiffBlock(lines, t)
	}
	if t.NoColor {
		return indent(body, "  ")
	}
	if row.IsError {
		return t.Error.Render(indent(body, "  "))
	}
	return t.Dim.Render(indent(body, "  "))
}

func isDiff(lines []string) bool {
	for i, line := range lines {
		if strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "@@ ") {
			return true
		}
		if strings.HasPrefix(line, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "+++ ") {
			return true
		}
	}
	return false
}

// renderDiffBlock renders diff lines with a dim line-number gutter and
// tinted backgrounds for added/removed lines.
func renderDiffBlock(lines []string, t Theme) string {
	var b strings.Builder
	num := 1
	for _, l := range lines {
		gutter := t.DiffNum.Render(fmt.Sprintf("%4d ", num))
		switch {
		case strings.HasPrefix(l, "diff --git"), strings.HasPrefix(l, "@@"):
			b.WriteString(t.Dim.Render(fmt.Sprintf("     %s", l)))
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
			b.WriteString(t.Dim.Render(fmt.Sprintf("     %s", l)))
		case strings.HasPrefix(l, "+"):
			b.WriteString(gutter + t.DiffAdd.Render("  "+l))
			num++
		case strings.HasPrefix(l, "-"):
			b.WriteString(t.DiffNum.Render("     ") + t.DiffDel.Render("  "+l))
		default:
			b.WriteString(gutter + t.Dim.Render("  "+l))
			num++
		}
		b.WriteString("\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func fmtToolArgs(args string) string {
	return args
}

// renderThinking renders the collapsible reasoning block with a
// ✻-prefixed header; the body is dim italic when expanded.
func renderThinking(tb *ThinkingBlock, t Theme) string {
	if !tb.Expanded {
		n := itoa(lineCount(tb.Text))
		word := "lines"
		if n == "1" {
			word = "line"
		}
		return t.Dim.Render("✻ Thought (" + n + " " + word + " · ctrl+o to expand)")
	}
	return t.Dim.Render("✻ Thinking…") + "\n" + t.Thinking.Render(indent(tb.Text, "  "))
}

// renderAssistantText styles final assistant text using the rich theme-matched
// markdown renderer (headings, bold, italic, inline code, fenced blocks, lists,
// quotes, links, and tables).
func renderAssistantText(text string, t Theme, width int) string {
	return renderMarkdown(text, t, width)
}

func renderAssistantTextCached(index int, text string, t Theme, width int, cache *RenderCache) string {
	cut := strings.LastIndex(text, "\n\n")
	if cache == nil || cut < 0 {
		return renderAssistantText(text, t, width)
	}
	prefix, tail := text[:cut+2], text[cut+2:]
	if strings.Count(prefix, "```")%2 != 0 || strings.Count(prefix, "~~~")%2 != 0 {
		return renderAssistantText(text, t, width)
	}
	// Theme/width are covered by cache.cfg; the fingerprint only needs the
	// prefix text itself.
	fp := msgFingerprint{text: prefix}
	if cache.prefixes == nil {
		cache.prefixes = map[int]renderCacheEntry{}
	}
	entry := cache.prefixes[index]
	if !entry.fp.equal(fp) {
		entry = renderCacheEntry{fp: fp, text: renderAssistantText(prefix, t, width)}
		cache.prefixes[index] = entry
	}
	renderedTail := renderAssistantText(tail, t, width)
	if renderedTail == "" {
		return entry.text
	}
	if entry.text == "" {
		return renderedTail
	}
	return strings.TrimRight(entry.text, "\n") + "\n\n" + renderedTail
}

func renderNoticeMessage(text string, t Theme, width int) string {
	if t.NoColor {
		return "• " + text
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) == 1 {
		low := strings.ToLower(strings.TrimSpace(text))
		dot := t.Accent.Render("• ")
		switch {
		case strings.HasPrefix(low, "unknown command"),
			strings.HasPrefix(low, "cannot "),
			strings.HasPrefix(low, "usage:"),
			strings.Contains(low, " failed"):
			return t.Error.Render("• ") + t.Error.Render(text)
		case strings.HasPrefix(low, "resumed session"),
			strings.HasPrefix(low, "new session"),
			strings.HasPrefix(low, "context compacted"),
			strings.HasPrefix(low, "reloaded "),
			strings.HasPrefix(low, "theme set"),
			strings.HasPrefix(low, "model set"),
			strings.HasPrefix(low, "model switched"),
			strings.HasPrefix(low, "plan mode"),
			strings.HasPrefix(low, "queued prompt"):
			return t.Success.Render("• ") + t.Text.Render(text)
		default:
			return dot + t.Dim.Render(text)
		}
	}

	var b strings.Builder
	var diffBuf []string
	flushDiff := func() {
		if len(diffBuf) == 0 {
			return
		}
		if isDiff(diffBuf) {
			b.WriteString(renderDiffBlock(diffBuf, t))
		} else {
			for _, dl := range diffBuf {
				b.WriteString(t.Dim.Render(ansi.Wrap(dl, max(20, width), " \t-")))
				b.WriteString("\n")
			}
			diffBuf = nil
			return
		}
		b.WriteString("\n")
		diffBuf = nil
	}

	inDiff := false
	for i, ln := range lines {
		if i == 0 {
			b.WriteString(t.Accent.Render("• ") + t.Text.Bold(true).Render(ln) + "\n")
			continue
		}
		tr := strings.TrimSpace(ln)
		if !inDiff && (strings.HasPrefix(ln, "diff --git") || strings.HasPrefix(ln, "--- ") || strings.HasPrefix(ln, "@@ ")) {
			inDiff = true
		}
		if inDiff {
			diffBuf = append(diffBuf, ln)
			continue
		}
		switch {
		case strings.HasPrefix(ln, "  M ") || strings.HasPrefix(ln, " M "):
			b.WriteString(t.Bold.Render(ln) + "\n")
		case strings.HasPrefix(ln, "  A ") || strings.HasPrefix(ln, " A "):
			b.WriteString(t.Success.Render(ln) + "\n")
		case strings.HasPrefix(ln, "  D ") || strings.HasPrefix(ln, " D "):
			b.WriteString(t.Error.Render(ln) + "\n")
		case strings.HasPrefix(tr, "... "):
			b.WriteString(t.Accent.Render(ln) + "\n")
		default:
			b.WriteString(t.Dim.Render(ln) + "\n")
		}
	}
	flushDiff()
	return strings.TrimSuffix(b.String(), "\n")
}

func lineCount(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n") + 1
	if strings.HasSuffix(s, "\n") {
		n--
	}
	return n
}

func indent(s, pad string) string {
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = pad + l
	}
	return strings.Join(lines, "\n")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// RenderStatus renders the pulsing activity line while a run is in
// flight: `* Thinking… (2s · ↑ 274 tokens · esc / ctrl+c to interrupt)`.
func RenderStatus(vm *ViewModel, t Theme, elapsed time.Duration) string {
	return RenderStatusAnimated(vm, t, elapsed, 0, false)
}

// RenderStatusAnimated is RenderStatus with motion: when animate is true the
// leading "*" becomes a breathing star glyph and the label carries a soft
// shimmer between the palette's Accent and Strong colors. frame is the UI
// animation frame counter (one step per 100ms spinner tick).
func RenderStatusAnimated(vm *ViewModel, t Theme, elapsed time.Duration, frame int, animate bool) string {
	animate = animate && !t.NoColor
	switch vm.Status {
	case schema.PhaseGenerating:
		return statusLine("Generating…", vm, t, elapsed, frame, animate)
	case schema.PhaseThinking:
		return statusLine("Thinking…", vm, t, elapsed, frame, animate)
	case schema.PhaseTool:
		return statusLine("Running tools…", vm, t, elapsed, frame, animate)
	case schema.PhaseWaitingPermission:
		if animate {
			st := mixStyle(t.Palette.Error, t.Palette.Warning, breathe(frame, 14))
			return st.Render(statusStarFrames[frame%len(statusStarFrames)] + " Waiting for permission…")
		}
		return t.Error.Render("* Waiting for permission…")
	}
	return t.Dim.Render("")
}

// fmtElapsed renders a run duration compactly: 9s, 1m 05s, 1h 02m.
func fmtElapsed(d time.Duration) string {
	secs := int(d.Seconds())
	switch {
	case secs < 60:
		return itoa(secs) + "s"
	case secs < 3600:
		return fmt.Sprintf("%dm %02ds", secs/60, secs%60)
	default:
		return fmt.Sprintf("%dh %02dm", secs/3600, (secs%3600)/60)
	}
}

func statusLine(label string, vm *ViewModel, t Theme, elapsed time.Duration, frame int, animate bool) string {
	var parts []string
	if vm != nil && vm.StatusDetail != "" {
		parts = append(parts, vm.StatusDetail)
	}
	if secs := int(elapsed.Seconds()); secs > 0 {
		parts = append(parts, fmtElapsed(elapsed))
	}
	if vm != nil && vm.turnOutputTokens > 0 {
		parts = append(parts, "↑ "+itoa(int(vm.turnOutputTokens))+" tokens")
	}
	parts = append(parts, "esc / ctrl+c to interrupt")
	tail := t.Dim.Render(" (" + strings.Join(parts, " · ") + ")")
	if animate {
		star := mixStyle(t.Palette.Accent, t.Palette.Strong, breathe(frame, 10)).Bold(true).
			Render(statusStarFrames[frame%len(statusStarFrames)])
		return star + " " + shimmerText(label, t.Palette.Accent, t.Palette.Strong, frame, false) + tail
	}
	return t.Accent.Render("* "+label) + tail
}

// RenderRunningHintWithQueue renders the active-turn status line with queue count
// and keyboard hints (Tab to queue, Esc / Ctrl+C to interrupt).
func RenderRunningHintWithQueue(t Theme, width, queued int) string {
	return RenderRunningHintAnimated(t, width, queued, 0, false)
}

// RenderRunningHintAnimated is RenderRunningHintWithQueue with a gently
// pulsing "●" (Accent ↔ Strong) when animate is true.
func RenderRunningHintAnimated(t Theme, width, queued, frame int, animate bool) string {
	if width < 20 {
		width = 20
	}
	qLabel := ""
	if queued > 0 {
		qLabel = fmt.Sprintf(" (%d queued)", queued)
	}
	if t.NoColor {
		return ansi.Truncate("● Response running"+qLabel+" · Tab queue draft · Esc or Ctrl+C to interrupt", width, "…")
	}
	dot := t.Accent.Bold(true).Render("● ")
	if animate {
		dot = mixStyle(t.Palette.Accent, t.Palette.Strong, breathe(frame, 16)).Bold(true).Render("● ")
	}
	line := dot +
		t.Text.Bold(true).Render("Response running"+qLabel) +
		t.Dim.Render(" · ") +
		t.Accent.Bold(true).Render("Tab") +
		t.Dim.Render(" queue · ") +
		t.Accent.Bold(true).Render("Esc") +
		t.Dim.Render(" / ") +
		t.Accent.Bold(true).Render("Ctrl+C") +
		t.Dim.Render(" interrupt")
	return ansi.Truncate(line, width, "…")
}

func renderComposer(input string, cursor int, t Theme, width int, modelRef, mode string, hasAuth, running, focused bool, vimTag, meter string) string {
	return renderComposerAnimated(input, cursor, t, width, modelRef, mode, hasAuth, running, focused, vimTag, meter, -1)
}

// renderComposerAnimated renders the composer; pulse in 0..1 makes the input
// card's border breathe between the palette's Accent and Border colors while
// a response is running (pulse < 0 renders the static border).
func renderComposerAnimated(input string, cursor int, t Theme, width int, modelRef, mode string, hasAuth, running, focused bool, vimTag, meter string, pulse float64) string {
	if width < 24 {
		width = 24
	}
	var b strings.Builder

	// Single-row status bar above composer: context meter left, active model indicator right.
	modelPlain := modelRef
	var rightStatus string
	if hasAuth {
		modelPlain = "● " + modelRef
		rightStatus = t.Accent.Render("● ") + t.Secondary.Render(modelRef)
	} else if strings.TrimSpace(modelRef) == "" {
		modelPlain = "⚠ no model connected · /connect"
		rightStatus = t.Error.Render("⚠ no model connected") + t.Dim.Render(" · ") + t.Secondary.Render("/connect")
	} else {
		modelPlain = "⚠ " + modelRef + " (no key · /connect)"
		rightStatus = t.Error.Render("⚠ ") + t.Secondary.Render(modelRef) + t.Dim.Render(" (no key · ") + t.Secondary.Render("/connect") + t.Dim.Render(")")
	}

	leftText := meter
	minGap := 2
	if leftText != "" {
		leftW := ansi.StringWidth(leftText)
		rightW := ansi.StringWidth(modelPlain)
		if leftW+minGap+rightW > width {
			// Preserve left context meter up to the remaining budget, then clip model cleanly.
			maxLeft := width - minGap - 16
			if maxLeft < 12 {
				maxLeft = max(4, width-minGap-8)
			}
			if leftW > maxLeft {
				leftText = ansi.Truncate(leftText, maxLeft, "…")
				leftW = ansi.StringWidth(leftText)
			}
			maxRight := max(6, width-minGap-leftW)
			if hasAuth {
				clippedModel := ansi.Truncate(modelRef, max(4, maxRight-2), "…")
				rightStatus = t.Accent.Render("● ") + t.Secondary.Render(clippedModel)
			} else {
				clippedPlain := ansi.Truncate(modelPlain, maxRight, "…")
				rightStatus = t.Error.Render(clippedPlain)
			}
		}
		gap := max(1, width-leftW-ansi.StringWidth(rightStatus))
		b.WriteString(t.Dim.Render(leftText) + strings.Repeat(" ", gap) + rightStatus + "\n")
	} else {
		if ansi.StringWidth(rightStatus) > width {
			rightStatus = ansi.Truncate(rightStatus, width, "…")
		}
		if pad := width - lipgloss.Width(rightStatus); pad > 0 {
			b.WriteString(strings.Repeat(" ", pad))
		}
		b.WriteString(rightStatus + "\n")
	}

	// Transparent rounded input card: 1-col border + 1..2-col inner horizontal padding each side.
	padX := composerPadX(width)
	innerW := width - 2 - padX*2
	if innerW < 12 {
		innerW = 12
	}

	borderColor := lipgloss.Color(t.Palette.Border)
	if focused {
		borderColor = lipgloss.Color(t.Palette.Accent)
	}
	if running && pulse >= 0 {
		borderColor = lipgloss.Color(mixHexColor(t.Palette.Accent, t.Palette.Border, clamp01(pulse)*0.75))
	}
	promptColor := lipgloss.Color(t.Palette.Accent)
	if running {
		promptColor = lipgloss.Color(t.Palette.Dim)
	}

	renderInputLine := func(content string, isFirst bool) string {
		prefix := "  "
		if isFirst {
			prefix = "> "
		}
		avail := max(4, innerW-2)
		clipped := ansi.Truncate(content, avail, "…")
		pad := max(0, avail-ansi.StringWidth(clipped))
		if t.NoColor {
			return prefix + clipped + strings.Repeat(" ", pad)
		}
		pSt := lipgloss.NewStyle().Foreground(promptColor).Bold(true)
		tSt := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text))
		return pSt.Render(prefix) + tSt.Render(clipped) + strings.Repeat(" ", pad)
	}

	var cardLines []string
	if input == "" {
		placeholder := `Ask anything...  try "fix the failing tests"`
		if running {
			placeholder = "Waiting for response… press Esc or Ctrl+C to interrupt"
		}
		avail := max(4, innerW-3) // "> " + "▏"
		phClipped := ansi.Truncate(placeholder, avail, "…")
		pad := max(0, avail-ansi.StringWidth(phClipped))
		if t.NoColor {
			cardLines = append(cardLines, "> "+phClipped+strings.Repeat(" ", pad))
		} else {
			pSt := lipgloss.NewStyle().Foreground(promptColor).Bold(true)
			curSt := lipgloss.NewStyle().Foreground(promptColor)
			phSt := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))
			cardLines = append(cardLines, pSt.Render("> ")+curSt.Render("▏")+phSt.Render(phClipped)+strings.Repeat(" ", pad))
		}
	} else {
		lines := visibleComposerLines(input, cursor, max(4, innerW-2))
		for i, l := range lines {
			cardLines = append(cardLines, renderInputLine(l, i == 0))
		}
	}

	cardBody := strings.Join(cardLines, "\n")
	var card string
	if t.NoColor {
		card = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, padX).Render(cardBody)
	} else {
		card = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(borderColor).
			Padding(0, padX).
			Render(cardBody)
	}
	b.WriteString(card + "\n")

	modeLabel := ModeLabel(mode)
	modeStyle := t.Accent
	if modeLabel == "bypass permissions on" {
		modeStyle = t.Warning
	}
	vimBadge := ""
	if vimTag != "" {
		vimBadge = " " + t.Secondary.Render("["+vimTag+"]")
	}

	coreHints := t.Dim.Render(" (") +
		t.Secondary.Render("shift+tab") + t.Dim.Render(") · ") +
		t.Secondary.Render("/help") + t.Dim.Render(" · ") +
		t.Secondary.Render("/model") + t.Dim.Render(" · ") +
		t.Secondary.Render("/session") + t.Dim.Render(" · ") +
		t.Secondary.Render("ctrl+p")
	scrollHint := t.Dim.Render(" · ") + t.Secondary.Render("pgup/wheel") + t.Dim.Render(" scroll")

	footer := modeStyle.Render("▸▸ "+modeLabel) + vimBadge + coreHints
	if lipgloss.Width(footer+scrollHint) <= width {
		footer += scrollHint
	}
	b.WriteString(ansi.Truncate(footer, width, "…"))
	return b.String()
}

func insertCursorGlyph(s string, cursor int) string {
	r := []rune(s)
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(r) {
		cursor = len(r)
	}
	return string(r[:cursor]) + "▏" + string(r[cursor:])
}

// ModeLabel maps a permissions defaultMode value to the footer label.
func ModeLabel(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "acceptedits", "accept-edits":
		return "accept edits on"
	case "plan":
		return "plan mode on"
	case "bypasspermissions", "bypass-permissions":
		return "bypass permissions on"
	default:
		return "auto mode on"
	}
}

var _ = lipgloss.NewStyle // keep lipgloss import stable
