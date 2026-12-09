package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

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
// 1,000+ line transcripts stay fast, along with the split body lines for the
// most recent frame so pure scroll/typing updates skip full transcript joins.
type RenderCache struct {
	entries  map[int]renderCacheEntry
	prefixes map[int]renderCacheEntry
	// cfg fingerprints the render-wide parameters (theme, width, modes).
	// A change resets the whole cache; spinnerFrame is per-row instead so
	// spinner ticks don't invalidate every message.
	cfg string

	bodyKey   bodyCacheKey
	bodyLines []string
	bodyValid bool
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
			if m.Thinking != nil && strings.TrimSpace(m.Thinking.Text) != "" && !hideThinking {
				if rawMode {
					mb.WriteString("Thinking: " + m.Thinking.Text + "\n")
				} else {
					mb.WriteString(renderThinkingWidth(m.Thinking, t, width))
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
					mb.WriteString(renderToolRow(row, t, spinnerFrame, width))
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
		return !hideThinking && m.Thinking != nil && strings.TrimSpace(m.Thinking.Text) != ""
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

// renderToolRow renders one tool call as a single header line — state glyph,
// tool name, compact arg summary — with a dim `│`-hung detail block below.
// Edit diffs and write previews fold inline (context collapsed, +/- tinted);
// everything else shows a one-line result preview. ctrl+o expands to the
// full result body.
func renderToolRow(row *ToolRow, t Theme, spinnerFrame string, width int) string {
	glyph := t.Dim.Render("○")
	switch row.State {
	case ToolRunning:
		glyph = t.Accent.Render("◌")
		if spinnerFrame != "" && !t.NoColor {
			// Animated: the running row's glyph becomes the spinner.
			glyph = t.Accent.Render(spinnerFrame)
		}
	case ToolDone:
		glyph = t.Success.Render("●")
	case ToolFailed:
		glyph = t.Error.Render("✗")
	}
	summary := row.Summary
	if summary == "" {
		summary = fmtToolArgs(row.Args)
	}
	header := glyph + " " + t.ToolName.Render(row.Tool)
	if summary != "" {
		header += " " + t.Dim.Render(summary)
	}
	header = ansi.Truncate(header, max(20, width), "…")

	if row.Expanded {
		return header + "\n" + renderResultBody(row, t)
	}
	var detail string
	switch {
	case row.IsError:
		if row.Result == "" {
			return header
		}
		detail = ansi.Truncate("  "+t.Dim.Render("│ ")+t.Error.Render(firstUsefulLine(row.Result)), max(20, width), "…")
	case row.DiffPath != "" || hasDiffBody(row.FullResult):
		detail = renderFoldedDiff(row, t, width)
	case row.Tool == "write" && len(row.Preview) > 0:
		detail = renderFoldedWrite(row, t, width)
	case row.Tool == "patch" && row.State == ToolDone:
		detail = renderPatchSummary(row, t)
	default:
		// read results are raw line-numbered file content — the header path is
		// enough; ctrl+o shows the body.
		if row.Result == "" || row.Tool == "read" {
			return header
		}
		detail = ansi.Truncate("  "+t.Dim.Render("│ ")+t.Dim.Render(row.Result), max(20, width), "…")
	}
	if detail == "" {
		return header
	}
	return header + "\n" + detail
}

// hasDiffBody reports whether a tool result contains a unified diff body
// (an "@@" hunk header), used to pick the folded-diff detail view.
func hasDiffBody(output string) bool {
	for _, ln := range strings.Split(output, "\n") {
		if strings.HasPrefix(ln, "@@ ") || strings.HasPrefix(ln, "diff --git ") {
			return true
		}
	}
	return false
}

// renderFoldedDiff renders a unified diff folded for the transcript: a `┌`
// file header, `│ `-hung lines with red/green +/- tinting, long context runs
// collapsed to a `⋯ n unchanged lines` marker, capped at ~28 lines with a
// ctrl+o hint when truncated.
func renderFoldedDiff(row *ToolRow, t Theme, width int) string {
	lines := strings.Split(strings.TrimSuffix(row.FullResult, "\n"), "\n")
	// Drop everything before the first hunk header ("edited …", "--- a/…",
	// "+++ b/…", "diff --git …") — the ┌ header names the file already.
	start := 0
	for start < len(lines) && !strings.HasPrefix(lines[start], "@@ ") {
		start++
	}
	body := lines[start:]

	path := row.DiffPath
	if path == "" {
		path = row.Summary
	}
	var b strings.Builder
	b.WriteString("  " + t.Dim.Render("┌ ") + t.Dim.Render(path) + "\n")
	indent := "  " + t.Dim.Render("│ ")
	const maxLines = 28
	emitted := 0
	i := 0
	for i < len(body) && emitted < maxLines {
		l := body[i]
		if strings.HasPrefix(l, " ") || l == "" || strings.HasPrefix(l, "\\") {
			// Context run: collapse middle when longer than 4 lines.
			j := i
			for j < len(body) {
				c := body[j]
				if !(strings.HasPrefix(c, " ") || c == "" || strings.HasPrefix(c, "\\")) {
					break
				}
				j++
			}
			run := j - i
			if run > 4 {
				writeFoldedDiffLine(&b, t, indent, body[i])
				b.WriteString(indent + t.Dim.Render("⋯ "+itoa(run-2)+" unchanged lines") + "\n")
				writeFoldedDiffLine(&b, t, indent, body[j-1])
				emitted += 3
			} else {
				for k := i; k < j; k++ {
					writeFoldedDiffLine(&b, t, indent, body[k])
					emitted++
				}
			}
			i = j
			continue
		}
		writeFoldedDiffLine(&b, t, indent, l)
		emitted++
		i++
	}
	if i < len(body) {
		b.WriteString(indent + t.Dim.Render("⋯ ctrl+o for full diff") + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func writeFoldedDiffLine(b *strings.Builder, t Theme, indent, l string) {
	switch {
	case strings.HasPrefix(l, "@@"):
		b.WriteString(indent + t.Dim.Render(l) + "\n")
	case strings.HasPrefix(l, "+"):
		b.WriteString(indent + t.DiffAdd.Render(l) + "\n")
	case strings.HasPrefix(l, "-"):
		b.WriteString(indent + t.DiffDel.Render(l) + "\n")
	default:
		b.WriteString(indent + t.Dim.Render(l) + "\n")
	}
}

// renderFoldedWrite renders a write tool's new content as an all-additions
// preview: `┌ path` header, green `+` lines, folded past ~24 lines.
func renderFoldedWrite(row *ToolRow, t Theme, width int) string {
	const maxLines = 24
	path := row.Summary
	if path == "" {
		path = row.DiffPath
	}
	var b strings.Builder
	b.WriteString("  " + t.Dim.Render("┌ ") + t.Dim.Render(path) + "\n")
	indent := "  " + t.Dim.Render("│ ")
	shown := min(len(row.Preview), maxLines)
	for i := 0; i < shown; i++ {
		b.WriteString(indent + t.DiffAdd.Render("+"+row.Preview[i]) + "\n")
	}
	if len(row.Preview) > shown {
		b.WriteString(indent + t.Dim.Render("⋯ "+itoa(len(row.Preview)-shown)+" more lines · ctrl+o for full content") + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// renderPatchSummary renders a patch result's per-file summary lines
// ("updated x", "created y", …) dimmed under the row, capped at 10 lines.
func renderPatchSummary(row *ToolRow, t Theme) string {
	lines := strings.Split(strings.TrimSuffix(row.FullResult, "\n"), "\n")
	const maxLines = 10
	if len(lines) > maxLines {
		lines = append(lines[:maxLines], "⋯ "+itoa(len(lines)-maxLines)+" more files")
	}
	indent := "  " + t.Dim.Render("│ ")
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(indent + t.Dim.Render(l) + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// firstUsefulLine strips boilerplate prefixes and returns the first
// non-empty line of an error result for the collapsed detail view.
func firstUsefulLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimSpace(ln)
		for _, pre := range []string{"error: ", "Error: ", "failed: ", "FAIL: "} {
			ln = strings.TrimPrefix(ln, pre)
		}
		if ln != "" {
			return truncate(ln, 160)
		}
	}
	return previewLine(s, 120)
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

// renderThinking renders the collapsible reasoning block: a one-line
// `▸ thinking · n lines` header collapsed, the dim body when expanded.
func renderThinking(tb *ThinkingBlock, t Theme) string {
	return renderThinkingWidth(tb, t, 0)
}

func renderThinkingWidth(tb *ThinkingBlock, t Theme, width int) string {
	if !tb.Expanded {
		n := itoa(lineCount(tb.Text))
		word := "lines"
		if n == "1" {
			word = "line"
		}
		return t.Dim.Render("▸ thinking · " + n + " " + word + " · ctrl+o")
	}
	body := indent(tb.Text, "  ")
	if width > 0 {
		body = ansi.Wrap(body, max(20, width), " \t-")
	}
	return t.Dim.Render("▾ thinking") + "\n" + t.Thinking.Render(body)
}

// renderAssistantText styles final assistant text using the rich theme-matched
// markdown renderer (headings, bold, italic, inline code, fenced blocks, lists,
// quotes, links, and tables).
func renderAssistantText(text string, t Theme, width int) string {
	return renderMarkdown(text, t, width)
}

// renderAssistantTextCached styles assistant text with the markdown renderer,
// capping the measure at ~100 columns so prose stays readable on wide terms.
func renderAssistantTextCached(index int, text string, t Theme, width int, cache *RenderCache) string {
	if width > 100 {
		width = 100
	}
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
		parts = append(parts, "↑ "+humanTokens(vm.turnOutputTokens)+" tokens")
	}
	tail := ""
	if len(parts) > 0 {
		tail = t.Dim.Render(" (" + strings.Join(parts, " · ") + ")")
	}
	if animate {
		star := mixStyle(t.Palette.Accent, t.Palette.Strong, breathe(frame, 10)).Bold(true).
			Render(statusStarFrames[frame%len(statusStarFrames)])
		return star + " " + shimmerText(label, t.Palette.Accent, t.Palette.Strong, frame, false) + tail
	}
	return t.Accent.Render("* "+label) + tail
}

func renderComposer(input string, cursor int, t Theme, width int, modelRef, mode string, hasAuth, running, focused bool, vimTag, meter string) string {
	return renderComposerAnimated(input, cursor, t, width, modelRef, mode, hasAuth, running, focused, vimTag, meter, "", -1)
}

// renderComposerAnimated renders the composer; pulse in 0..1 makes the input
// card's border breathe between the palette's Accent and Border colors while
// a response is running (pulse < 0 renders the static border). scroll, when
// non-empty, is a compact "↑ scrolled n/m" indicator appended to the meter.
func renderComposerAnimated(input string, cursor int, t Theme, width int, modelRef, mode string, hasAuth, running, focused bool, vimTag, meter, scroll string, pulse float64) string {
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
	if scroll != "" {
		if leftText != "" {
			leftText += "   "
		}
		leftText += scroll
	}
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
		showCursor := true
		if running {
			placeholder = "Agent is working · type + Enter to queue · Esc to interrupt"
			showCursor = false
		}
		avail := max(4, innerW-3) // "> " + "▏"
		phClipped := ansi.Truncate(placeholder, avail, "…")
		pad := max(0, avail-ansi.StringWidth(phClipped))
		if t.NoColor || !showCursor {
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
		t.Secondary.Render("shift+tab") + t.Dim.Render(" · ") +
		t.Secondary.Render("/help") + t.Dim.Render(" · ") +
		t.Secondary.Render("ctrl+p")

	modePrefix := "▸▸ "
	if modeLabel == "bypass permissions on" {
		modePrefix = "⚠ "
	}
	footer := modeStyle.Render(modePrefix+modeLabel) + vimBadge + coreHints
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
