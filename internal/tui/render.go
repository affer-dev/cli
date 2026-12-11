package tui

import (
	"fmt"
	"strconv"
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
	subagentRev uint64
	rows        []rowFingerprint
}

func (a msgFingerprint) equal(b msgFingerprint) bool {
	if a.role != b.role || a.text != b.text || a.interrupt != b.interrupt ||
		a.hasThinking != b.hasThinking || a.thinking != b.thinking || a.subagentRev != b.subagentRev || len(a.rows) != len(b.rows) {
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
	text     string // only populated when expanded or rawMode
	lines    int    // used when collapsed in rich mode
	nonEmpty bool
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
	fp    msgFingerprint
	text  string
	lines []string
}

// RenderCache caches styled message blocks (both joined text and pre-split
// lines) keyed by content fingerprint so 1,000+ line transcripts stay fast,
// along with cached banner lines and the assembled body lines for the most
// recent frame.
type RenderCache struct {
	entries  map[int]renderCacheEntry
	prefixes map[int]renderCacheEntry
	// cfg fingerprints the render-wide parameters (theme, width, modes).
	// A change resets the whole cache; spinnerFrame is per-row instead so
	// spinner ticks don't invalidate every message.
	cfg string

	bannerText  string
	bannerLines []string

	bodyKey   bodyCacheKey
	bodyLines []string
	bodyValid bool
}

// NewRenderCache returns an empty render cache.
func NewRenderCache() *RenderCache {
	return &RenderCache{entries: map[int]renderCacheEntry{}}
}

func messageFingerprint(m *MessageView, spinnerFrame string, rawMode bool) msgFingerprint {
	return messageFingerprintWithVM(nil, m, spinnerFrame, rawMode)
}

func messageFingerprintWithVM(vm *ViewModel, m *MessageView, spinnerFrame string, rawMode bool) msgFingerprint {
	fp := msgFingerprint{role: m.Role, text: m.Text, interrupt: m.Interrupt}
	if m.Thinking != nil {
		fp.hasThinking = true
		if m.Thinking.Expanded || rawMode {
			fp.thinking = thinkingFingerprint{text: m.Thinking.Text, expanded: m.Thinking.Expanded}
		} else {
			nonEmpty := strings.TrimSpace(m.Thinking.Text) != ""
			lines := 0
			if nonEmpty {
				lines = lineCount(m.Thinking.Text)
			}
			fp.thinking = thinkingFingerprint{lines: lines, nonEmpty: nonEmpty, expanded: false}
		}
	}
	hasTask := false
	for _, r := range m.ToolRows {
		if r.Tool == "task" {
			hasTask = true
		}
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
	if hasTask && vm != nil && vm.Subagents != nil {
		fp.subagentRev = vm.Subagents.Rev()
	}
	return fp
}

// RenderConversation renders the stitched view model to a string.
// Pure: no terminal access. spinnerFrame is the current spinner glyph.
func RenderConversation(vm *ViewModel, t Theme, width int, spinnerFrame string) string {
	return RenderConversationCached(vm, t, width, spinnerFrame, nil, false, false)
}

func splitRenderedBlock(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

func ensureRenderCacheConfig(vm *ViewModel, t Theme, width int, cache *RenderCache, rawMode, hideThinking bool) {
	if cache == nil {
		return
	}
	cfg := fmt.Sprintf("%s|%v|%d|%v|%v", t.Palette.Name, t.NoColor, width, rawMode, hideThinking)
	if cache.cfg != cfg || len(vm.Messages) < len(cache.entries) {
		cache.entries = map[int]renderCacheEntry{}
		cache.prefixes = map[int]renderCacheEntry{}
		cache.cfg = cfg
	}
}

func renderMessageEntry(vm *ViewModel, idx int, m *MessageView, t Theme, width int, spinnerFrame string, cache *RenderCache, rawMode, hideThinking bool) renderCacheEntry {
	fp := msgFingerprint{}
	if cache != nil {
		fp = messageFingerprintWithVM(vm, m, spinnerFrame, rawMode)
		if e, ok := cache.entries[idx]; ok && e.fp.equal(fp) {
			if e.lines == nil && e.text != "" {
				e.lines = splitRenderedBlock(e.text)
				cache.entries[idx] = e
			}
			return e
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
		for ri := 0; ri < len(m.ToolRows); ri++ {
			row := m.ToolRows[ri]
			if ri == 0 && mb.Len() > 0 {
				mb.WriteString("\n")
			}
			if rawMode {
				mb.WriteString(fmt.Sprintf("[%s] %s (%s) -> %s\n", row.State, row.Tool, row.Args, row.Result))
				continue
			}
			if row.Tool == "task" {
				end := ri + 1
				for end < len(m.ToolRows) && m.ToolRows[end].Tool == "task" {
					end++
				}
				var reg *SubagentRegistry
				mainModel := ""
				if vm != nil {
					reg = vm.Subagents
					mainModel = vm.MainModel
				}
				mb.WriteString(renderAgentsTree(m.ToolRows[ri:end], reg, mainModel, t, spinnerFrame, width))
				mb.WriteString("\n")
				ri = end - 1
				continue
			}
			mb.WriteString(renderToolRow(row, t, spinnerFrame, width))
			mb.WriteString("\n")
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
	entry := renderCacheEntry{
		fp:    fp,
		text:  rendered,
		lines: splitRenderedBlock(rendered),
	}
	if cache != nil {
		cache.entries[idx] = entry
	}
	return entry
}

// RenderConversationCached renders the view model using an optional per-message cache.
func RenderConversationCached(vm *ViewModel, t Theme, width int, spinnerFrame string, cache *RenderCache, rawMode, hideThinking bool) string {
	if width < 20 {
		width = 20
	}
	ensureRenderCacheConfig(vm, t, width, cache, rawMode, hideThinking)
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
		entry := renderMessageEntry(vm, idx, m, t, width, spinnerFrame, cache, rawMode, hideThinking)
		b.WriteString(entry.text)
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

// RenderConversationLinesCached renders the view model directly into pre-split
// display lines using the per-message line cache, avoiding full-transcript
// string concatenation and strings.Split over unchanged messages on every frame.
func RenderConversationLinesCached(vm *ViewModel, t Theme, width int, spinnerFrame string, cache *RenderCache, rawMode, hideThinking bool) []string {
	if width < 20 {
		width = 20
	}
	ensureRenderCacheConfig(vm, t, width, cache, rawMode, hideThinking)
	var lines []string
	if cache != nil && len(cache.bodyLines) > 0 {
		lines = make([]string, 0, len(cache.bodyLines)+16)
	}
	var prevMsg *MessageView
	hasContent := false
	for idx, m := range vm.Messages {
		if !messageVisible(m, rawMode, hideThinking) {
			continue
		}
		if prevMsg != nil && needsMessageGap(prevMsg, m) {
			lines = append(lines, "")
			hasContent = true
		}
		prevMsg = m
		entry := renderMessageEntry(vm, idx, m, t, width, spinnerFrame, cache, rawMode, hideThinking)
		if len(entry.lines) > 0 {
			lines = append(lines, entry.lines...)
			hasContent = true
		}
	}
	if vm.Notice != "" && !vm.noticeEmbedded {
		if hasContent {
			lines = append(lines, "")
		}
		lines = append(lines, strings.Split(t.StatusMsg.Render("• "+vm.Notice), "\n")...)
		hasContent = true
	}
	if vm.Error != "" {
		if hasContent {
			lines = append(lines, "")
		}
		lines = append(lines, strings.Split(t.Error.Render(ansi.Wrap("error: "+vm.Error, max(20, width), " \t-")), "\n")...)
		hasContent = true
	}
	if !hasContent {
		return nil
	}
	return lines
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
	hasDiff := !row.IsError && (row.DiffPath != "" || hasDiffBody(row.FullResult))
	var diffFiles []parsedDiffFile
	var diffAdded, diffRemoved int
	if hasDiff {
		diffFiles = parseInlineDiff(row.FullResult)
		for _, f := range diffFiles {
			diffAdded += f.added
			diffRemoved += f.removed
		}
	}

	summary := row.Summary
	if summary == "" {
		summary = fmtToolArgs(row.Args)
	}
	if summary == "" && row.DiffPath != "" {
		summary = row.DiffPath
	}
	if summary == "" && len(diffFiles) == 1 && diffFiles[0].path != "" {
		summary = diffFiles[0].path
	}
	header := glyph + " " + t.ToolName.Render(row.Tool)
	if summary != "" {
		if hasDiff || row.Tool == "patch" || row.Tool == "edit" {
			header += " " + t.Text.Render(summary)
		} else {
			header += " " + t.Dim.Render(summary)
		}
	}
	if hasDiff {
		header += formatDiffStats(diffAdded, diffRemoved, t)
	}
	header = ansi.Truncate(header, max(20, width), "…")

	if row.Expanded {
		if !row.IsError && row.Tool == "write" && len(row.Preview) > 0 {
			return header + "\n" + renderExpandedWrite(row, t, width)
		}
		return header + "\n" + renderResultBody(row, t)
	}
	var detail string
	switch {
	case row.IsError:
		if row.Result == "" {
			return header
		}
		detail = ansi.Truncate("  "+t.Dim.Render("│ ")+t.Error.Render(firstUsefulLine(row.Result)), max(20, width), "…")
	case hasDiff:
		detail = renderFoldedDiffFiles(diffFiles, t, width)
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

type parsedDiffFile struct {
	path    string
	added   int
	removed int
	hunks   []parsedDiffHunk
}

type parsedDiffHunk struct {
	oldStart int
	newStart int
	lines    []parsedDiffLine
}

type parsedDiffLine struct {
	kind   byte // '-', '+', ' '
	oldNum int
	newNum int
	text   string
}

func formatDiffStats(added, removed int, t Theme) string {
	if added == 0 && removed == 0 {
		return ""
	}
	var parts []string
	if added > 0 {
		parts = append(parts, t.Success.Render("+"+strconv.Itoa(added)))
	}
	if removed > 0 {
		parts = append(parts, t.Error.Render("-"+strconv.Itoa(removed)))
	}
	return "  " + strings.Join(parts, " ")
}

func parseInlineHunkHeader(ln string) (oldStart, newStart int, ok bool) {
	if !strings.HasPrefix(ln, "@@ ") {
		return 0, 0, false
	}
	rest := strings.TrimPrefix(ln, "@@ ")
	end := strings.Index(rest, " @@")
	if end < 0 {
		return 0, 0, false
	}
	fields := strings.Fields(rest[:end])
	oldStart, newStart = 1, 1
	var gotOld, gotNew bool
	for _, f := range fields {
		if strings.HasPrefix(f, "-") && !gotOld {
			numStr := strings.TrimPrefix(f, "-")
			if c := strings.IndexByte(numStr, ','); c >= 0 {
				numStr = numStr[:c]
			}
			if n, err := strconv.Atoi(numStr); err == nil {
				oldStart = n
				gotOld = true
			}
		} else if strings.HasPrefix(f, "+") && !gotNew {
			numStr := strings.TrimPrefix(f, "+")
			if c := strings.IndexByte(numStr, ','); c >= 0 {
				numStr = numStr[:c]
			}
			if n, err := strconv.Atoi(numStr); err == nil {
				newStart = n
				gotNew = true
			}
		}
	}
	return oldStart, newStart, gotOld || gotNew
}

func trimDiffHeaderPath(raw, prefix string) string {
	p := strings.TrimSpace(raw)
	p = strings.Trim(p, `"`)
	p = strings.TrimPrefix(p, prefix)
	if p == "/dev/null" {
		return ""
	}
	return p
}

func parseInlineDiff(raw string) []parsedDiffFile {
	if raw == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	var files []parsedDiffFile
	var curFile *parsedDiffFile
	var curHunk *parsedDiffHunk
	oldLine, newLine := 1, 1

	flushHunk := func() {
		if curFile != nil && curHunk != nil && len(curHunk.lines) > 0 {
			curFile.hunks = append(curFile.hunks, *curHunk)
		}
		curHunk = nil
	}
	flushFile := func() {
		flushHunk()
		if curFile != nil && len(curFile.hunks) > 0 {
			files = append(files, *curFile)
		}
		curFile = nil
	}
	ensureFile := func() {
		if curFile == nil {
			curFile = &parsedDiffFile{}
		}
	}

	for i := 0; i < len(lines); i++ {
		ln := lines[i]
		if strings.HasPrefix(ln, "diff --git ") {
			flushFile()
			curFile = &parsedDiffFile{}
			fields := strings.Fields(ln)
			if len(fields) >= 4 {
				curFile.path = trimDiffHeaderPath(fields[3], "b/")
			}
			continue
		}
		if strings.HasPrefix(ln, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "+++ ") {
			if curFile != nil && (len(curFile.hunks) > 0 || curHunk != nil) {
				flushFile()
			}
			ensureFile()
			oldP := trimDiffHeaderPath(strings.TrimPrefix(ln, "--- "), "a/")
			newP := trimDiffHeaderPath(strings.TrimPrefix(lines[i+1], "+++ "), "b/")
			if newP != "" {
				curFile.path = newP
			} else if oldP != "" && curFile.path == "" {
				curFile.path = oldP
			}
			i++ // consume +++ line
			continue
		}
		if strings.HasPrefix(ln, "@@ ") {
			if osNum, nsNum, ok := parseInlineHunkHeader(ln); ok {
				ensureFile()
				flushHunk()
				oldLine, newLine = osNum, nsNum
				curHunk = &parsedDiffHunk{oldStart: osNum, newStart: nsNum}
				continue
			}
		}
		if curHunk == nil {
			continue
		}
		switch {
		case strings.HasPrefix(ln, "\\"):
			// "\ No newline at end of file" — skip metadata marker.
		case strings.HasPrefix(ln, "-"):
			curHunk.lines = append(curHunk.lines, parsedDiffLine{
				kind:   '-',
				oldNum: oldLine,
				newNum: newLine,
				text:   ln[1:],
			})
			oldLine++
			curFile.removed++
		case strings.HasPrefix(ln, "+"):
			curHunk.lines = append(curHunk.lines, parsedDiffLine{
				kind:   '+',
				oldNum: oldLine,
				newNum: newLine,
				text:   ln[1:],
			})
			newLine++
			curFile.added++
		case strings.HasPrefix(ln, " "):
			curHunk.lines = append(curHunk.lines, parsedDiffLine{
				kind:   ' ',
				oldNum: oldLine,
				newNum: newLine,
				text:   ln[1:],
			})
			oldLine++
			newLine++
		case ln == "":
			if i+1 < len(lines) && (strings.HasPrefix(lines[i+1], "diff --git ") || strings.HasPrefix(lines[i+1], "--- ")) {
				continue
			}
			curHunk.lines = append(curHunk.lines, parsedDiffLine{
				kind:   ' ',
				oldNum: oldLine,
				newNum: newLine,
				text:   "",
			})
			oldLine++
			newLine++
		default:
			// Non-diff footer (e.g. "[... diff truncated; ...]") ends the hunk.
			flushHunk()
		}
	}
	flushFile()
	return files
}

func expandDiffTabs(s string) string {
	if !strings.ContainsRune(s, '\t') {
		return s
	}
	return strings.ReplaceAll(s, "\t", "    ")
}

// renderFoldedDiff renders a borderless, line-numbered, full-width tinted
// inline diff directly beneath the tool header line.
func renderFoldedDiff(row *ToolRow, t Theme, width int) string {
	return renderFoldedDiffFiles(parseInlineDiff(row.FullResult), t, width)
}

func renderFoldedDiffFiles(files []parsedDiffFile, t Theme, width int) string {
	if len(files) == 0 {
		return ""
	}

	type displayRow struct {
		kind    byte // 'f' file subheader, 's' separator, '-', '+', ' '
		path    string
		added   int
		removed int
		num     int
		text    string
	}

	multiFile := len(files) > 1
	var rows []displayRow
	maxNum := 0
	for _, f := range files {
		if multiFile {
			rows = append(rows, displayRow{
				kind:    'f',
				path:    f.path,
				added:   f.added,
				removed: f.removed,
			})
		}
		for hIdx, h := range f.hunks {
			if hIdx > 0 {
				rows = append(rows, displayRow{kind: 's'})
			}
			i := 0
			for i < len(h.lines) {
				dl := h.lines[i]
				if dl.kind == ' ' {
					j := i
					for j < len(h.lines) && h.lines[j].kind == ' ' {
						j++
					}
					run := j - i
					if run > 4 {
						first := h.lines[i]
						last := h.lines[j-1]
						rows = append(rows,
							displayRow{kind: ' ', num: first.newNum, text: first.text},
							displayRow{kind: 's'},
							displayRow{kind: ' ', num: last.newNum, text: last.text},
						)
						if first.newNum > maxNum {
							maxNum = first.newNum
						}
						if last.newNum > maxNum {
							maxNum = last.newNum
						}
					} else {
						for k := i; k < j; k++ {
							c := h.lines[k]
							rows = append(rows, displayRow{kind: ' ', num: c.newNum, text: c.text})
							if c.newNum > maxNum {
								maxNum = c.newNum
							}
						}
					}
					i = j
					continue
				}
				num := dl.newNum
				if dl.kind == '-' {
					num = dl.oldNum
				}
				if num > maxNum {
					maxNum = num
				}
				rows = append(rows, displayRow{kind: dl.kind, num: num, text: dl.text})
				i++
			}
		}
	}

	const maxLines = 28
	bandW := foldedContentWidth(width, 2)
	numW := max(2, len(strconv.Itoa(maxNum)))

	shown := min(len(rows), maxLines)
	var b strings.Builder
	for i := 0; i < shown; i++ {
		r := rows[i]
		switch r.kind {
		case 'f':
			sub := t.Text.Render(r.path) + formatDiffStats(r.added, r.removed, t)
			b.WriteString("  " + ansi.Truncate(sub, bandW, "…") + "\n")
		case 's':
			b.WriteString("  " + t.Dim.Render("⋯") + "\n")
		case '-':
			raw := fmt.Sprintf(" %*d - %s", numW, r.num, expandDiffTabs(r.text))
			if t.NoColor {
				b.WriteString("  " + ansi.Truncate(raw, bandW, "…") + "\n")
			} else {
				b.WriteString("  " + t.DiffDel.Render(padFoldedLine(raw, bandW)) + "\n")
			}
		case '+':
			raw := fmt.Sprintf(" %*d + %s", numW, r.num, expandDiffTabs(r.text))
			if t.NoColor {
				b.WriteString("  " + ansi.Truncate(raw, bandW, "…") + "\n")
			} else {
				b.WriteString("  " + t.DiffAdd.Render(padFoldedLine(raw, bandW)) + "\n")
			}
		default:
			raw := fmt.Sprintf(" %*d   %s", numW, r.num, expandDiffTabs(r.text))
			b.WriteString("  " + t.Dim.Render(ansi.Truncate(raw, bandW, "…")) + "\n")
		}
	}
	if remaining := len(rows) - shown; remaining > 0 {
		footer := fmt.Sprintf("⋯ %d more lines · ctrl+o to expand", remaining)
		b.WriteString("  " + t.Dim.Render(ansi.Truncate(footer, bandW, "…")) + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func foldedContentWidth(width, prefixCols int) int {
	maxLineW := max(20, width)
	if width <= 0 {
		maxLineW = 80
	}
	return max(8, maxLineW-prefixCols)
}

func padFoldedLine(s string, targetW int) string {
	trunc := ansi.Truncate(s, targetW, "…")
	if pad := targetW - ansi.StringWidth(trunc); pad > 0 {
		return trunc + strings.Repeat(" ", pad)
	}
	return trunc
}

// renderFoldedWrite renders a write tool's new content as a clean line-numbered
// additions preview (without repeating the file path), folded past ~24 lines.
func renderFoldedWrite(row *ToolRow, t Theme, width int) string {
	const maxLines = 24
	var b strings.Builder
	indent := "  " + t.Dim.Render("│ ")
	contentW := foldedContentWidth(width, 8) // "  │ " (4) + "  1 " (4)
	shown := min(len(row.Preview), maxLines)
	for i := 0; i < shown; i++ {
		gutter := t.DiffNum.Render(fmt.Sprintf("%3d ", i+1))
		line := padFoldedLine("+ "+row.Preview[i], contentW)
		b.WriteString(indent + gutter + t.DiffAdd.Render(line) + "\n")
	}
	if len(row.Preview) > shown {
		b.WriteString(indent + t.Dim.Render(ansi.Truncate("⋯ "+strconv.Itoa(len(row.Preview)-shown)+" more lines · ctrl+o for full content", foldedContentWidth(width, 4), "…")) + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// renderExpandedWrite renders all written code lines with line numbers when a
// write tool row is expanded via Ctrl+O, followed by the write summary line.
func renderExpandedWrite(row *ToolRow, t Theme, width int) string {
	var b strings.Builder
	indent := "  " + t.Dim.Render("│ ")
	numW := max(3, len(strconv.Itoa(len(row.Preview))))
	contentW := foldedContentWidth(width, 4+numW+1)
	for i, ln := range row.Preview {
		gutter := t.DiffNum.Render(fmt.Sprintf("%*d ", numW, i+1))
		line := padFoldedLine("+ "+ln, contentW)
		b.WriteString(indent + gutter + t.DiffAdd.Render(line) + "\n")
	}
	summary := strings.TrimSpace(row.FullResult)
	if summary == "" {
		summary = strings.TrimSpace(row.Result)
	}
	if summary != "" {
		b.WriteString(indent + t.Dim.Render(summary) + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// renderPatchSummary renders a patch result's per-file summary lines
// ("updated x", "created y", …) dimmed under the row, capped at 10 lines.
func renderPatchSummary(row *ToolRow, t Theme) string {
	lines := strings.Split(strings.TrimSuffix(row.FullResult, "\n"), "\n")
	const maxLines = 10
	if len(lines) > maxLines {
		lines = append(lines[:maxLines], "⋯ "+strconv.Itoa(len(lines)-maxLines)+" more files")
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
	const maxExpandedLines = 2000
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
		n := strconv.Itoa(lineCount(tb.Text))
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
func joinRenderedMarkdownBlocks(a, b string) string {
	if b == "" {
		return a
	}
	if a == "" {
		return b
	}
	return strings.TrimRight(a, "\n") + "\n\n" + b
}

func renderAssistantTextCached(index int, text string, t Theme, width int, cache *RenderCache) string {
	if width > 100 {
		width = 100
	}
	if cache == nil {
		return renderAssistantText(text, t, width)
	}
	if cache.prefixes == nil {
		cache.prefixes = map[int]renderCacheEntry{}
	}
	entry := cache.prefixes[index]

	// Locate the last fence-safe blank-line boundary. When text extends the
	// previously cached prefix (the 99% streaming case), start scanning at
	// len(entry.fp.text) so we never re-scan prior paragraphs.
	var cut int
	if entry.fp.text != "" && strings.HasPrefix(text, entry.fp.text) {
		if rel := lastSafeMarkdownSplit(text[len(entry.fp.text):]); rel > 0 {
			cut = len(entry.fp.text) + rel
		} else {
			cut = len(entry.fp.text)
		}
	} else {
		cut = lastSafeMarkdownSplit(text)
	}
	if cut <= 0 {
		return renderAssistantText(text, t, width)
	}
	prefix, tail := text[:cut], text[cut:]
	if entry.fp.text != prefix {
		if entry.fp.text != "" && strings.HasPrefix(prefix, entry.fp.text) {
			delta := prefix[len(entry.fp.text):]
			renderedDelta := renderAssistantText(delta, t, width)
			entry = renderCacheEntry{
				fp:   msgFingerprint{text: prefix},
				text: joinRenderedMarkdownBlocks(entry.text, renderedDelta),
			}
		} else {
			entry = renderCacheEntry{
				fp:   msgFingerprint{text: prefix},
				text: renderAssistantText(prefix, t, width),
			}
		}
		cache.prefixes[index] = entry
	}
	renderedTail := renderAssistantText(tail, t, width)
	return joinRenderedMarkdownBlocks(entry.text, renderedTail)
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

// RenderStatus renders the pulsing activity line while a run is in
// flight: `* Thinking… (2s · ↑ 274 tokens · esc / ctrl+c to interrupt)`.
func RenderStatus(vm *ViewModel, t Theme, elapsed time.Duration) string {
	return RenderStatusAnimated(vm, t, elapsed, 0, false)
}

// RenderStatusAnimated is RenderStatus with motion: when animate is true the
// leading "*" becomes Affer's rotating prism spinner and the label carries a
// soft shimmer between the palette's Accent and Strong colors. frame is the UI
// animation frame counter (one step per 100ms spinner tick).
func RenderStatusAnimated(vm *ViewModel, t Theme, elapsed time.Duration, frame int, animate bool) string {
	if vm == nil {
		return ""
	}
	animate = animate && !t.NoColor
	switch vm.Status {
	case schema.PhaseGenerating:
		return statusLine("Generating…", vm, t, elapsed, frame, animate)
	case schema.PhaseThinking:
		return statusLine("Thinking…", vm, t, elapsed, frame, animate)
	case schema.PhaseTool:
		return statusLine("Running tools…", vm, t, elapsed, frame, animate)
	case schema.PhaseWaitingPermission:
		orb := RenderThinkingOrb(OrbStateForViewModel(vm), frame, t, animate)
		if animate {
			st := mixStyle(t.Palette.Error, t.Palette.Warning, breathe(frame, 14))
			return orb + " " + st.Render("Waiting for permission…")
		}
		return orb + " " + t.Error.Render("Waiting for permission…")
	}
	return t.Dim.Render("")
}

// fmtElapsed renders a run duration compactly: 9s, 1m 05s, 1h 02m.
func fmtElapsed(d time.Duration) string {
	secs := int(d.Seconds())
	switch {
	case secs < 60:
		return strconv.Itoa(secs) + "s"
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
	orb := RenderThinkingOrb(OrbStateForViewModel(vm), frame, t, animate)
	if animate {
		return orb + " " + shimmerText(label, t.Palette.Accent, t.Palette.Strong, frame, false) + tail
	}
	return orb + " " + t.Accent.Render(label) + tail
}

func renderComposer(input string, cursor int, t Theme, width int, modelRef, mode string, hasAuth, running, focused bool, vimTag, meter string) string {
	return renderComposerAnimated(input, cursor, t, width, modelRef, mode, hasAuth, running, focused, vimTag, meter, "", -1)
}

// renderComposerAnimated renders the composer; pulse in 0..1 makes the input
// card's border breathe between the palette's Accent and Border colors while
// a response is running (pulse < 0 renders the static border). scroll, when
// non-empty, is a compact "↑ scrolled n/m" indicator appended to the meter.
func renderComposerAnimated(input string, cursor int, t Theme, width int, modelRef, mode string, hasAuth, running, focused bool, vimTag, meter, scroll string, pulse float64) string {
	return renderComposerAnimatedWithHeight(input, cursor, t, width, 0, modelRef, mode, hasAuth, running, focused, vimTag, meter, scroll, pulse)
}

func renderComposerAnimatedWithHeight(input string, cursor int, t Theme, width, height int, modelRef, mode string, hasAuth, running, focused bool, vimTag, meter, scroll string, pulse float64) string {
	if width < 24 {
		width = 24
	}
	var b strings.Builder

	// Top row above composer: strictly for the context meter / scroll indicator when non-empty.
	leftText := meter
	if scroll != "" {
		if leftText != "" {
			leftText += "   "
		}
		leftText += scroll
	}
	if leftText != "" {
		b.WriteString(t.Dim.Render(ansi.Truncate(leftText, width, "…")) + "\n")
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
		lines := visibleComposerLinesCapped(input, cursor, max(4, innerW-2), composerMaxVisibleRows(height))
		for i, l := range lines {
			cardLines = append(cardLines, renderInputLine(l, i == 0))
		}
	}

	cardBody := strings.Join(cardLines, "\n")
	card := sharpBoxStyle(t, borderColor, 0, padX).Render(cardBody)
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
		t.Secondary.Render("shift+tab") + t.Dim.Render(" │ ") +
		t.Secondary.Render("/help") + t.Dim.Render(" │ ") +
		t.Secondary.Render("ctrl+p") + t.Dim.Render(")")

	modePrefix := "▸▸ "
	if modeLabel == "bypass permissions on" {
		modePrefix = "⚠ "
	}
	leftMode := modeStyle.Render(modePrefix+modeLabel) + vimBadge
	leftFull := leftMode + coreHints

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

	const minGap = 2
	leftPart := leftFull
	leftW := ansi.StringWidth(leftPart)
	rightW := ansi.StringWidth(rightStatus)
	if leftW+minGap+rightW > width {
		modeW := ansi.StringWidth(leftMode)
		minRight := min(rightW, max(10, width/3))
		maxLeft := width - minGap - minRight
		if maxLeft < modeW {
			// Prefer keeping the full permission mode label intact by trimming hints first.
			if modeW+minGap+8 <= width {
				leftPart = leftMode
			} else {
				leftPart = ansi.Truncate(leftMode, max(6, maxLeft), "…")
			}
		} else if leftW > maxLeft {
			if maxLeft-modeW >= 6 {
				leftPart = ansi.Truncate(leftFull, maxLeft, "…")
			} else {
				leftPart = leftMode
			}
		}
		leftW = ansi.StringWidth(leftPart)
		maxRight := max(6, width-minGap-leftW)
		if rightW > maxRight {
			if hasAuth {
				clippedModel := ansi.Truncate(modelRef, max(4, maxRight-2), "…")
				rightStatus = t.Accent.Render("● ") + t.Secondary.Render(clippedModel)
			} else {
				clippedPlain := ansi.Truncate(modelPlain, maxRight, "…")
				rightStatus = t.Error.Render(clippedPlain)
			}
			rightW = ansi.StringWidth(rightStatus)
		}
	}
	gap := max(1, width-leftW-rightW)
	b.WriteString(ansi.Truncate(leftPart+strings.Repeat(" ", gap)+rightStatus, width, "…"))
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
