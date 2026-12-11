package tui

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type spanKind uint8

const (
	spanPlain spanKind = iota
	spanBold
	spanItalic
	spanBoldItalic
	spanCode
	spanBoldCode
	spanLink
	spanDim
	spanStrike
)

type inlineSpan struct {
	text string
	kind spanKind
}

// renderMarkdown formats assistant markdown text with cohesive theme colors,
// preserving NO_COLOR (zero ANSI escapes) and line wrapping cleanly.
func renderMarkdown(text string, t Theme, width int) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	if width < 20 {
		width = 20
	}

	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var out []string
	inFence := false
	fenceChar := byte('`')
	fenceLen := 0
	fenceLang := ""
	var fenceLines []string
	needBlankAfterBlock := false

	ensureBlankBefore := func() {
		if len(out) > 0 && out[len(out)-1] != "" {
			out = append(out, "")
		}
		needBlankAfterBlock = false
	}

	flushFence := func() {
		ensureBlankBefore()
		renderCodeFence(&out, fenceLang, fenceLines, t, width)
		inFence = false
		fenceLang = ""
		fenceLen = 0
		fenceLines = nil
		needBlankAfterBlock = true
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		if !inFence {
			if fc, fl, lang, ok := parseFenceOpen(trimmed); ok {
				inFence = true
				fenceChar = fc
				fenceLen = fl
				fenceLang = lang
				fenceLines = nil
				continue
			}
		} else {
			if isFenceClose(trimmed, fenceChar, fenceLen) {
				flushFence()
				continue
			}
			fenceLines = append(fenceLines, line)
			continue
		}

		// Blank line (collapse consecutive blank lines into one)
		if trimmed == "" {
			needBlankAfterBlock = false
			if len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			continue
		}

		if needBlankAfterBlock {
			ensureBlankBefore()
		}

		// Heading (# .. ####)
		if level, body, ok := parseHeading(trimmed); ok {
			ensureBlankBefore()
			st := t.Heading1
			if level == 2 {
				st = t.Heading2
			} else if level >= 3 {
				st = t.Heading3
			}
			// Render inline spans with heading base style when colored.
			spans := parseInlineSpans(body)
			for _, wl := range wrapSpansLines(spans, width, width) {
				out = append(out, renderSpanLineWithBase(wl, st, t))
			}
			continue
		}

		// Horizontal rule (---, ***, ___)
		if isHorizontalRule(trimmed) {
			ensureBlankBefore()
			ruleW := min(48, max(12, width-2))
			rule := strings.Repeat("─", ruleW)
			out = append(out, styleIfColored(t.Border, t.NoColor, rule))
			needBlankAfterBlock = true
			continue
		}

		// Blockquote (> ...)
		if strings.HasPrefix(trimmed, ">") && (len(trimmed) == 1 || trimmed[1] == ' ' || trimmed[1] == '\t') {
			qBody := strings.TrimSpace(trimmed[1:])
			spans := parseInlineSpans(qBody)
			bar := styleIfColored(t.QuoteBar, t.NoColor, "│ ")
			w := max(12, width-2)
			for _, wl := range wrapSpansLines(spans, w, w) {
				out = append(out, bar+renderSpanLineWithBase(wl, t.QuoteText, t))
			}
			continue
		}

		// Markdown table block (header + separator + optional body rows)
		if tbl, endIdx, ok := parseTableBlock(lines, i); ok {
			ensureBlankBefore()
			renderTableBlock(&out, tbl, t, width)
			needBlankAfterBlock = true
			i = endIdx
			continue
		}

		// Single standalone pipe row (e.g. partial table during live streaming)
		if cells, ok := splitTableCells(trimmed); ok && strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|") {
			out = append(out, renderSingleTableLine(cells, t, width))
			continue
		}

		// Unordered list item (-, *, +) with indentation preservation.
		if indentStr, itemBody, ok := parseUnorderedList(line); ok {
			indentCols := ansi.StringWidth(indentStr)
			prefix := indentStr + styleIfColored(t.Bullet, t.NoColor, "• ")
			contPad := indentStr + "  "
			avail := max(12, width-indentCols-2)
			spans := parseInlineSpans(itemBody)
			wrappedLines := wrapSpansLines(spans, avail, avail)
			for li, wl := range wrappedLines {
				if li == 0 {
					out = append(out, prefix+renderSpanLineWithBase(wl, t.Text, t))
				} else {
					out = append(out, contPad+renderSpanLineWithBase(wl, t.Text, t))
				}
			}
			continue
		}

		// Ordered list item (1. item / 1) item)
		if indentStr, numMarker, itemBody, ok := parseOrderedList(line); ok {
			markerW := ansi.StringWidth(indentStr) + ansi.StringWidth(numMarker) + 1
			prefix := indentStr + styleIfColored(t.Bullet, t.NoColor, numMarker+" ")
			contPad := strings.Repeat(" ", markerW)
			avail := max(12, width-markerW)
			spans := parseInlineSpans(itemBody)
			wrappedLines := wrapSpansLines(spans, avail, avail)
			for li, wl := range wrappedLines {
				if li == 0 {
					out = append(out, prefix+renderSpanLineWithBase(wl, t.Text, t))
				} else {
					out = append(out, contPad+renderSpanLineWithBase(wl, t.Text, t))
				}
			}
			continue
		}

		// Regular paragraph line
		spans := parseInlineSpans(line)
		for _, wl := range wrapSpansLines(spans, width, width) {
			out = append(out, renderSpanLineWithBase(wl, t.Text, t))
		}
	}

	if inFence {
		flushFence()
	}

	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

