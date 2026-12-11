package tui

import (
	"fmt"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func (m model) diffLayoutDims() (w, h, sidebarW, mainW, cardW, viewH int) {
	w = m.width
	if w <= 0 {
		w = 80
	}
	h = m.height
	if h <= 0 {
		h = 24
	}
	helpRows := 0
	if m.diffShowHelp && h > 1 {
		helpRows = 1
	}
	if w >= 72 {
		sidebarW = min(34, max(24, w/4))
		mainW = max(1, w-sidebarW-1) // 1 col divider
		viewH = max(1, h-helpRows)
	} else {
		sidebarW = 0
		mainW = w
		topRows := 2
		if h-helpRows <= 2 {
			topRows = 0
		}
		viewH = max(1, h-topRows-helpRows)
	}
	cardW = max(1, mainW-2) // 1 space horizontal margin on each side
	return
}

func (m model) handleDiffKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	n := len(m.diffReport.Files)
	if n == 0 {
		m.modal = modalNone
		return m, nil
	}
	_, _, sidebarW, _, cardW, viewH := m.diffLayoutDims()
	bodyH := max(3, viewH-2) // top + bottom padding rows in main pane

	clampSelection := func() {
		if m.diffFileIdx < 0 {
			m.diffFileIdx = 0
		}
		if m.diffFileIdx >= n {
			m.diffFileIdx = n - 1
		}
		sideListH := max(1, viewH-4)
		if sidebarW > 0 {
			if m.diffFileIdx < m.diffSideTop {
				m.diffSideTop = m.diffFileIdx
			} else if m.diffFileIdx >= m.diffSideTop+sideListH {
				m.diffSideTop = m.diffFileIdx - sideListH + 1
			}
			if m.diffSideTop < 0 {
				m.diffSideTop = 0
			}
		}
	}

	clampScroll := func() {
		docLines, _ := m.buildDiffDoc(cardW)
		maxOff := max(0, len(docLines)-bodyH)
		if m.diffScroll < 0 {
			m.diffScroll = 0
		}
		if m.diffScroll > maxOff {
			m.diffScroll = maxOff
		}
	}

	jumpToSelected := func() {
		m.diffHoriz = 0
		if m.diffSingle {
			m.diffScroll = 0
			return
		}
		docLines, offsets := m.buildDiffDoc(cardW)
		if m.diffFileIdx >= 0 && m.diffFileIdx < len(offsets) {
			m.diffScroll = offsets[m.diffFileIdx]
		}
		maxOff := max(0, len(docLines)-bodyH)
		if m.diffScroll < 0 {
			m.diffScroll = 0
		}
		if m.diffScroll > maxOff {
			m.diffScroll = maxOff
		}
	}

	clampSelection()

	switch msg.String() {
	case "esc", "q", "ctrl+c":
		m.modal = modalNone
		return m, nil
	case "?":
		m.diffShowHelp = !m.diffShowHelp
		return m, nil
	case "r":
		return m, diffCmd(m.app)
	case "tab", "f", "enter":
		m.diffSingle = !m.diffSingle
		m.diffScroll = 0
		m.diffHoriz = 0
		if !m.diffSingle {
			jumpToSelected()
		}
		return m, nil
	case " ":
		m.diffReport.Files[m.diffFileIdx].Reviewed = !m.diffReport.Files[m.diffFileIdx].Reviewed
		m.diffRev++
		if m.diffReport.Files[m.diffFileIdx].Reviewed && n > 1 {
			for step := 1; step < n; step++ {
				cand := (m.diffFileIdx + step) % n
				if !m.diffReport.Files[cand].Reviewed {
					m.diffFileIdx = cand
					clampSelection()
					jumpToSelected()
					break
				}
			}
		}
		return m, nil
	case "up", "p":
		if m.diffFileIdx > 0 {
			m.diffFileIdx--
		} else {
			m.diffFileIdx = n - 1
		}
		clampSelection()
		jumpToSelected()
		return m, nil
	case "down", "n":
		if m.diffFileIdx < n-1 {
			m.diffFileIdx++
		} else {
			m.diffFileIdx = 0
		}
		clampSelection()
		jumpToSelected()
		return m, nil
	case "k":
		m.diffScroll--
		clampScroll()
		return m, nil
	case "j":
		m.diffScroll++
		clampScroll()
		return m, nil
	case "pgup", "ctrl+u":
		m.diffScroll -= max(3, bodyH/2)
		clampScroll()
		return m, nil
	case "pgdown", "ctrl+d":
		m.diffScroll += max(3, bodyH/2)
		clampScroll()
		return m, nil
	case "g", "home":
		m.diffScroll = 0
		m.diffHoriz = 0
		return m, nil
	case "G", "end":
		docLines, _ := m.buildDiffDoc(cardW)
		m.diffScroll = max(0, len(docLines)-bodyH)
		return m, nil
	case "left", "h":
		m.diffHoriz = max(0, m.diffHoriz-8)
		return m, nil
	case "right", "l":
		maxHoriz := m.maxDiffHoriz(cardW)
		m.diffHoriz = min(maxHoriz, m.diffHoriz+8)
		return m, nil
	}
	return m, nil
}

