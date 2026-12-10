package tui

import (
	"github.com/rivo/uniseg"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type inputRow struct{ start, end int }

func inputRows(text string, width int) []inputRow {
	start, cells, i := 0, 0, 0
	var rows []inputRow
	g := uniseg.NewGraphemes(text)
	for g.Next() {
		cluster := g.Str()
		count := utf8.RuneCountInString(cluster)
		if cluster == "\n" || cluster == "\r\n" || cluster == "\r" {
			rows = append(rows, inputRow{start, i})
			i += count
			start, cells = i, 0
			continue
		}
		n := g.Width()
		if cells+n > width && i > start {
			rows = append(rows, inputRow{start, i})
			start, cells = i, 0
		}
		cells += n
		i += count
	}
	return append(rows, inputRow{start, i})
}

func cursorInputRow(rows []inputRow, cursor int) int {
	for i, row := range rows {
		if cursor >= row.start && (cursor < row.end || i == len(rows)-1 || rows[i+1].start > cursor) {
			return i
		}
	}
	return max(0, len(rows)-1)
}

func visibleComposerLines(text string, cursor, width int) []string {
	runes := []rune(text)
	cursor = min(max(0, cursor), len(runes))
	rows := inputRows(text, max(4, width-1))
	selected := cursorInputRow(rows, cursor)
	start := min(max(0, selected-3), max(0, len(rows)-6))
	var out []string
	for i := start; i < min(len(rows), start+6); i++ {
		row := rows[i]
		value := string(runes[row.start:row.end])
		if i == selected {
			value = insertCursorGlyph(value, cursor-row.start)
		}
		out = append(out, value)
	}
	return out
}

func composerPadX(width int) int {
	if width < 40 {
		return 1
	}
	return 2
}

func composerWrapWidth(width int) int {
	w := max(24, width)
	innerW := max(12, w-2-composerPadX(w)*2)
	return max(4, innerW-3) // "> " prompt + cursor cell
}

func (m *model) moveInputVertical(delta int) bool {
	runes := []rune(m.app.Input)
	cursor := min(max(0, m.cursor), len(runes))
	rows := inputRows(m.app.Input, composerWrapWidth(m.width))
	row := cursorInputRow(rows, cursor)
	next := row + delta
	if next < 0 || next >= len(rows) {
		return false
	}
	column := m.inputColumn
	if !m.verticalInput {
		column = 0
		g := uniseg.NewGraphemes(string(runes[rows[row].start:min(cursor, rows[row].end)]))
		for g.Next() {
			column += g.Width()
		}
		m.inputColumn = column
	}
	m.verticalInput = true
	position, prevPos, cells := rows[next].start, rows[next].start, 0
	g := uniseg.NewGraphemes(string(runes[rows[next].start:rows[next].end]))
	for g.Next() {
		n := g.Width()
		if cells+n > column {
			break
		}
		prevPos = position
		cells += n
		position += utf8.RuneCountInString(g.Str())
	}
	if position == rows[next].end && position > rows[next].start && next < len(rows)-1 && rows[next+1].start == position {
		position = prevPos
	}
	m.cursor = position
	return true
}

func stepInputCursor(text string, cursor, direction int) int {
	g := uniseg.NewGraphemes(text)
	position, previous := 0, 0
	for g.Next() {
		next := position + utf8.RuneCountInString(g.Str())
		if direction > 0 && next > cursor {
			return next
		}
		if direction < 0 && next >= cursor {
			return position
		}
		previous, position = position, next
	}
	if direction < 0 {
		return previous
	}
	return position
}

func (m model) completionMatches() []slashMatch {
	if files := m.fileMatches(); len(files) > 0 {
		return files
	}
	return m.slashMatches()
}

// fileMatches completes just the @token at the cursor, keeping the rest of the draft.
func (m model) fileMatches() []slashMatch {
	if m.modal != modalNone || m.req != nil || m.slashDismissed || strings.HasPrefix(strings.TrimSpace(m.app.Input), "!") {
		return nil
	}
	runes := []rune(m.app.Input)
	cursor := min(max(0, m.cursor), len(runes))
	start, end := -1, cursor
	var quote rune
	for i := 0; i < cursor; i++ {
		if runes[i] != '@' || i > 0 && !unicode.IsSpace(runes[i-1]) {
			continue
		}
		j := i + 1
		q := rune(0)
		if j < len(runes) && (runes[j] == '\'' || runes[j] == '"') {
			q = runes[j]
			j++
		}
		for j < len(runes) && (q != 0 && runes[j] != q && runes[j] != '\n' || q == 0 && !unicode.IsSpace(runes[j])) {
			j++
		}
		if cursor <= j {
			start, end, quote = i, j, q
			if q != 0 && end < len(runes) && runes[end] == q {
				end++
			}
			break
		}
		i = j
	}
	if start < 0 {
		return nil
	}
	// Fenced code is prompt text, never a file selection.
	fenced := false
	for _, line := range strings.Split(string(runes[:start]), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fenced = !fenced
		}
	}
	if fenced {
		return nil
	}
	pathStart := start + 1
	if quote != 0 {
		pathStart++
	}
	if cursor < pathStart {
		return nil
	}
	prefix := strings.ReplaceAll(string(runes[pathStart:cursor]), "\\", "/")
	slash := strings.LastIndex(prefix, "/")
	dir, base := "", prefix
	if slash >= 0 {
		dir, base = prefix[:slash+1], prefix[slash+1:]
	}
	lookup := filepath.FromSlash(dir)
	if !filepath.IsAbs(lookup) {
		lookup = filepath.Join(m.app.Root, lookup)
	}
	if m.app.permEngine != nil && !m.app.permEngine.ReadPathAllowed(lookup) {
		return nil
	}
	f, err := os.Open(lookup)
	if err != nil {
		return nil
	}
	defer f.Close()
	entries, _ := f.ReadDir(512)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var out []slashMatch
	for _, entry := range entries {
		name := entry.Name()
		if name == ".git" || !strings.HasPrefix(strings.ToLower(name), strings.ToLower(base)) {
			continue
		}
		path := dir + name
		if m.app.permEngine != nil && !m.app.permEngine.ReadPathAllowed(filepath.Join(lookup, name)) {
			continue
		}
		isDir := entry.IsDir()
		if !isDir && entry.Type()&os.ModeSymlink != 0 {
			if info, err := os.Stat(filepath.Join(lookup, name)); err == nil {
				isDir = info.IsDir()
			}
		}
		if isDir {
			path += "/"
		}
		value := "@" + path
		if quote != 0 || strings.ContainsAny(path, " \t") {
			value = "@\"" + path + "\""
		}
		fill := string(runes[:start]) + value + string(runes[end:])
		pos := start + len([]rune(value))
		if isDir && strings.HasSuffix(value, "\"") {
			pos--
		}
		out = append(out, slashMatch{Name: "@" + path, Desc: "attach file", Fill: fill, IsFile: true, FileDir: isDir, Cursor: pos})
		if len(out) == 100 {
			break
		}
	}
	return out
}

func (m *model) acceptFileMatch(match slashMatch) {
	m.setInput(match.Fill, match.Cursor)
	m.slashDismissed = !match.FileDir
}