func renderCodeFence(out *[]string, lang string, codeLines []string, t Theme, width int) {
	hdrText := "┌─ code"
	if lang != "" {
		hdrText = "┌─ " + lang
	}
	if t.NoColor {
		*out = append(*out, "  "+hdrText)
	} else {
		if lang != "" {
			*out = append(*out, "  "+t.Dim.Render("┌─ ")+t.Code.UnsetBackground().Bold(true).Render(lang))
		} else {
			*out = append(*out, "  "+t.Dim.Render("┌─ code"))
		}
	}

	isDiffFence := strings.EqualFold(lang, "diff") || strings.EqualFold(lang, "patch")
	bar := styleIfColored(t.Border, t.NoColor, "│ ")
	avail := max(12, width-4)
	for _, cl := range codeLines {
		cl = strings.ReplaceAll(cl, "\t", "  ")
		for _, seg := range wrapPlainText(cl, avail) {
			if t.NoColor {
				*out = append(*out, "  │ "+seg)
				continue
			}
			var styled string
			tr := strings.TrimSpace(seg)
			switch {
			case isDiffFence && strings.HasPrefix(tr, "+") && !strings.HasPrefix(tr, "+++"):
				styled = t.Success.Render(seg)
			case isDiffFence && strings.HasPrefix(tr, "-") && !strings.HasPrefix(tr, "---"):
				styled = t.Error.Render(seg)
			case strings.HasPrefix(tr, "#") || strings.HasPrefix(tr, "//"):
				styled = t.Dim.Render(seg)
			default:
				styled = t.Text.Render(seg)
			}
			*out = append(*out, "  "+bar+styled)
		}
	}
	*out = append(*out, "  "+styleIfColored(t.Dim, t.NoColor, "└─"))
}

func parseFenceOpen(trimmed string) (char byte, count int, lang string, ok bool) {
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	rest := strings.TrimSpace(trimmed[n:])
	if ch == '`' && strings.ContainsRune(rest, '`') {
		return 0, 0, "", false
	}
	return ch, n, rest, true
}