func (m *model) scrollDiffBy(deltaLines int) {
	_, _, _, _, cardW, viewH := m.diffLayoutDims()
	bodyH := max(3, viewH-2)
	m.diffScroll += deltaLines
	docLines, _ := m.buildDiffDoc(cardW)
	maxOff := max(0, len(docLines)-bodyH)
	if m.diffScroll < 0 {
		m.diffScroll = 0
	}
	if m.diffScroll > maxOff {
		m.diffScroll = maxOff
	}
}

func (m model) renderDiffViewer() string {
	t := m.app.Theme
	w, h, sidebarW, mainW, cardW, viewH := m.diffLayoutDims()

	docLines, _ := m.buildDiffDoc(cardW)
	bodyH := max(3, viewH-2)
	maxOff := max(0, len(docLines)-bodyH)
	scroll := m.diffScroll
	if scroll > maxOff {
		scroll = maxOff
	}
	if scroll < 0 {
		scroll = 0
	}

	bg := lipgloss.Color(t.Palette.Bg)
	if t.NoColor {
		bg = ""
	}
	padMain := func(s string) string {
		curW := ansi.StringWidth(s)
		if curW < mainW {
			s += lipgloss.NewStyle().Background(bg).Render(strings.Repeat(" ", mainW-curW))
		} else if curW > mainW {
			s = ansi.Truncate(s, mainW, "")
		}
		return s
	}

	var rightRows []string
	rightRows = append(rightRows, padMain("")) // clean top breathing row
	end := min(len(docLines), scroll+bodyH)
	leftMargin := lipgloss.NewStyle().Background(bg).Render(" ")
	if t.NoColor {
		leftMargin = " "
	}
	for idx := scroll; idx < end; idx++ {
		rightRows = append(rightRows, padMain(leftMargin+docLines[idx]))
	}
	for len(rightRows) < viewH-1 {
		rightRows = append(rightRows, padMain(""))
	}
	// Right-pane subtle status/scroll footer row.
	scrollInfo := ""
	if maxOff > 0 {
		pct := (scroll * 100) / maxOff
		scrollInfo = fmt.Sprintf("↑/↓ file  j/k scroll (%d%%)  space review  tab/f all|one  esc close", pct)
	} else {
		scrollInfo = "↑/↓ file  ←/→ pan  space review  tab/f all|one  r refresh  esc close"
	}
	if m.diffHoriz > 0 {
		scrollInfo = fmt.Sprintf("pan +%d · %s", m.diffHoriz, scrollInfo)
	}
	footerLine := leftMargin + ansi.Truncate(scrollInfo, cardW, "…")
	if !t.NoColor {
		footerLine = leftMargin + lipgloss.NewStyle().Background(bg).Foreground(lipgloss.Color(t.Palette.Dim)).Render(ansi.Truncate(scrollInfo, cardW, "…"))
	}
	rightRows = append(rightRows, padMain(footerLine))

	var body string
	if sidebarW > 0 {
		leftRows := m.renderDiffSidebar(sidebarW, viewH)
		sep := "│"
		if !t.NoColor {
			sep = lipgloss.NewStyle().Background(t.surfaceBg()).Foreground(lipgloss.Color(t.Palette.Border)).Render("│")
		}
		out := make([]string, viewH)
		for y := 0; y < viewH; y++ {
			l := ""
			if y < len(leftRows) {
				l = leftRows[y]
			}
			r := ""
			if y < len(rightRows) {
				r = rightRows[y]
			}
			out[y] = l + sep + r
		}
		body = strings.Join(out, "\n")
	} else {
		topBar := m.renderCompactDiffTopBar(w)
		body = strings.Join(append(topBar, rightRows...), "\n")
	}

	rendered := body
	if m.diffShowHelp && h > 1 {
		rendered = body + "\n" + m.renderDiffHelpBar(w)
	}
	return clampExactFrame(rendered, w, h)
}

func (m model) renderCompactDiffTopBar(w int) []string {
	t := m.app.Theme
	files := m.diffReport.Files
	cur := DiffFile{}
	if m.diffFileIdx >= 0 && m.diffFileIdx < len(files) {
		cur = files[m.diffFileIdx]
	}
	rev := 0
	for _, f := range files {
		if f.Reviewed {
			rev++
		}
	}
	modeTag := "All"
	if m.diffSingle {
		modeTag = "File"
	}
	left := fmt.Sprintf(" affer diff · %s [%d/%d] %s %s (+%d -%d)",
		modeTag, m.diffFileIdx+1, len(files), cur.Status, truncatePathLeft(cur.Path, max(10, w-42)), cur.Added, cur.Removed)
	right := fmt.Sprintf("%d/%d ✓  ? help ", rev, len(files))
	gap := max(1, w-ansi.StringWidth(left)-ansi.StringWidth(right))
	row := ansi.Truncate(left+strings.Repeat(" ", gap)+right, w, "")
	if !t.NoColor {
		row = lipgloss.NewStyle().Background(t.surfaceBg()).Foreground(lipgloss.Color(t.Palette.Text)).Bold(true).Width(w).Render(row)
	}
	div := strings.Repeat("─", w)
	if !t.NoColor {
		div = lipgloss.NewStyle().Background(t.surfaceBg()).Foreground(lipgloss.Color(t.Palette.Border)).Render(div)
	}
	return []string{row, div}
}