func isFenceClose(trimmed string, ch byte, minCount int) bool {
	if len(trimmed) < minCount {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

// lastSafeMarkdownSplit returns the byte offset immediately after the last
// blank line (LF or CRLF) in text that occurs outside any open fenced code
// block, or -1 if no such boundary exists. Because renderMarkdown resets all
// block state on a blank line outside a fence, splitting text at this offset
// is guaranteed to render identically to rendering text in one pass.
func lastSafeMarkdownSplit(text string) int {
	inFence := false
	var fenceChar byte
	fenceLen := 0
	lastCut := -1

	for pos := 0; pos < len(text); {
		nl := strings.IndexByte(text[pos:], '\n')
		var line string
		var nextPos int
		hasNL := nl >= 0
		if hasNL {
			line = text[pos : pos+nl]
			nextPos = pos + nl + 1
		} else {
			line = text[pos:]
			nextPos = len(text)
		}
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if fc, fl, _, ok := parseFenceOpen(trimmed); ok {
				inFence = true
				fenceChar = fc
				fenceLen = fl
			} else if trimmed == "" && hasNL {
				lastCut = nextPos
			}
		} else if isFenceClose(trimmed, fenceChar, fenceLen) {
			inFence = false
			fenceLen = 0
		}
		pos = nextPos
	}
	return lastCut
}

func parseHeading(trimmed string) (level int, body string, ok bool) {
	n := 0
	for n < len(trimmed) && n < 6 && trimmed[n] == '#' {
		n++
	}
	if n == 0 || n >= len(trimmed) || trimmed[n] != ' ' {
		return 0, "", false
	}
	return n, strings.TrimSpace(trimmed[n+1:]), true
}

func isHorizontalRule(trimmed string) bool {
	if len(trimmed) < 3 {
		return false
	}
	var marker rune
	count := 0
	for _, r := range trimmed {
		if r == ' ' || r == '\t' {
			continue
		}
		if r != '-' && r != '*' && r != '_' {
			return false
		}
		if marker == 0 {
			marker = r
		} else if r != marker {
			return false
		}
		count++
	}
	return count >= 3
}

type tableAlign uint8

const (
	alignLeft tableAlign = iota
	alignCenter
	alignRight
)

type markdownTable struct {
	headers []string
	aligns  []tableAlign
	rows    [][]string
}

func parseTableBlock(lines []string, start int) (markdownTable, int, bool) {
	if start+1 >= len(lines) {
		return markdownTable{}, start, false
	}
	hdrTrim := strings.TrimSpace(lines[start])
	sepTrim := strings.TrimSpace(lines[start+1])
	headers, okHdr := splitTableCells(hdrTrim)
	if !okHdr || len(headers) == 0 {
		return markdownTable{}, start, false
	}
	if !strings.Contains(hdrTrim, "|") || (!strings.HasPrefix(hdrTrim, "|") && len(headers) < 2) {
		return markdownTable{}, start, false
	}
	aligns, okSep := parseTableSeparator(sepTrim, len(headers))
	if !okSep {
		return markdownTable{}, start, false
	}

	tbl := markdownTable{
		headers: headers,
		aligns:  aligns,
	}
	endIdx := start + 1
	for j := start + 2; j < len(lines); j++ {
		tr := strings.TrimSpace(lines[j])
		if tr == "" {
			break
		}
		if _, _, _, isFence := parseFenceOpen(tr); isFence {
			break
		}
		if _, _, isHdr := parseHeading(tr); isHdr {
			break
		}
		if !strings.Contains(tr, "|") {
			break
		}
		cells, ok := splitTableCells(tr)
		if !ok {
			break
		}
		row := make([]string, len(headers))
		for c := 0; c < len(headers) && c < len(cells); c++ {
			row[c] = cells[c]
		}
		tbl.rows = append(tbl.rows, row)
		endIdx = j
	}
	return tbl, endIdx, true
}

// splitTableCells splits a Markdown table row into trimmed cell strings while
// keeping escaped pipes (\|) and pipes inside inline code spans (`a | b`).
func splitTableCells(trimmed string) ([]string, bool) {
	if !strings.Contains(trimmed, "|") {
		return nil, false
	}
	s := trimmed
	s = strings.TrimPrefix(s, "|")
	if hasUnescapedTrailingPipe(s) {
		s = s[:len(s)-1]
	}

	var cells []string
	var cur strings.Builder
	codeTicks := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' && i+1 < len(s) {
			if s[i+1] == '\\' {
				cur.WriteString(`\\`)
				i++
				continue
			}
			if s[i+1] == '|' {
				cur.WriteByte('|')
				i++
				continue
			}
		}
		if ch == '`' {
			k := i
			for k < len(s) && s[k] == '`' {
				k++
			}
			run := k - i
			cur.WriteString(s[i:k])
			if codeTicks == 0 {
				if findClosingBackticks(s, k, run) >= 0 {
					codeTicks = run
				}
			} else if run == codeTicks {
				codeTicks = 0
			}
			i = k - 1
			continue
		}
		if ch == '|' && codeTicks == 0 {
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	cells = append(cells, strings.TrimSpace(cur.String()))
	if len(cells) == 0 {
		return nil, false
	}
	return cells, true
}

func hasUnescapedTrailingPipe(s string) bool {
	if !strings.HasSuffix(s, "|") {
		return false
	}
	bs := 0
	for i := len(s) - 2; i >= 0 && s[i] == '\\'; i-- {
		bs++
	}
	return bs%2 == 0
}

func parseTableSeparator(trimmed string, wantCols int) ([]tableAlign, bool) {
	if !strings.Contains(trimmed, "-") || !strings.Contains(trimmed, "|") {
		return nil, false
	}
	cells, ok := splitTableCells(trimmed)
	if !ok || len(cells) != wantCols {
		return nil, false
	}
	aligns := make([]tableAlign, wantCols)
	for i, c := range cells {
		c = strings.TrimSpace(c)
		if len(c) < 1 {
			return nil, false
		}
		leftColon := strings.HasPrefix(c, ":")
		rightColon := strings.HasSuffix(c, ":")
		body := strings.TrimSuffix(strings.TrimPrefix(c, ":"), ":")
		if len(body) < 1 {
			return nil, false
		}
		for _, r := range body {
			if r != '-' {
				return nil, false
			}
		}
		switch {
		case leftColon && rightColon:
			aligns[i] = alignCenter
		case rightColon:
			aligns[i] = alignRight
		default:
			aligns[i] = alignLeft
		}
	}
	return aligns, true
}

func renderTableBlock(out *[]string, tbl markdownTable, t Theme, width int) {
	cols := len(tbl.headers)
	if cols == 0 {
		return
	}

	// Pre-parse cell spans once so width measurement uses post-marker display widths.
	hdrSpans := make([][]inlineSpan, cols)
	natW := make([]int, cols)
	for c, h := range tbl.headers {
		sp := parseInlineSpans(h)
		hdrSpans[c] = sp
		if w := spanSliceWidth(sp); w > natW[c] {
			natW[c] = w
		}
	}
	rowSpans := make([][][]inlineSpan, len(tbl.rows))
	for r, row := range tbl.rows {
		rowSpans[r] = make([][]inlineSpan, cols)
		for c := 0; c < cols; c++ {
			sp := parseInlineSpans(row[c])
			rowSpans[r][c] = sp
			if w := spanSliceWidth(sp); w > natW[c] {
				natW[c] = w
			}
		}
	}
	for c := range natW {
		if natW[c] < 3 {
			natW[c] = 3
		}
	}

	colW := fitTableColumns(natW, width)

	drawRule := func(left, mid, right string) string {
		var b strings.Builder
		b.WriteString(left)
		for c, w := range colW {
			if c > 0 {
				b.WriteString(mid)
			}
			b.WriteString(strings.Repeat("─", w+2))
		}
		b.WriteString(right)
		return styleIfColored(t.Border, t.NoColor, b.String())
	}

	pipe := styleIfColored(t.Border, t.NoColor, "│")
	emitRow := func(cells [][]inlineSpan, base lipgloss.Style) {
		wrapped := make([][][]inlineSpan, cols)
		maxLines := 1
		for c := 0; c < cols; c++ {
			wl := wrapSpansTableCell(cells[c], colW[c])
			if len(wl) > maxLines {
				maxLines = len(wl)
			}
			wrapped[c] = wl
		}
		for li := 0; li < maxLines; li++ {
			var b strings.Builder
			b.WriteString(pipe)
			for c := 0; c < cols; c++ {
				var lineSpans []inlineSpan
				if li < len(wrapped[c]) {
					lineSpans = wrapped[c][li]
				}
				cw := spanSliceWidth(lineSpans)
				pad := max(0, colW[c]-cw)
				lPad, rPad := alignPadding(pad, tbl.aligns[c])
				b.WriteByte(' ')
				if lPad > 0 {
					b.WriteString(strings.Repeat(" ", lPad))
				}
				b.WriteString(renderSpanLineWithBase(lineSpans, base, t))
				if rPad > 0 {
					b.WriteString(strings.Repeat(" ", rPad))
				}
				b.WriteByte(' ')
				b.WriteString(pipe)
			}
			*out = append(*out, b.String())
		}
	}

	*out = append(*out, drawRule("┌", "┬", "┐"))
	emitRow(hdrSpans, t.Heading2)
	if len(tbl.rows) > 0 {
		*out = append(*out, drawRule("├", "┼", "┤"))
		for _, r := range rowSpans {
			emitRow(r, t.Text)
		}
	}
	*out = append(*out, drawRule("└", "┴", "┘"))
}

func renderSingleTableLine(cells []string, t Theme, width int) string {
	pipe := styleIfColored(t.Border, t.NoColor, "│")
	var b strings.Builder
	b.WriteString(pipe)
	for _, c := range cells {
		b.WriteByte(' ')
		sp := parseInlineSpans(c)
		b.WriteString(renderSpanLineWithBase(sp, t.Text, t))
		b.WriteByte(' ')
		b.WriteString(pipe)
	}
	return ansi.Truncate(b.String(), max(16, width), "…")
}

func fitTableColumns(natW []int, totalWidth int) []int {
	cols := len(natW)
	out := append([]int(nil), natW...)
	// Each column adds "│ " + " " = 3 chars, plus final "│".
	overhead := 3*cols + 1
	avail := totalWidth - overhead
	minCol := 4
	if cols > 0 && avail < cols*minCol {
		minCol = 2
	}
	if cols > 0 && avail < cols*2 {
		minCol = 1
	}
	if avail < cols {
		avail = cols
	}

	sum := 0
	for _, w := range out {
		sum += w
	}
	for sum > avail {
		// Trim 1 char from the widest column above minCol.
		bestIdx := -1
		bestW := minCol
		for i, w := range out {
			if w > bestW {
				bestW = w
				bestIdx = i
			}
		}
		if bestIdx < 0 {
			break
		}
		out[bestIdx]--
		sum--
	}
	return out
}

func wrapSpansTableCell(spans []inlineSpan, colW int) [][]inlineSpan {
	if len(spans) == 0 {
		return [][]inlineSpan{{}}
	}
	// wrapSpansLines enforces a floor of 8; when a narrow table column has colW < 8,
	// manually wrap tokens/runes at exact colW so borders never drift.
	if colW >= 8 {
		return wrapSpansLines(spans, colW, colW)
	}
	var lines [][]inlineSpan
	var cur []inlineSpan
	curW := 0
	for _, sp := range spans {
		for _, r := range sp.text {
			rw := ansi.StringWidth(string(r))
			if curW > 0 && curW+rw > colW {
				lines = append(lines, cur)
				cur = nil
				curW = 0
			}
			s := string(r)
			if n := len(cur); n > 0 && cur[n-1].kind == sp.kind {
				cur[n-1].text += s
			} else {
				cur = append(cur, inlineSpan{text: s, kind: sp.kind})
			}
			curW += rw
		}
	}
	if cur != nil || len(lines) == 0 {
		lines = append(lines, cur)
	}
	return lines
}

func spanSliceWidth(spans []inlineSpan) int {
	w := 0
	for _, sp := range spans {
		w += ansi.StringWidth(sp.text)
	}
	return w
}

func alignPadding(pad int, align tableAlign) (left, right int) {
	if pad <= 0 {
		return 0, 0
	}
	switch align {
	case alignRight:
		return pad, 0
	case alignCenter:
		l := pad / 2
		return l, pad - l
	default:
		return 0, pad
	}
}

func parseUnorderedList(line string) (indentStr, body string, ok bool) {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i+2 > len(line) {
		return "", "", false
	}
	if (line[i] == '-' || line[i] == '*' || line[i] == '+') && line[i+1] == ' ' {
		indent := strings.ReplaceAll(line[:i], "\t", "  ")
		return indent, strings.TrimSpace(line[i+2:]), true
	}
	return "", "", false
}

func parseOrderedList(line string) (indentStr, marker, body string, ok bool) {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	j := i
	for j < len(line) && line[j] >= '0' && line[j] <= '9' {
		j++
	}
	if j == i || j-i > 4 || j+1 >= len(line) {
		return "", "", "", false
	}
	if (line[j] == '.' || line[j] == ')') && line[j+1] == ' ' {
		indent := strings.ReplaceAll(line[:i], "\t", "  ")
		return indent, line[i : j+1], strings.TrimSpace(line[j+2:]), true
	}
	return "", "", "", false
}

// parseInlineSpans parses inline markdown constructs (`code`, ***bi***, **bold**,
// *italic*, ~~strike~~, [label](url)) cleanly without breaking paths or snake_case.
func parseInlineSpans(s string) []inlineSpan {
	return parseInlineWithBold(s, false)
}

func parseInlineWithBold(s string, inBold bool) []inlineSpan {
	var out []inlineSpan
	var plain strings.Builder
	flushPlain := func() {
		if plain.Len() > 0 {
			k := spanPlain
			if inBold {
				k = spanBold
			}
			out = append(out, inlineSpan{text: plain.String(), kind: k})
			plain.Reset()
		}
	}

	i := 0
	for i < len(s) {
		// 1. Escaped punctuation (\*, \`, \_, \[)
		if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("*`_~[]\\", s[i+1]) >= 0 {
			plain.WriteByte(s[i+1])
			i += 2
			continue
		}

		// 2. Inline code (`...`, ``...``, ```...```, ...)
		if s[i] == '`' {
			k := i
			for k < len(s) && s[k] == '`' {
				k++
			}
			ticks := k - i
			if end := findClosingBackticks(s, k, ticks); end >= 0 {
				flushPlain()
				knd := spanCode
				if inBold {
					knd = spanBoldCode
				}
				code := s[k:end]
				if ticks > 1 && len(code) >= 2 && code[0] == ' ' && code[len(code)-1] == ' ' && strings.Trim(code, " ") != "" {
					code = code[1 : len(code)-1]
				}
				out = append(out, inlineSpan{text: code, kind: knd})
				i = end + ticks
				continue
			}
			plain.WriteString(s[i:k])
			i = k
			continue
		}

		// 3. Markdown links [label](url) with balanced brackets and parentheses
		if s[i] == '[' {
			if closeBr := findBalancedDelimiter(s, i, '[', ']'); closeBr > i+1 {
				afterBr := closeBr + 1
				if afterBr < len(s) && s[afterBr] == '(' {
					if closePar := findBalancedDelimiter(s, afterBr, '(', ')'); closePar > afterBr+1 {
						label := s[i+1 : closeBr]
						url := s[afterBr+1 : closePar]
						if !strings.ContainsAny(label, "\n") && !strings.ContainsAny(url, " \t\n") &&
							(strings.Contains(url, "://") || strings.HasPrefix(url, "file:") || strings.HasPrefix(url, "/") || strings.HasPrefix(url, "./") || strings.HasPrefix(url, "#")) {
							flushPlain()
							out = append(out, inlineSpan{text: label, kind: spanLink})
							out = append(out, inlineSpan{text: " (" + url + ")", kind: spanDim})
							i = closePar + 1
							continue
						}
					}
				}
			}
		}

		// 4. Strikethrough ~~text~~
		if strings.HasPrefix(s[i:], "~~") {
			if end := findClosingMarker(s[i+2:], "~~"); end > 0 {
				flushPlain()
				out = append(out, inlineSpan{text: s[i+2 : i+2+end], kind: spanStrike})
				i += 2 + end + 2
				continue
			}
		}

		// 5. Bold+Italic ***text***
		if !inBold && strings.HasPrefix(s[i:], "***") && i+3 < len(s) && s[i+3] != ' ' {
			if end := findClosingMarker(s[i+3:], "***"); end > 0 {
				flushPlain()
				out = append(out, inlineSpan{text: s[i+3 : i+3+end], kind: spanBoldItalic})
				i += 3 + end + 3
				continue
			}
		}

		// 6. Bold **text** or __text__
		if !inBold && (strings.HasPrefix(s[i:], "**") || (strings.HasPrefix(s[i:], "__") && isWordBoundaryBefore(s, i))) {
			marker := s[i : i+2]
			if i+2 < len(s) && s[i+2] != ' ' {
				end := findClosingMarker(s[i+2:], marker)
				if end > 0 && (marker == "**" || isWordBoundaryAfter(s, i+2+end+2)) {
					flushPlain()
					inner := s[i+2 : i+2+end]
					out = append(out, parseInlineWithBold(inner, true)...)
					i += 2 + end + 2
					continue
				}
			}
		}

		// 7. Italic *text* or _text_
		if (s[i] == '*' && !strings.HasPrefix(s[i:], "**")) || (s[i] == '_' && !strings.HasPrefix(s[i:], "__") && isWordBoundaryBefore(s, i)) {
			marker := s[i : i+1]
			if i+1 < len(s) && s[i+1] != ' ' && s[i+1] != '\t' {
				end := findClosingSingleMarker(s[i+1:], marker[0])
				if end > 0 && (marker == "*" || isWordBoundaryAfter(s, i+1+end+1)) {
					flushPlain()
					k := spanItalic
					if inBold {
						k = spanBoldItalic
					}
					out = append(out, inlineSpan{text: s[i+1 : i+1+end], kind: k})
					i += 1 + end + 1
					continue
				}
			}
		}

		plain.WriteByte(s[i])
		i++
	}
	flushPlain()
	return out
}

func findClosingMarker(rest, marker string) int {
	for i := 0; i < len(rest); i++ {
		if rest[i] == '`' {
			// Skip inline code spans while scanning for closing markers.
			k := i
			for k < len(rest) && rest[k] == '`' {
				k++
			}
			ticks := k - i
			if end := findClosingBackticks(rest, k, ticks); end >= 0 {
				i = end + ticks - 1
				continue
			}
			i = k - 1
			continue
		}
		if strings.HasPrefix(rest[i:], marker) {
			if i > 0 && rest[i-1] != ' ' && rest[i-1] != '\t' {
				return i
			}
			i += len(marker) - 1
		}
	}
	return -1
}

// findClosingBackticks finds the index of an exact run of ticks backticks in s
// starting at or after start (not preceded or followed by another backtick).
func findClosingBackticks(s string, start, ticks int) int {
	for j := start; j < len(s); {
		if s[j] != '`' {
			j++
			continue
		}
		k := j
		for k < len(s) && s[k] == '`' {
			k++
		}
		if k-j == ticks {
			return j
		}
		j = k
	}
	return -1
}

// findBalancedDelimiter scans from start (where s[start] == open) for the matching
// close delimiter with balanced nesting, rejecting newlines and unbalanced spans.
func findBalancedDelimiter(s string, start int, open, close byte) int {
	depth := 0
	for j := start; j < len(s); j++ {
		ch := s[j]
		if ch == '\\' && j+1 < len(s) {
			j++
			continue
		}
		if ch == '\n' {
			return -1
		}
		if ch == open {
			depth++
		} else if ch == close {
			depth--
			if depth == 0 {
				return j
			}
		}
	}
	return -1
}

func findClosingSingleMarker(rest string, marker byte) int {
	for i := 0; i < len(rest); i++ {
		if rest[i] == '`' {
			// Skip inline code while scanning for closing * / _
			k := i
			for k < len(rest) && rest[k] == '`' {
				k++
			}
			ticks := k - i
			if end := findClosingBackticks(rest, k, ticks); end >= 0 {
				i = end + ticks - 1
				continue
			}
			i = k - 1
			continue
		}
		if rest[i] == marker {
			if i+1 < len(rest) && rest[i+1] == marker {
				i++
				continue
			}
			if i > 0 && rest[i-1] != ' ' && rest[i-1] != '\t' {
				return i
			}
		}
	}
	return -1
}

func isWordBoundaryBefore(s string, idx int) bool {
	if idx <= 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s[:idx])
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

func isWordBoundaryAfter(s string, idx int) bool {
	if idx >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[idx:])
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

// wrapSpansLines wraps styled inline spans into width-bounded display lines without
// splitting ANSI sequences or dropping styles across wrapped lines.
func wrapSpansLines(spans []inlineSpan, firstW, contW int) [][]inlineSpan {
	if len(spans) == 0 {
		return [][]inlineSpan{{}}
	}
	if firstW < 8 {
		firstW = 8
	}
	if contW < 8 {
		contW = 8
	}

	var lines [][]inlineSpan
	var cur []inlineSpan
	curW := 0
	limit := firstW

	appendChunk := func(text string, kind spanKind) {
		if text == "" {
			return
		}
		if n := len(cur); n > 0 && cur[n-1].kind == kind {
			cur[n-1].text += text
		} else {
			cur = append(cur, inlineSpan{text: text, kind: kind})
		}
		curW += ansi.StringWidth(text)
	}

	newLine := func() {
		lines = append(lines, cur)
		cur = nil
		curW = 0
		limit = contW
	}

	for _, sp := range spans {
		parts := splitSpanWords(sp.text)
		for _, tok := range parts {
			tw := ansi.StringWidth(tok)
			isSpace := strings.TrimSpace(tok) == ""
			if curW > 0 && curW+tw > limit {
				if isSpace {
					newLine()
					continue
				}
				newLine()
			}
			if tw <= limit {
				if curW == 0 && isSpace && len(lines) > 0 {
					continue
				}
				appendChunk(tok, sp.kind)
				continue
			}
			// Token itself exceeds line width: break by rune width cleanly.
			var piece strings.Builder
			pw := 0
			for _, r := range tok {
				rw := ansi.StringWidth(string(r))
				if curW+pw+rw > limit && (curW > 0 || pw > 0) {
					if piece.Len() > 0 {
						appendChunk(piece.String(), sp.kind)
						piece.Reset()
						pw = 0
					}
					newLine()
				}
				piece.WriteRune(r)
				pw += rw
			}
			if piece.Len() > 0 {
				appendChunk(piece.String(), sp.kind)
			}
		}
	}
	if cur != nil || len(lines) == 0 {
		lines = append(lines, cur)
	}
	return lines
}

func splitSpanWords(s string) []string {
	var out []string
	var cur strings.Builder
	curSpace := false
	for i, r := range s {
		sp := unicode.IsSpace(r)
		if i == 0 {
			curSpace = sp
		} else if sp != curSpace {
			out = append(out, cur.String())
			cur.Reset()
			curSpace = sp
		}
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func wrapPlainText(s string, width int) []string {
	if s == "" {
		return []string{""}
	}
	wrapped := ansi.Wrap(s, max(8, width), " \t-")
	return strings.Split(wrapped, "\n")
}

func styleIfColored(st lipgloss.Style, noColor bool, s string) string {
	if noColor {
		return s
	}
	return st.Render(s)
}

func renderSpanLineWithBase(spans []inlineSpan, base lipgloss.Style, t Theme) string {
	if t.NoColor {
		var b strings.Builder
		for _, sp := range spans {
			b.WriteString(sp.text)
		}
		return b.String()
	}
	var b strings.Builder
	for _, sp := range spans {
		switch sp.kind {
		case spanBold:
			b.WriteString(t.Bold.Render(sp.text))
		case spanItalic:
			b.WriteString(t.Italic.Render(sp.text))
		case spanBoldItalic:
			b.WriteString(t.Bold.Italic(true).Render(sp.text))
		case spanCode:
			b.WriteString(t.Code.Render(sp.text))
		case spanBoldCode:
			b.WriteString(t.Code.Bold(true).Render(sp.text))
		case spanLink:
			b.WriteString(t.Link.Render(sp.text))
		case spanDim:
			b.WriteString(t.Dim.Render(sp.text))
		case spanStrike:
			b.WriteString(t.Strike.Render(sp.text))
		default:
			b.WriteString(base.Render(sp.text))
		}
	}
	return b.String()
}