func (m model) renderDiffSidebar(sidebarW, viewH int) []string {
	t := m.app.Theme
	surf := t.surfaceBg()
	innerW := max(10, sidebarW-2)

	padRow := func(s string, bg lipgloss.Color) string {
		cur := ansi.StringWidth(s)
		if t.NoColor {
			if cur < sidebarW {
				return s + strings.Repeat(" ", sidebarW-cur)
			}
			return ansi.Truncate(s, sidebarW, "")
		}
		if cur < sidebarW {
			s += lipgloss.NewStyle().Background(bg).Render(strings.Repeat(" ", sidebarW-cur))
		} else if cur > sidebarW {
			s = ansi.Truncate(s, sidebarW, "")
		}
		return s
	}

	reviewed := 0
	for _, f := range m.diffReport.Files {
		if f.Reviewed {
			reviewed++
		}
	}
	modeTag := "All"
	if m.diffSingle {
		modeTag = "File"
	}
	baseTag := m.diffReport.Branch
	if baseTag == "" {
		baseTag = m.diffReport.BaseLabel
	}
	if baseTag == "" {
		baseTag = "HEAD"
	}
	countStr := fmt.Sprintf("%d/%d", reviewed, len(m.diffReport.Files))
	headLeft := modeTag + " · " + baseTag
	headLeftMax := max(6, innerW-ansi.StringWidth(countStr)-1)
	headLeft = ansi.Truncate(headLeft, headLeftMax, "…")
	headGap := max(1, innerW-ansi.StringWidth(headLeft)-ansi.StringWidth(countStr))

	var rows []string
	if t.NoColor {
		rows = append(rows, padRow(" "+headLeft+strings.Repeat(" ", headGap)+countStr+" ", ""))
		rows = append(rows, padRow(" "+strings.Repeat("─", innerW)+" ", ""))
	} else {
		hLine := lipgloss.NewStyle().Background(surf).Render(" ") +
			lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Accent)).Bold(true).Render(modeTag) +
			lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Dim)).Render(strings.TrimPrefix(headLeft, modeTag)) +
			lipgloss.NewStyle().Background(surf).Render(strings.Repeat(" ", headGap)) +
			lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Dim)).Render(countStr+" ")
		rows = append(rows, padRow(hLine, surf))
		rows = append(rows, padRow(
			lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Border)).Render(" "+strings.Repeat("─", innerW)+" "),
			surf,
		))
	}

	// Reserve 2 rows at bottom (divider/blank + footer).
	listH := max(1, viewH-4)
	top := m.diffSideTop
	if top > max(0, len(m.diffReport.Files)-listH) {
		top = max(0, len(m.diffReport.Files)-listH)
	}
	if top < 0 {
		top = 0
	}

	for row := 0; row < listH; row++ {
		idx := top + row
		if idx >= len(m.diffReport.Files) {
			if row == 0 && len(m.diffReport.Files) == 0 {
				rows = append(rows, padRow(" (no changes)", surf))
				continue
			}
			if idx == len(m.diffReport.Files) && m.diffReport.MoreUntracked > 0 {
				more := fmt.Sprintf(" +%d more untracked", m.diffReport.MoreUntracked)
				more = ansi.Truncate(more, sidebarW-1, "…")
				if t.NoColor {
					rows = append(rows, padRow(more, ""))
				} else {
					rows = append(rows, padRow(lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Dim)).Render(more), surf))
				}
				continue
			}
			rows = append(rows, padRow("", surf))
			continue
		}

		f := m.diffReport.Files[idx]
		selected := idx == m.diffFileIdx
		badge := f.Status
		if badge == "" {
			badge = "M"
		}
		mark := "· "
		if f.Reviewed {
			mark = "✓ "
		} else if selected {
			mark = "› "
		}
		nameW := max(6, innerW-ansi.StringWidth(mark)-ansi.StringWidth(badge)-1)
		displayName := truncatePathLeft(f.Path, nameW)
		gap := max(1, innerW-ansi.StringWidth(mark)-ansi.StringWidth(displayName)-ansi.StringWidth(badge))

		if t.NoColor {
			prefix := " "
			if selected {
				prefix = ">"
			}
			rows = append(rows, padRow(prefix+mark+displayName+strings.Repeat(" ", gap)+badge+" ", ""))
			continue
		}

		if selected {
			selBg := lipgloss.Color(t.Palette.Accent)
			selFg := t.selectFg()
			line := lipgloss.NewStyle().Background(selBg).Foreground(selFg).Bold(true).Render(
				" " + mark + displayName + strings.Repeat(" ", gap) + badge + " ",
			)
			rows = append(rows, padRow(line, selBg))
		} else {
			markFg := lipgloss.Color(t.Palette.Dim)
			if f.Reviewed {
				markFg = lipgloss.Color(t.Palette.Success)
			}
			badgeFg := diffStatusColor(t.Palette, badge)
			line := lipgloss.NewStyle().Background(surf).Render(" ") +
				lipgloss.NewStyle().Background(surf).Foreground(markFg).Render(mark) +
				lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Text)).Render(displayName) +
				lipgloss.NewStyle().Background(surf).Render(strings.Repeat(" ", gap)) +
				lipgloss.NewStyle().Background(surf).Foreground(badgeFg).Bold(true).Render(badge) +
				lipgloss.NewStyle().Background(surf).Render(" ")
			rows = append(rows, padRow(line, surf))
		}
	}

	rows = append(rows, padRow("", surf))

	addTxt := fmt.Sprintf("+%d", m.diffReport.TotalAdd)
	delTxt := fmt.Sprintf("-%d", m.diffReport.TotalDel)
	helpTxt := "? help"
	statLen := ansi.StringWidth(addTxt) + 1 + ansi.StringWidth(delTxt)
	footGap := max(1, innerW-ansi.StringWidth(helpTxt)-statLen)
	if t.NoColor {
		rows = append(rows, padRow(" "+helpTxt+strings.Repeat(" ", footGap)+addTxt+" "+delTxt+" ", ""))
	} else {
		fLine := lipgloss.NewStyle().Background(surf).Render(" ") +
			lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Dim)).Render(helpTxt) +
			lipgloss.NewStyle().Background(surf).Render(strings.Repeat(" ", footGap)) +
			lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Success)).Render(addTxt) +
			lipgloss.NewStyle().Background(surf).Render(" ") +
			lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Error)).Render(delTxt) +
			lipgloss.NewStyle().Background(surf).Render(" ")
		rows = append(rows, padRow(fLine, surf))
	}

	return rows
}

func (m model) renderDiffHelpBar(w int) string {
	t := m.app.Theme
	help := " ↑/↓ file  j/k scroll  ←/→ pan  pgup/pgdn page  space mark reviewed  tab/f focus one|all  r refresh  esc/q close"
	help = ansi.Truncate(help, w, "…")
	if t.NoColor {
		if cur := ansi.StringWidth(help); cur < w {
			help += strings.Repeat(" ", w-cur)
		}
		return help
	}
	return lipgloss.NewStyle().
		Background(lipgloss.Color(t.Palette.UserBar)).
		Foreground(lipgloss.Color(t.Palette.Text)).
		Width(w).
		Render(help)
}

type diffDocCacheKey struct {
	diffRev     uint64
	cardW       int
	diffSingle  bool
	diffFileIdx int
	diffHoriz   int
	themeName   string
	noColor     bool
}

type diffDocCache struct {
	valid       bool
	key         diffDocCacheKey
	lines       []string
	fileOffsets []int
}

func (m model) buildDiffDoc(cardW int) (lines []string, fileOffsets []int) {
	t := m.app.Theme
	key := diffDocCacheKey{
		diffRev:     m.diffRev,
		cardW:       cardW,
		diffSingle:  m.diffSingle,
		diffFileIdx: m.diffFileIdx,
		diffHoriz:   m.diffHoriz,
		themeName:   t.Palette.Name,
		noColor:     t.NoColor,
	}
	if m.diffDocCache != nil && m.diffDocCache.valid && m.diffDocCache.key == key {
		return m.diffDocCache.lines, m.diffDocCache.fileOffsets
	}

	files := m.diffReport.Files
	fileOffsets = make([]int, len(files))

	surf := t.surfaceBg()
	hdrBg := lipgloss.Color(t.Palette.UserBar)
	addBg := lipgloss.Color(t.Palette.DiffAdd)
	delBg := lipgloss.Color(t.Palette.DiffDel)

	// Hoist invariant styles outside the file and line loops.
	var (
		surfPadSt  = lipgloss.NewStyle().Background(surf)
		hdrPadSt   = lipgloss.NewStyle().Background(hdrBg)
		addPadSt   = lipgloss.NewStyle().Background(addBg)
		delPadSt   = lipgloss.NewStyle().Background(delBg)
		barDimSt   = lipgloss.NewStyle().Background(hdrBg).Foreground(lipgloss.Color(t.Palette.Dim))
		barSelSt   = lipgloss.NewStyle().Background(hdrBg).Foreground(lipgloss.Color(t.Palette.Accent)).Bold(true)
		hdrTitleSt = lipgloss.NewStyle().Background(hdrBg).Foreground(lipgloss.Color(t.Palette.Text)).Bold(true)
		hdrAddSt   = lipgloss.NewStyle().Background(hdrBg).Foreground(lipgloss.Color(t.Palette.Success)).Bold(true)
		hdrDelSt   = lipgloss.NewStyle().Background(hdrBg).Foreground(lipgloss.Color(t.Palette.Error)).Bold(true)
		badgeAddSt = lipgloss.NewStyle().Background(hdrBg).Foreground(lipgloss.Color(t.Palette.Success)).Bold(true)
		badgeDelSt = lipgloss.NewStyle().Background(hdrBg).Foreground(lipgloss.Color(t.Palette.Error)).Bold(true)
		badgeRenSt = lipgloss.NewStyle().Background(hdrBg).Foreground(lipgloss.Color(t.Palette.Tool)).Bold(true)
		badgeModSt = lipgloss.NewStyle().Background(hdrBg).Foreground(lipgloss.Color(t.Palette.Accent)).Bold(true)
		emptyDimSt = lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Dim))
		hunkSt     = lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Tool))
		addNumSt   = lipgloss.NewStyle().Background(addBg).Foreground(lipgloss.Color(t.Palette.Dim))
		addTextSt  = lipgloss.NewStyle().Background(addBg).Foreground(lipgloss.Color(t.Palette.Success))
		delNumSt   = lipgloss.NewStyle().Background(delBg).Foreground(lipgloss.Color(t.Palette.Dim))
		delTextSt  = lipgloss.NewStyle().Background(delBg).Foreground(lipgloss.Color(t.Palette.Error))
		ctxNumSt   = lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Dim))
		ctxTextSt  = lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Text))
	)
	ruleLine := strings.Repeat("─", cardW)
	var ruleStyled, hdrSpace string
	if !t.NoColor {
		ruleStyled = lipgloss.NewStyle().Background(surf).Foreground(lipgloss.Color(t.Palette.Border)).Render(ruleLine)
		hdrSpace = hdrPadSt.Render(" ")
	}

	padCard := func(s string, padSt lipgloss.Style) string {
		cur := ansi.StringWidth(s)
		if t.NoColor {
			if cur < cardW {
				return s + strings.Repeat(" ", cardW-cur)
			}
			return ansi.Truncate(s, cardW, "")
		}
		if cur < cardW {
			s += padSt.Render(strings.Repeat(" ", cardW-cur))
		} else if cur > cardW {
			s = ansi.Truncate(s, cardW, "")
		}
		return s
	}

	for i, f := range files {
		if m.diffSingle && i != m.diffFileIdx {
			fileOffsets[i] = 0
			continue
		}
		fileOffsets[i] = len(lines)
		selected := i == m.diffFileIdx

		// Card header: active Accent strip + path + stats (+A -D).
		badge := f.Status
		if badge == "" {
			badge = "M"
		}
		titlePath := f.Path
		if f.OldPath != "" && f.OldPath != f.Path {
			titlePath = f.OldPath + " -> " + f.Path
		}
		if f.Reviewed {
			titlePath += "  ✓"
		}
		addStat := fmt.Sprintf("+%d", f.Added)
		delStat := fmt.Sprintf("-%d", f.Removed)
		statW := len(addStat) + 1 + len(delStat) + 1
		nameMax := max(8, cardW-statW-6)
		titlePath = truncatePathLeft(titlePath, nameMax)
		gap := max(1, cardW-4-ansi.StringWidth(titlePath)-statW)

		if t.NoColor {
			marker := "  "
			if selected {
				marker = "> "
			}
			lines = append(lines, padCard(marker+badge+" "+titlePath+strings.Repeat(" ", gap)+addStat+" "+delStat+" ", hdrPadSt))
			lines = append(lines, ruleLine)
		} else {
			barSt := barDimSt
			barCh := " "
			if selected {
				barSt = barSelSt
				barCh = "▌"
			}
			badgeSt := badgeModSt
			switch badge {
			case "A":
				badgeSt = badgeAddSt
			case "D":
				badgeSt = badgeDelSt
			case "R":
				badgeSt = badgeRenSt
			}
			hdr := barSt.Render(barCh) +
				hdrSpace +
				badgeSt.Render(badge) +
				hdrSpace +
				hdrTitleSt.Render(titlePath) +
				hdrPadSt.Render(strings.Repeat(" ", gap)) +
				hdrAddSt.Render(addStat) +
				hdrSpace +
				hdrDelSt.Render(delStat) +
				hdrSpace
			lines = append(lines, padCard(hdr, hdrPadSt))
			lines = append(lines, ruleStyled)
		}

		if len(f.Lines) == 0 {
			msg := "  (no text changes)"
			if f.Untracked {
				msg = "  (new untracked file)"
			}
			if t.NoColor {
				lines = append(lines, padCard(msg, surfPadSt))
			} else {
				lines = append(lines, padCard(emptyDimSt.Render(msg), surfPadSt))
			}
			lines = append(lines, "")
			continue
		}

		const gutterW = 4
		codeW := max(8, cardW-gutterW-4) // 4 num + " + " (3) + 1 right pad
		for _, dl := range f.Lines {
			text := sliceHorizontal(strings.ReplaceAll(dl.Text, "\t", "  "), m.diffHoriz, codeW)
			switch dl.Kind {
			case DiffLineHunk:
				hunkTxt := "  " + ansi.Truncate(dl.Text, max(8, cardW-3), "…")
				if t.NoColor {
					lines = append(lines, padCard(hunkTxt, surfPadSt))
				} else {
					lines = append(lines, padCard(hunkSt.Render(hunkTxt), surfPadSt))
				}
			case DiffLineAdd:
				numStr := fmt.Sprintf("%*d", gutterW, dl.NewNum)
				if t.NoColor {
					lines = append(lines, padCard(numStr+" + "+text, addPadSt))
				} else {
					row := addNumSt.Render(numStr) + addTextSt.Render(" + "+text)
					lines = append(lines, padCard(row, addPadSt))
				}
			case DiffLineDel:
				numStr := fmt.Sprintf("%*d", gutterW, dl.OldNum)
				if t.NoColor {
					lines = append(lines, padCard(numStr+" - "+text, delPadSt))
				} else {
					row := delNumSt.Render(numStr) + delTextSt.Render(" - "+text)
					lines = append(lines, padCard(row, delPadSt))
				}
			default:
				numStr := fmt.Sprintf("%*d", gutterW, dl.NewNum)
				if t.NoColor {
					lines = append(lines, padCard(numStr+"   "+text, surfPadSt))
				} else {
					row := ctxNumSt.Render(numStr+"   ") + ctxTextSt.Render(text)
					lines = append(lines, padCard(row, surfPadSt))
				}
			}
		}

		// Trailing card spacer row.
		lines = append(lines, "")
	}
	if m.diffDocCache != nil {
		m.diffDocCache.valid = true
		m.diffDocCache.key = key
		m.diffDocCache.lines = lines
		m.diffDocCache.fileOffsets = fileOffsets
	}
	return lines, fileOffsets
}

func diffStatusColor(p Palette, status string) lipgloss.Color {
	switch status {
	case "A":
		return lipgloss.Color(p.Success)
	case "D":
		return lipgloss.Color(p.Error)
	case "R":
		return lipgloss.Color(p.Tool)
	default:
		return lipgloss.Color(p.Accent)
	}
}

func (m model) maxDiffHoriz(cardW int) int {
	const gutterW = 4
	codeW := max(8, cardW-gutterW-4)
	maxW := 0
	for i, f := range m.diffReport.Files {
		if m.diffSingle && i != m.diffFileIdx {
			continue
		}
		for _, dl := range f.Lines {
			if dl.Kind == DiffLineHunk {
				continue
			}
			if lw := ansi.StringWidth(strings.ReplaceAll(dl.Text, "\t", "  ")); lw > maxW {
				maxW = lw
			}
		}
	}
	return max(0, maxW-codeW)
}

func truncatePathLeft(p string, maxW int) string {
	p = filepath.ToSlash(p)
	if maxW <= 0 {
		return ""
	}
	if ansi.StringWidth(p) <= maxW {
		return p
	}
	if maxW <= 2 {
		return ansi.Truncate(p, maxW, "")
	}
	r := []rune(p)
	budget := maxW - 1
	width := 0
	start := len(r)
	for start > 0 {
		rw := ansi.StringWidth(string(r[start-1]))
		if width+rw > budget {
			break
		}
		width += rw
		start--
	}
	return "…" + string(r[start:])
}

func sliceHorizontal(s string, offset, maxW int) string {
	if offset > 0 {
		skipped := 0
		start := len(s)
		for i, r := range s {
			if skipped >= offset {
				start = i
				break
			}
			skipped += ansi.StringWidth(string(r))
		}
		if start >= len(s) {
			return ""
		}
		s = s[start:]
	}
	return ansi.Truncate(s, maxW, "…")
}
