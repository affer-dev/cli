package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/checkpoint"
	"github.com/affer-dev/affer/internal/local"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type modalKind int

const (
	modalNone modalKind = iota
	modalModel
	modalConnect
	modalConnectKey
	modalTheme
	modalSession
	modalSessionRename
	modalCommands
	modalHelp
	modalDoctor
	modalPermissions
	modalRewind
	modalInfo
	modalDiff
	modalSubagents
)

type pickerItem struct {
	IsHeader  bool
	Header    string
	ID        string // ref, provider name, theme name, session ID, or command name
	Label     string
	Sublabel  string // dim inline tag (e.g. provider name in Recent)
	Badge     string // right-aligned badge (e.g. Free, $1.25/$10, connected)
	Prefix    string // e.g. "● ", "✓ ", "★ ", "  "
	PrefixOK  bool   // green prefix when true
	Active    bool
	Connected bool
}

type slashMatch struct {
	Name    string
	Desc    string
	ArgHint string
	Source  SourceKind
	Fill    string // full replacement text when IsArg is true
	IsArg   bool
	IsFile  bool
	FileDir bool
	Cursor  int
}

type catalogRefreshedMsg struct {
	added int
}

// refreshCatalogCmd fetches live /models from connected providers in background.
func refreshCatalogCmd(app *App) tea.Cmd {
	if app == nil {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		n := app.RefreshConnectedCatalogs(ctx)
		return catalogRefreshedMsg{added: n}
	}
}

// commandNeedsArg reports whether executing cmd via slash autocomplete
// should insert "/cmd " for argument input instead of running immediately.
func commandNeedsArg(name string) bool {
	if sp, ok := FindCommandSpec(nil, name); ok {
		return sp.NeedsArg
	}
	return false
}

func (m model) slashMatches() []slashMatch {
	if m.modal != modalNone || m.req != nil || m.slashDismissed {
		return nil
	}
	if !strings.HasPrefix(m.app.Input, "/") || strings.Contains(m.app.Input, "\n") {
		return nil
	}
	// Argument-value autocomplete when user typed "/command <prefix...>"
	if spaceIdx := strings.IndexAny(m.app.Input, " \t"); spaceIdx > 1 {
		cmdName := strings.ToLower(strings.TrimPrefix(m.app.Input[:spaceIdx], "/"))
		argPrefix := strings.TrimLeft(m.app.Input[spaceIdx+1:], " \t")
		spec, ok := FindCommandSpec(m.app, cmdName)
		if !ok || spec.CompleteArg == nil {
			return nil
		}
		cands := spec.CompleteArg(argPrefix, m.app)
		if len(cands) == 0 {
			return nil
		}
		out := make([]slashMatch, 0, len(cands))
		for _, cand := range cands {
			out = append(out, slashMatch{
				Name:  cand.Value,
				Desc:  cand.Desc,
				Fill:  "/" + cmdName + " " + cand.Value,
				IsArg: true,
			})
		}
		return out
	}

	q := strings.ToLower(strings.TrimPrefix(m.app.Input, "/"))
	specs := Catalog(m.app)
	type scoredMatch struct {
		match slashMatch
		score int
	}
	var scored []scoredMatch
	seen := map[string]bool{}
	for _, sp := range specs {
		key := strings.ToLower(sp.Name)
		if seen[key] {
			continue
		}
		if sp.Hidden && q == "" {
			continue
		}
		if sp.Hidden && !strings.HasPrefix(key, q) {
			continue
		}
		aliasStr := strings.Join(sp.Aliases, " ")
		if s, ok := FuzzyMatchScore(q, sp.Name, aliasStr, sp.Desc, string(sp.Source)); ok {
			seen[key] = true
			scored = append(scored, scoredMatch{
				match: slashMatch{
					Name:    "/" + sp.Name,
					Desc:    sp.Desc,
					ArgHint: sp.ArgHint,
					Source:  sp.Source,
				},
				score: s,
			})
		}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].match.Name < scored[j].match.Name
	})
	out := make([]slashMatch, len(scored))
	for i := range scored {
		out[i] = scored[i].match
	}
	return out
}

const slashPopupMaxVisible = 8

func popupBoxInnerWidth(width int) (innerW, padX int) {
	if width <= 0 {
		width = 80
	}
	padX = 1
	if width < 6 {
		padX = 0
	}
	innerW = max(1, width-2-2*padX)
	return innerW, padX
}

func renderNoMatchSlashPopup(width int, t Theme) string {
	innerW, padX := popupBoxInnerWidth(width)
	hdr := fitExactWidth("Commands", innerW)
	msg := fitExactWidth("  No matching commands (press Enter or /help)", innerW)
	ftr := fitExactWidth("Close esc", innerW)
	if t.NoColor {
		return sharpBoxStyle(t, "", 0, padX).Render(hdr + "\n" + msg + "\n" + ftr)
	}
	header := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Accent)).Bold(true).Render(hdr)
	body := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(msg)
	footer := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(ftr)
	return sharpBoxStyle(t, "", 0, padX).Render(header + "\n" + body + "\n" + footer)
}

func (m *model) clampSlashIdx(matches []slashMatch) {
	if len(matches) == 0 {
		m.slashIdx = 0
		m.slashScroll = 0
		return
	}
	if m.slashIdx < 0 {
		m.slashIdx = len(matches) - 1
	}
	if m.slashIdx >= len(matches) {
		m.slashIdx = 0
	}
	// Keep m.slashScroll anchored; only scroll when selection leaves the visible window.
	if m.slashScroll < 0 {
		m.slashScroll = 0
	}
	if m.slashIdx < m.slashScroll {
		m.slashScroll = m.slashIdx
	} else if m.slashIdx >= m.slashScroll+slashPopupMaxVisible {
		m.slashScroll = m.slashIdx - slashPopupMaxVisible + 1
	}
	maxStart := max(0, len(matches)-slashPopupMaxVisible)
	if m.slashScroll > maxStart {
		m.slashScroll = maxStart
	}
}

// renderSlashPopup renders the slash-command autocomplete popup in the unified
// model-selector card style using a default scroll offset derived from selectedIdx.
func renderSlashPopup(matches []slashMatch, selectedIdx int, width int, t Theme) string {
	return renderSlashPopupWithScroll(matches, selectedIdx, 0, width, t)
}

// renderSlashPopupWithScroll renders the slash/file autocomplete popup anchored
// to scrollStart, strictly clamping every row to innerW so borders never wrap.
func renderSlashPopupWithScroll(matches []slashMatch, selectedIdx, scrollStart, width int, t Theme) string {
	if len(matches) == 0 {
		return ""
	}
	const maxVisible = slashPopupMaxVisible
	if selectedIdx < 0 {
		selectedIdx = 0
	}
	if selectedIdx >= len(matches) {
		selectedIdx = len(matches) - 1
	}
	start := scrollStart
	if start < 0 {
		start = 0
	}
	if selectedIdx < start {
		start = selectedIdx
	} else if selectedIdx >= start+maxVisible {
		start = selectedIdx - maxVisible + 1
	}
	if maxStart := max(0, len(matches)-maxVisible); start > maxStart {
		start = maxStart
	}
	end := min(len(matches), start+maxVisible)

	innerW, padX := popupBoxInnerWidth(width)
	// Reserve 1 column for scrollbar and (in NoColor) 1 column for leading '>'/' '.
	leadW := 0
	if t.NoColor {
		leadW = 1
	}
	sbW := 1
	if innerW <= leadW+sbW+2 {
		sbW = 0
	}
	contentW := max(1, innerW-leadW-sbW)

	// Compute stable column width across all matches (not just the visible slice)
	// so column alignment never shifts as the user scrolls.
	cmdCol := 18
	for i := range matches {
		lbl := matches[i].Name
		if matches[i].ArgHint != "" && !matches[i].IsArg {
			lbl += " " + matches[i].ArgHint
		}
		if w := ansi.StringWidth(lbl) + 2; w > cmdCol {
			cmdCol = w
		}
	}
	maxCol := min(32, contentW/2)
	if maxCol < 1 {
		maxCol = 1
	}
	if cmdCol > maxCol {
		cmdCol = maxCol
	}
	if contentW < 42 && cmdCol > 18 {
		cmdCol = min(16, maxCol)
	}
	prefixW := 2
	if contentW < 6 {
		prefixW = 0
	}
	descCol := max(0, contentW-prefixW-cmdCol-1)

	selBg := lipgloss.Color(t.Palette.Accent)
	selFg := t.selectFg()
	headerFg := lipgloss.Color(t.Palette.Accent)
	if t.NoColor {
		selBg = ""
		headerFg = ""
	}

	fillRow := func(s string, st lipgloss.Style) string {
		exact := fitExactWidth(s, innerW)
		if t.NoColor {
			return exact
		}
		return st.Render(exact)
	}

	total := len(matches)
	vis := end - start
	thumbStart := 0
	thumbLen := vis
	if total > vis && vis > 0 {
		thumbLen = max(1, (vis*vis)/total)
		thumbStart = (start * (vis - thumbLen)) / max(1, total-vis)
	}

	var rows []string

	// Header row: accent section title left, muted count + esc right.
	hdrLeft := "Commands"
	if matches[0].IsArg {
		hdrLeft = "Arguments"
	}
	if matches[0].IsFile {
		hdrLeft = "Files"
	}
	hdrRight := "esc"
	if total > vis {
		hdrRight = fmt.Sprintf("%d/%d · esc", selectedIdx+1, total)
	}
	hdrRightFit := ansi.Truncate(hdrRight, max(0, innerW/2), "…")
	hdrLeftBudget := max(0, innerW-ansi.StringWidth(hdrRightFit)-1)
	hdrLeftFit := ansi.Truncate(hdrLeft, hdrLeftBudget, "…")
	hdrGap := max(0, innerW-ansi.StringWidth(hdrLeftFit)-ansi.StringWidth(hdrRightFit))
	if t.NoColor {
		rows = append(rows, fitExactWidth(hdrLeftFit+strings.Repeat(" ", hdrGap)+hdrRightFit, innerW))
	} else {
		rows = append(rows,
			lipgloss.NewStyle().Foreground(headerFg).Bold(true).Render(hdrLeftFit)+
				strings.Repeat(" ", hdrGap)+
				lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(hdrRightFit))
	}

	for i := start; i < end; i++ {
		item := matches[i]
		nameRaw := item.Name
		if item.ArgHint != "" && !item.IsArg {
			nameRaw += " " + item.ArgHint
		}
		name := ansi.Truncate(nameRaw, cmdCol, "…")
		namePad := name + strings.Repeat(" ", max(0, cmdCol-ansi.StringWidth(name)))
		descRaw := item.Desc
		if item.Source != "" && item.Source != SourceBuiltin {
			tag := "[" + string(item.Source) + "]"
			if descRaw == "" {
				descRaw = tag
			} else {
				descRaw += " " + tag
			}
		}
		desc := ""
		if descCol > 0 {
			desc = ansi.Truncate(descRaw, descCol, "…")
		}

		sbGlyph := ""
		if sbW > 0 {
			sbGlyph = " "
			if total > vis {
				rel := i - start
				if rel >= thumbStart && rel < thumbStart+thumbLen {
					sbGlyph = "┃"
				} else {
					sbGlyph = "│"
				}
			}
		}

		prefSel := "● "
		prefUnsel := "  "
		if prefixW == 0 {
			prefSel = ""
			prefUnsel = ""
		}

		if i == selectedIdx {
			line := prefSel + namePad
			if descCol > 0 {
				line += " " + desc
			}
			line = fitExactWidth(line, contentW)
			if t.NoColor {
				rows = append(rows, fitExactWidth(">"+line+sbGlyph, innerW))
			} else {
				st := lipgloss.NewStyle().Background(selBg).Foreground(selFg).Bold(true)
				sb := ""
				if sbW > 0 {
					sb = lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(sbGlyph)
				}
				rows = append(rows, st.Render(line)+sb)
			}
		} else {
			leftPart := prefUnsel + namePad
			if descCol > 0 {
				leftPart += " "
			}
			leftPart = ansi.Truncate(leftPart, contentW, "")
			remW := max(0, contentW-ansi.StringWidth(leftPart))
			rightPart := fitExactWidth(desc, remW)
			if t.NoColor {
				rows = append(rows, fitExactWidth(" "+leftPart+rightPart+sbGlyph, innerW))
			} else {
				rowStr := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text)).Render(leftPart) +
					lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(rightPart+sbGlyph)
				rows = append(rows, rowStr)
			}
		}
	}

	// Footer hint row matching the model selector footer.
	footer := "Select enter   Complete tab   Close esc"
	rows = append(rows, fillRow(footer, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))

	content := strings.Join(rows, "\n")
	return sharpBoxStyle(t, "", 0, padX).Render(content)
}

// renderPermissionPrompt renders an interactive 3-option radio-style permission
// card in Affer's unified card theme, strictly clamped to width cells.
func renderPermissionPrompt(tool, preview string, selected int, feedback string, width, height int, t Theme) string {
	return renderPermissionPromptForAgent("", tool, preview, selected, feedback, width, height, t)
}

func renderPermissionPromptForAgent(subagentLabel, tool, preview string, selected int, feedback string, width, height int, t Theme) string {
	innerW, padX := popupBoxInnerWidth(width)
	if selected < 0 {
		selected = 0
	}
	if selected > 2 {
		selected = 2
	}

	accentFg := lipgloss.Color(t.Palette.Accent)
	textFg := lipgloss.Color(t.Palette.Text)
	dimFg := lipgloss.Color(t.Palette.Dim)
	if t.NoColor {
		accentFg, textFg, dimFg = "", "", ""
	}

	fillRow := func(s string, st lipgloss.Style) string {
		exact := fitExactWidth(s, innerW)
		if t.NoColor {
			return exact
		}
		return st.Render(exact)
	}

	var lines []string

	// Header row: title + esc hint.
	title := "Permission required"
	escTxt := "esc"
	escW := ansi.StringWidth(escTxt)
	if innerW <= escW+2 {
		lines = append(lines, fillRow(title, lipgloss.NewStyle().Foreground(textFg).Bold(true)))
	} else {
		titleFit := ansi.Truncate(title, innerW-escW-1, "…")
		gap := max(1, innerW-ansi.StringWidth(titleFit)-escW)
		if t.NoColor {
			lines = append(lines, fitExactWidth(titleFit+strings.Repeat(" ", gap)+escTxt, innerW))
		} else {
			lines = append(lines,
				lipgloss.NewStyle().Foreground(textFg).Bold(true).Render(titleFit)+
					strings.Repeat(" ", gap)+
					lipgloss.NewStyle().Foreground(dimFg).Render(escTxt))
		}
	}

	// Subagent attribution banner or tool name + wrapped command/target preview.
	if lbl := strings.TrimSpace(subagentLabel); lbl != "" {
		cmdHint := strings.TrimSpace(preview)
		if cmdHint == "" {
			cmdHint = tool
		}
		if idx := strings.IndexByte(cmdHint, '\n'); idx >= 0 {
			cmdHint = strings.TrimSpace(cmdHint[:idx])
		}
		askLine := fmt.Sprintf("? %s wants to run %s", lbl, cmdHint)
		lines = append(lines, fillRow(askLine, lipgloss.NewStyle().Foreground(accentFg).Bold(true)))
	} else if tool != "" {
		lines = append(lines, fillRow(tool, lipgloss.NewStyle().Foreground(accentFg).Bold(true)))
	}
	if strings.TrimSpace(preview) != "" {
		wrapped := strings.Split(ansi.Wrap(preview, max(12, innerW), " \t-"), "\n")
		if budget := max(2, height-14); height > 0 && len(wrapped) > budget {
			wrapped = append(wrapped[:budget-1], "[... preview shortened to fit]")
		}
		for _, pl := range wrapped {
			lines = append(lines, fillRow(pl, lipgloss.NewStyle().Foreground(dimFg)))
		}
	}

	// Blank spacer before radio options.
	lines = append(lines, strings.Repeat(" ", innerW))

	allowSessionLabel := "Yes, and always allow " + tool + " for this session"
	if tool == "bash" {
		allowSessionLabel = "Yes, and don't ask again for this command"
	} else if tool == "" {
		allowSessionLabel = "Yes, allow for this session"
	}
	rejectLabel := "No, reject (type to add feedback)"
	if feedback != "" {
		cursor := ""
		if selected == 2 {
			cursor = "▏"
		}
		rejectLabel = "No, reject: " + feedback + cursor
	} else if selected == 2 {
		rejectLabel = "No, reject (type to add feedback)▏"
	}

	options := [3]string{
		allowSessionLabel,
		"Yes, proceed",
		rejectLabel,
	}

	for i, label := range options {
		isSel := i == selected
		glyph := "○"
		if isSel {
			glyph = "●"
		}
		prefixPlain := fmt.Sprintf("%d (%s) ", i+1, glyph)
		prefixW := ansi.StringWidth(prefixPlain)
		avail := max(1, innerW-prefixW)
		labelFit := ansi.Truncate(label, avail, "…")
		pad := max(0, innerW-prefixW-ansi.StringWidth(labelFit))
		if t.NoColor {
			lines = append(lines, fitExactWidth(prefixPlain+labelFit, innerW))
			continue
		}
		if isSel {
			numPart := lipgloss.NewStyle().Foreground(textFg).Bold(true).Render(fmt.Sprintf("%d (", i+1))
			dotPart := lipgloss.NewStyle().Foreground(accentFg).Bold(true).Render(glyph)
			restPart := lipgloss.NewStyle().Foreground(textFg).Bold(true).Render(") " + labelFit + strings.Repeat(" ", pad))
			lines = append(lines, numPart+dotPart+restPart)
		} else {
			lines = append(lines, lipgloss.NewStyle().Foreground(dimFg).Render(prefixPlain+labelFit+strings.Repeat(" ", pad)))
		}
	}

	// Blank spacer + compact Affer-styled footer bar.
	lines = append(lines, strings.Repeat(" ", innerW))
	footer := "↑/↓ or 1-3 select · enter confirm · ctrl+o allow session · esc cancel"
	lines = append(lines, fillRow(footer, lipgloss.NewStyle().Foreground(dimFg)))

	content := strings.Join(lines, "\n")
	return sharpBoxStyle(t, "", 0, padX).Render(content)
}

// renderRequestCard renders permission and ask-tool prompts in the unified
// model-selector card theme, strictly clamped to width cells.
func renderRequestCard(title, section, body, inputLine, footer string, width int, t Theme) string {
	innerW, padX := popupBoxInnerWidth(width)
	headerFg := lipgloss.Color(t.Palette.Accent)
	if t.NoColor {
		headerFg = ""
	}

	fillRow := func(s string, st lipgloss.Style) string {
		exact := fitExactWidth(s, innerW)
		if t.NoColor {
			return exact
		}
		return st.Render(exact)
	}

	var lines []string
	escTxt := "esc"
	escW := ansi.StringWidth(escTxt)
	if innerW <= escW+2 {
		lines = append(lines, fillRow(title, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text)).Bold(true)))
	} else {
		titleFit := ansi.Truncate(title, innerW-escW-1, "…")
		gap := max(1, innerW-ansi.StringWidth(titleFit)-escW)
		if t.NoColor {
			lines = append(lines, fitExactWidth(titleFit+strings.Repeat(" ", gap)+escTxt, innerW))
		} else {
			lines = append(lines,
				lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text)).Bold(true).Render(titleFit)+
					strings.Repeat(" ", gap)+
					lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(escTxt))
		}
	}

	if section != "" {
		lines = append(lines, fillRow(section, lipgloss.NewStyle().Foreground(headerFg).Bold(true)))
	}

	if body != "" {
		for _, bl := range strings.Split(body, "\n") {
			lines = append(lines, fillRow(bl, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text))))
		}
	}

	if inputLine != "" {
		for _, il := range strings.Split(inputLine, "\n") {
			st := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text))
			if strings.HasPrefix(il, "  (line ") && strings.HasSuffix(il, ")") {
				st = lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))
			}
			lines = append(lines, fillRow(il, st))
		}
	}

	if footer != "" {
		lines = append(lines, fillRow(footer, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))
	}

	content := strings.Join(lines, "\n")
	return sharpBoxStyle(t, "", 0, padX).Render(content)
}

// --- Modal opening & building ---

func (m *model) openModal(kind modalKind) {
	m.modal = kind
	m.modalQuery = ""
	m.modalIdx = 0
	m.modalScroll = 0
	m.modalRev++
	m.slashDismissed = true
	switch kind {
	case modalTheme:
		m.themeBackup = m.app.ThemeName()
	case modalConnectKey:
		m.connectKeyBuf = ""
	case modalRewind:
		if m.rewindMode == "" {
			m.rewindMode = checkpoint.RewindBoth
		}
	}
	m.ensureValidModalIdx()
}

func (m *model) closeModal(restoreTheme bool) {
	if m.modal == modalTheme && restoreTheme && m.themeBackup != "" {
		m.app.SetTheme(m.themeBackup)
	}
	m.modal = modalNone
	m.modalQuery = ""
	m.modalRev++
	m.connectKeyBuf = ""
	m.connectTarget = ""
	m.themeBackup = ""
	m.renameTarget = ""
	m.renameBuf = ""
}

func formatModelBadge(c ModelChoice) string {
	var parts []string
	if c.Price.ContextWindow > 0 {
		if c.Price.ContextWindow >= 1000000 {
			parts = append(parts, fmt.Sprintf("%dM", c.Price.ContextWindow/1000000))
		} else {
			parts = append(parts, fmt.Sprintf("%dk", c.Price.ContextWindow/1000))
		}
	}
	switch {
	case c.Price.PricingUnknown:
		parts = append(parts, "rates unknown")
	case local.IsLocalProvider(c.Provider, ""):
		parts = append(parts, "Local")
	case c.Price.Input == 0 && c.Price.Output == 0:
		if c.Connected {
			parts = append(parts, "Ready")
		}
	default:
		parts = append(parts, fmt.Sprintf("$%.2g/$%.2g", c.Price.Input, c.Price.Output))
	}
	if !c.Connected {
		parts = append(parts, "no key")
	}
	return strings.Join(parts, " · ")
}

type helpShortcut struct {
	Key  string
	Desc string
}

var builtinShortcuts = []helpShortcut{
	{"Esc / Ctrl+C", "interrupt running response"},
	{"Ctrl+C (×2)", "quit affer when idle"},
	{"Ctrl+D", "interrupt or quit"},
	{"Shift+Tab", "cycle permission mode"},
	{"Ctrl+P / Ctrl+K", "open command palette"},
	{"F2 / Alt+M", "open model picker"},
	{"Ctrl+T", "open theme picker"},
	{"Ctrl+O", "expand thinking / tool output"},
	{"Shift+Enter", "insert newline in composer"},
	{"Ctrl+V / Alt+V", "paste clipboard image or text"},
	{"PgUp / PgDn", "scroll conversation"},
}

type modalItemsCacheKey struct {
	modal              modalKind
	modalQuery         string
	modalRev           uint64
	sessionAllProjects bool
	infoKind           string
	rewindMode         checkpoint.RewindMode
	themeName          string
	modelRef           string
	permMode           string
}

type modalItemsCache struct {
	valid     bool
	key       modalItemsCacheKey
	items     []pickerItem
	infoTitle string
	builds    int
}

func (m model) modalItemsWithTitle() ([]pickerItem, string) {
	var themeName, modelRef, permMode string
	if m.app != nil {
		themeName = m.app.Theme.Palette.Name
		modelRef = m.app.ModelRef()
		permMode = m.app.PermMode()
	}
	key := modalItemsCacheKey{
		modal:              m.modal,
		modalQuery:         m.modalQuery,
		modalRev:           m.modalRev,
		sessionAllProjects: m.sessionAllProjects,
		infoKind:           m.infoKind,
		rewindMode:         m.rewindMode,
		themeName:          themeName,
		modelRef:           modelRef,
		permMode:           permMode,
	}
	if c := m.modalItemsCache; c != nil && c.valid && c.key == key {
		return c.items, c.infoTitle
	}
	items, infoTitle := m.buildModalItemsUncached()
	if c := m.modalItemsCache; c != nil {
		c.valid = true
		c.key = key
		c.items = items
		c.infoTitle = infoTitle
		c.builds++
	}
	return items, infoTitle
}

func (m model) buildModalItems() []pickerItem {
	items, _ := m.modalItemsWithTitle()
	return items
}

func (m model) buildModalItemsUncached() ([]pickerItem, string) {
	q := strings.ToLower(strings.TrimSpace(m.modalQuery))
	matchesQuery := func(fields ...string) bool {
		if q == "" {
			return true
		}
		for _, f := range fields {
			if strings.Contains(strings.ToLower(f), q) {
				return true
			}
		}
		return false
	}

	switch m.modal {
	case modalModel:
		models := m.app.ConnectedCatalogModels()
		var recents, favs []ModelChoice
		byProv := map[string][]ModelChoice{}
		var provOrder []string
		seenProv := map[string]bool{}

		for _, mc := range models {
			if !matchesQuery(mc.Ref, mc.ModelID, mc.Provider, providerDisplayName(mc.Provider)) {
				continue
			}
			if mc.Recent {
				recents = append(recents, mc)
			}
			if mc.Favorite {
				favs = append(favs, mc)
			}
			if !seenProv[mc.Provider] {
				seenProv[mc.Provider] = true
				provOrder = append(provOrder, mc.Provider)
			}
			byProv[mc.Provider] = append(byProv[mc.Provider], mc)
		}

		var items []pickerItem
		addModelRow := func(mc ModelChoice, showProvSub bool) {
			prefix := "  "
			prefixOK := false
			if mc.Active {
				prefix = "● "
				prefixOK = true
			} else if mc.Favorite {
				prefix = "★ "
			}
			sub := ""
			if showProvSub {
				sub = providerDisplayName(mc.Provider)
			}
			items = append(items, pickerItem{
				ID:        mc.Ref,
				Label:     mc.ModelID,
				Sublabel:  sub,
				Badge:     formatModelBadge(mc),
				Prefix:    prefix,
				PrefixOK:  prefixOK,
				Active:    mc.Active,
				Connected: mc.Connected,
			})
		}

		if len(favs) > 0 && q == "" {
			items = append(items, pickerItem{IsHeader: true, Header: "Favorites"})
			for _, mc := range favs {
				addModelRow(mc, true)
			}
		}
		if len(recents) > 0 && q == "" {
			items = append(items, pickerItem{IsHeader: true, Header: "Recent"})
			for _, mc := range recents {
				addModelRow(mc, true)
			}
		}
		for _, prov := range provOrder {
			hdr := providerDisplayName(prov)
			if m.app.HasProviderAuth(prov) {
				hdr += "  ✓"
			}
			items = append(items, pickerItem{IsHeader: true, Header: hdr})
			for _, mc := range byProv[prov] {
				addModelRow(mc, false)
			}
		}
		return items, ""

	case modalConnect:
		provs := m.app.ProviderList()
		var pop, other []ProviderChoice
		for _, p := range provs {
			if !matchesQuery(p.Name, p.DisplayName, p.EnvVar) {
				continue
			}
			if p.Popular {
				pop = append(pop, p)
			} else {
				other = append(other, p)
			}
		}
		var items []pickerItem
		addProv := func(p ProviderChoice) {
			prefix := "  "
			if p.Connected {
				prefix = "✓ "
			}
			badge := p.EnvVar
			if p.NoAuth {
				if p.LocalRunning {
					badge = "local · running"
				} else if p.Connected {
					badge = "connected"
				} else {
					badge = "local · not running"
				}
			} else if p.Connected {
				badge = "connected"
			}
			items = append(items, pickerItem{
				ID:        p.Name,
				Label:     p.DisplayName,
				Badge:     badge,
				Prefix:    prefix,
				PrefixOK:  p.Connected,
				Connected: p.Connected,
			})
		}
		if len(pop) > 0 {
			items = append(items, pickerItem{IsHeader: true, Header: "Popular"})
			for _, p := range pop {
				addProv(p)
			}
		}
		if len(other) > 0 {
			items = append(items, pickerItem{IsHeader: true, Header: "Providers"})
			for _, p := range other {
				addProv(p)
			}
		}
		return items, ""

	case modalTheme:
		cur := m.app.ThemeName()
		var items []pickerItem
		items = append(items, pickerItem{IsHeader: true, Header: "Built-in Themes"})
		for _, name := range ThemeNames() {
			if !matchesQuery(name) {
				continue
			}
			prefix := "  "
			if name == cur {
				prefix = "● "
			}
			items = append(items, pickerItem{
				ID:       name,
				Label:    name,
				Prefix:   prefix,
				PrefixOK: name == cur,
				Active:   name == cur,
			})
		}
		return items, ""

	case modalSession:
		cur := m.app.SessionID()
		sessions := append([]SessionInfo(nil), m.app.ListSessionsScoped(m.sessionAllProjects)...)
		sort.SliceStable(sessions, func(i, j int) bool {
			if sessions[i].IsPinned != sessions[j].IsPinned {
				return sessions[i].IsPinned
			}
			ai, aj := sessionActivityMs(sessions[i]), sessionActivityMs(sessions[j])
			if ai != aj {
				return ai > aj
			}
			return sessions[i].ID > sessions[j].ID
		})

		now := time.Now()
		todayY, todayM, todayD := now.Date()
		yestY, yestM, yestD := now.AddDate(0, 0, -1).Date()

		var items []pickerItem
		lastGroup := ""
		for _, s := range sessions {
			tsMs := sessionActivityMs(s)
			var ts time.Time
			if tsMs > 0 {
				ts = time.UnixMilli(tsMs)
			}
			title := sessionDisplayTitle(s, ts)
			projName := filepath.Base(s.ProjectDir)
			if !matchesQuery(s.ID, title, s.FirstUserMessage, s.Preview, s.ProjectDir, projName) {
				continue
			}
			group := "Sessions"
			if s.IsPinned {
				group = "Pinned"
			} else if !ts.IsZero() {
				y, mo, d := ts.Local().Date()
				switch {
				case y == todayY && mo == todayM && d == todayD:
					group = "Today"
				case y == yestY && mo == yestM && d == yestD:
					group = "Yesterday"
				default:
					group = ts.Local().Format("Mon Jan 2 2006")
				}
			}
			if group != lastGroup {
				items = append(items, pickerItem{IsHeader: true, Header: group})
				lastGroup = group
			}
			prefix := "  "
			if s.ID == cur {
				prefix = "● "
			}
			badge := ""
			if m.sessionAllProjects && projName != "" && projName != "." {
				badge = projName
			} else if !ts.IsZero() {
				badge = ts.Local().Format("15:04")
			}
			items = append(items, pickerItem{
				ID:       s.ID,
				Label:    title,
				Badge:    badge,
				Prefix:   prefix,
				PrefixOK: s.ID == cur,
				Active:   s.ID == cur,
			})
		}
		return items, ""

	case modalCommands:
		var items []pickerItem
		items = append(items, pickerItem{IsHeader: true, Header: "Commands & Actions"})
		type scoredSpec struct {
			spec  CommandSpec
			score int
		}
		var matched []scoredSpec
		for _, sp := range Catalog(m.app) {
			if sp.Hidden && q == "" {
				continue
			}
			s, ok := FuzzyMatchScore(q, sp.Name, strings.Join(sp.Aliases, " "), sp.Desc, sp.Category, string(sp.Source))
			if ok {
				matched = append(matched, scoredSpec{spec: sp, score: s})
			}
		}
		if q != "" {
			sort.SliceStable(matched, func(i, j int) bool {
				if matched[i].score != matched[j].score {
					return matched[i].score > matched[j].score
				}
				return matched[i].spec.Name < matched[j].spec.Name
			})
		}
		for _, ms := range matched {
			sp := ms.spec
			lbl := "/" + sp.Name
			if sp.ArgHint != "" {
				lbl += " " + sp.ArgHint
			}
			badge := sp.Desc
			if sp.Source != SourceBuiltin {
				badge += " [" + string(sp.Source) + "]"
			}
			items = append(items, pickerItem{
				ID:     sp.Name,
				Label:  lbl,
				Badge:  badge,
				Prefix: "  ",
			})
		}
		return items, ""

	case modalHelp:
		var items []pickerItem
		var cmdRows, extRows []pickerItem
		for _, sp := range Catalog(m.app) {
			if sp.Hidden && q == "" {
				continue
			}
			if _, ok := FuzzyMatchScore(q, sp.Name, "/"+sp.Name, strings.Join(sp.Aliases, " "), sp.Desc, sp.Category, string(sp.Source)); !ok {
				continue
			}
			lbl := "/" + sp.Name
			if sp.ArgHint != "" {
				lbl += " " + sp.ArgHint
			}
			row := pickerItem{
				ID:     sp.Name,
				Label:  lbl,
				Badge:  sp.Desc,
				Prefix: "  ",
			}
			if sp.Source == SourceBuiltin {
				cmdRows = append(cmdRows, row)
			} else {
				row.Badge = sp.Desc + " [" + string(sp.Source) + "]"
				extRows = append(extRows, row)
			}
		}
		if len(cmdRows) > 0 {
			items = append(items, pickerItem{IsHeader: true, Header: "Commands"})
			items = append(items, cmdRows...)
		}
		if len(extRows) > 0 {
			items = append(items, pickerItem{IsHeader: true, Header: "Custom Commands, Skills & MCP"})
			items = append(items, extRows...)
		}

		var keyRows []pickerItem
		for _, sc := range builtinShortcuts {
			if !matchesQuery(sc.Key, sc.Desc) {
				continue
			}
			keyRows = append(keyRows, pickerItem{
				ID:     "",
				Label:  sc.Key,
				Badge:  sc.Desc,
				Prefix: "  ",
			})
		}
		if len(keyRows) > 0 {
			items = append(items, pickerItem{IsHeader: true, Header: "Keyboard Shortcuts"})
			items = append(items, keyRows...)
		}
		return items, ""

	case modalDoctor:
		checks := m.app.RunDoctor()
		var items []pickerItem
		passCnt, warnCnt, failCnt := 0, 0, 0
		for _, c := range checks {
			switch c.Status {
			case "PASS":
				passCnt++
			case "WARN":
				warnCnt++
			case "FAIL":
				failCnt++
			}
		}
		hdr := fmt.Sprintf("Diagnostics (%d pass · %d warn · %d fail)", passCnt, warnCnt, failCnt)
		items = append(items, pickerItem{IsHeader: true, Header: hdr})
		for _, c := range checks {
			if !matchesQuery(c.Name, c.Status, c.Detail) {
				continue
			}
			prefix := "✓ "
			ok := true
			switch c.Status {
			case "WARN":
				prefix = "⚠ "
				ok = false
			case "FAIL":
				prefix = "✗ "
				ok = false
			}
			items = append(items, pickerItem{
				ID:       c.Name,
				Label:    c.Name,
				Badge:    c.Detail,
				Prefix:   prefix,
				PrefixOK: ok,
			})
		}
		return items, ""

	case modalPermissions:
		cur := m.app.PermMode()
		modes := []struct {
			id   string
			desc string
		}{
			{"default", "Ask before edits & shell commands"},
			{"acceptEdits", "Auto-approve file edits, ask for bash"},
			{"plan", "Read-only planning mode (no writes)"},
			{"bypassPermissions", "Allow all tool calls without asking"},
		}
		var items []pickerItem
		items = append(items, pickerItem{IsHeader: true, Header: "Permission Mode"})
		for _, md := range modes {
			if !matchesQuery(md.id, md.desc, ModeLabel(md.id)) {
				continue
			}
			prefix := "  "
			if md.id == cur {
				prefix = "● "
			}
			items = append(items, pickerItem{
				ID:       md.id,
				Label:    md.id,
				Badge:    md.desc,
				Prefix:   prefix,
				PrefixOK: md.id == cur,
				Active:   md.id == cur,
			})
		}
		if m.app.permEngine != nil {
			r := m.app.permEngine.Cfg.Rules
			items = append(items, pickerItem{IsHeader: true, Header: "Active Rules"})
			items = append(items,
				pickerItem{Label: "Allow rules", Badge: fmt.Sprintf("%d", len(r.Allow)), Prefix: "  "},
				pickerItem{Label: "Ask rules", Badge: fmt.Sprintf("%d", len(r.Ask)), Prefix: "  "},
				pickerItem{Label: "Deny rules", Badge: fmt.Sprintf("%d", len(r.Deny)), Prefix: "  "},
				pickerItem{Label: "Additional dirs", Badge: fmt.Sprintf("%d", len(m.app.permEngine.Cfg.AdditionalDirs)), Prefix: "  "},
			)
		}
		return items, ""

	case modalRewind:
		pts := m.app.ListRewindPoints()
		var turns, snaps []pickerItem
		for _, pt := range pts {
			if !matchesQuery(pt.ID, pt.Label, pt.Badge, pt.Kind) {
				continue
			}
			it := pickerItem{
				ID:     pt.Kind + ":" + pt.ID,
				Label:  pt.Label,
				Badge:  pt.Badge,
				Prefix: "  ",
			}
			if pt.Kind == "turn" {
				turns = append(turns, it)
			} else {
				snaps = append(snaps, it)
			}
		}
		var items []pickerItem
		if len(turns) > 0 {
			items = append(items, pickerItem{IsHeader: true, Header: fmt.Sprintf("Conversation Turns (mode: %s)", m.rewindMode)})
			items = append(items, turns...)
		}
		if len(snaps) > 0 {
			items = append(items, pickerItem{IsHeader: true, Header: "File Checkpoints"})
			items = append(items, snaps...)
		}
		if len(items) == 0 {
			items = append(items, pickerItem{IsHeader: true, Header: "Checkpoints"})
			items = append(items, pickerItem{Label: "No turns or file checkpoints yet", Prefix: "  "})
		}
		return items, ""

	case modalInfo:
		infoTitle, allItems := m.app.InspectorItems(m.infoKind)
		if q == "" {
			return allItems, infoTitle
		}
		var filtered []pickerItem
		var pendingHdr *pickerItem
		for i := range allItems {
			it := allItems[i]
			if it.IsHeader {
				h := it
				pendingHdr = &h
				continue
			}
			if matchesQuery(it.Label, it.Badge, it.Sublabel) {
				if pendingHdr != nil {
					filtered = append(filtered, *pendingHdr)
					pendingHdr = nil
				}
				filtered = append(filtered, it)
			}
		}
		return filtered, infoTitle
	}
	return nil, ""
}

// modalBoxDims computes anchored modal dimensions guaranteed to fit inside
// width x height without clipping borders or wrapping rows.
func modalBoxDims(width, height int) (boxW, innerW, padX, padY, bodyRows int) {
	boxW = 68
	if width > 0 {
		boxW = min(68, max(38, width-8))
		if boxW > width {
			boxW = width
		}
	}
	padX = 1
	if boxW < 6 {
		padX = 0
	}
	innerW = max(1, boxW-2-2*padX)

	padY = 1
	// List modal vertical chrome: border(2) + padY(2*padY) + title(1) + gap(1)
	// + search(1) + gap(1) + gap(1) + footer(1) = 8 + 2*padY.
	if height <= 0 {
		bodyRows = 12
		return
	}
	avail := height - (8 + 2*padY)
	if avail < 1 {
		padY = 0
		avail = height - 8
	}
	bodyRows = max(1, min(16, avail))
	return
}

// modalBodyRows returns the fixed number of item rows rendered in list modals
// for a terminal of the given height.
func modalBodyRows(height int) int {
	_, _, _, _, bodyRows := modalBoxDims(0, height)
	return bodyRows
}

// syncModalScroll keeps m.modalScroll anchored and only adjusts it when
// m.modalIdx leaves the visible window [m.modalScroll, m.modalScroll+bodyRows-1].
func (m *model) syncModalScroll() {
	if m.modal == modalNone || m.modal == modalDiff || m.modal == modalSubagents || m.modal == modalSessionRename || m.modal == modalConnectKey {
		m.modalScroll = 0
		return
	}
	m.syncModalScrollWithItems(m.buildModalItems())
}

func (m *model) syncModalScrollWithItems(items []pickerItem) {
	if m.modal == modalNone || m.modal == modalDiff || m.modal == modalSubagents || m.modal == modalSessionRename || m.modal == modalConnectKey {
		m.modalScroll = 0
		return
	}
	if len(items) == 0 {
		m.modalScroll = 0
		return
	}
	bodyRows := modalBodyRows(m.height)
	start := m.modalScroll
	if start < 0 {
		start = 0
	}
	if m.modalIdx < start {
		start = m.modalIdx
		if start > 0 && items[start-1].IsHeader {
			start--
		}
	} else if m.modalIdx >= start+bodyRows {
		start = m.modalIdx - bodyRows + 1
	}
	maxStart := max(0, len(items)-bodyRows)
	if start > maxStart {
		start = maxStart
	}
	if start < 0 {
		start = 0
	}
	m.modalScroll = start
}

func (m *model) ensureValidModalIdx() {
	items := m.buildModalItems()
	if len(items) == 0 {
		m.modalIdx = 0
		m.modalScroll = 0
		return
	}
	if m.modalIdx >= len(items) {
		m.modalIdx = len(items) - 1
	}
	if m.modalIdx < 0 {
		m.modalIdx = 0
	}
	if items[m.modalIdx].IsHeader {
		found := false
		for i := m.modalIdx; i < len(items); i++ {
			if !items[i].IsHeader {
				m.modalIdx = i
				found = true
				break
			}
		}
		if !found {
			for i := m.modalIdx; i >= 0; i-- {
				if !items[i].IsHeader {
					m.modalIdx = i
					break
				}
			}
		}
	}
	m.syncModalScrollWithItems(items)
}

func (m *model) moveModalIdx(delta int) {
	items := m.buildModalItems()
	if len(items) == 0 {
		return
	}
	// Find selectable indices.
	var selectable []int
	curPos := -1
	for i, it := range items {
		if !it.IsHeader {
			if i == m.modalIdx {
				curPos = len(selectable)
			}
			selectable = append(selectable, i)
		}
	}
	if len(selectable) == 0 {
		return
	}
	if curPos < 0 {
		curPos = 0
	}
	nextPos := curPos + delta
	if delta < -1 || delta > 1 {
		if nextPos < 0 {
			nextPos = 0
		}
		if nextPos >= len(selectable) {
			nextPos = len(selectable) - 1
		}
	} else {
		if nextPos < 0 {
			nextPos = len(selectable) - 1
		}
		if nextPos >= len(selectable) {
			nextPos = 0
		}
	}
	m.modalIdx = selectable[nextPos]
	m.syncModalScrollWithItems(items)

	// Live preview when browsing themes.
	if m.modal == modalTheme {
		m.app.SetTheme(items[m.modalIdx].ID)
	}
}

func (m model) handleModalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.modal == modalDiff {
		return m.handleDiffKey(msg)
	}
	if m.modal == modalSubagents {
		return m.handleSubagentKey(msg)
	}
	if m.modal == modalSessionRename {
		switch msg.String() {
		case "esc":
			m.openModal(modalSession)
			return m, nil
		case "ctrl+c":
			m.closeModal(false)
			return m, nil
		case "enter":
			newTitle := strings.TrimSpace(m.renameBuf)
			target := m.renameTarget
			if target != "" && newTitle != "" {
				if err := m.app.RenameSession(target, newTitle); err != nil {
					m.app.Print("rename failed: " + err.Error())
				}
			}
			m.openModal(modalSession)
			return m, nil
		case "backspace":
			if r := []rune(m.renameBuf); len(r) > 0 {
				prev := stepInputCursor(m.renameBuf, len(r), -1)
				m.renameBuf = string(r[:prev])
			}
			return m, nil
		default:
			if ins := sanitizedKeyText(msg, false); ins != "" {
				m.renameBuf += ins
			}
			return m, nil
		}
	}
	if m.modal == modalConnectKey {
		switch msg.String() {
		case "esc":
			m.connectKeyBuf = ""
			m.openModal(modalConnect)
			return m, nil
		case "ctrl+c":
			m.connectKeyBuf = ""
			m.closeModal(false)
			return m, nil
		case "enter":
			key := strings.TrimSpace(m.connectKeyBuf)
			m.connectKeyBuf = ""
			prov := m.connectTarget
			if key == "" {
				m.app.Print("cancelled: empty API key")
				m.openModal(modalConnect)
				return m, nil
			}
			switched, err := m.app.SaveProviderKey(prov, key)
			if err != nil {
				m.app.Print("failed to save key: " + err.Error())
				m.closeModal(false)
				return m, nil
			}
			msgTxt := fmt.Sprintf("saved API key for %s", providerDisplayName(prov))
			if switched != "" {
				msgTxt += " · active model: " + switched
			}
			m.app.Print(msgTxt)
			m.openModal(modalModel)
			return m, refreshCatalogCmd(m.app)
		case "backspace":
			if r := []rune(m.connectKeyBuf); len(r) > 0 {
				prev := stepInputCursor(m.connectKeyBuf, len(r), -1)
				m.connectKeyBuf = string(r[:prev])
			}
			return m, nil
		default:
			if ins := sanitizedKeyText(msg, false); ins != "" {
				m.connectKeyBuf += ins
			}
			return m, nil
		}
	}

	switch msg.String() {
	case "esc":
		m.closeModal(true)
		return m, nil
	case "ctrl+c":
		m.closeModal(true)
		return m, nil
	case "up", "ctrl+k":
		m.moveModalIdx(-1)
		return m, nil
	case "down", "ctrl+j":
		m.moveModalIdx(1)
		return m, nil
	case "pgup":
		m.moveModalIdx(-6)
		return m, nil
	case "pgdown":
		m.moveModalIdx(6)
		return m, nil
	case "ctrl+a":
		if m.modal == modalModel {
			m.openModal(modalConnect)
			return m, nil
		}
		if m.modal == modalSession {
			m.sessionAllProjects = !m.sessionAllProjects
			m.modalIdx = 0
			m.modalScroll = 0
			m.modalRev++
			m.ensureValidModalIdx()
			return m, nil
		}
	case "ctrl+d":
		if m.modal == modalSession {
			items := m.buildModalItems()
			if m.modalIdx >= 0 && m.modalIdx < len(items) && !items[m.modalIdx].IsHeader {
				sel := items[m.modalIdx]
				if err := m.app.DeleteSessionByID(sel.ID); err != nil {
					m.app.Print("delete failed: " + err.Error())
				}
				m.modalRev++
				m.ensureValidModalIdx()
			}
			return m, nil
		}
	case "ctrl+r":
		if m.modal == modalSession {
			items := m.buildModalItems()
			if m.modalIdx >= 0 && m.modalIdx < len(items) && !items[m.modalIdx].IsHeader {
				sel := items[m.modalIdx]
				m.renameTarget = sel.ID
				curTitle := sel.Label
				if strings.HasPrefix(curTitle, "New session") {
					curTitle = ""
				}
				m.renameBuf = curTitle
				m.openModal(modalSessionRename)
				m.renameTarget = sel.ID
				m.renameBuf = curTitle
			}
			return m, nil
		}
	case "tab":
		if m.modal == modalRewind {
			switch m.rewindMode {
			case checkpoint.RewindBoth:
				m.rewindMode = checkpoint.RewindConversation
			case checkpoint.RewindConversation:
				m.rewindMode = checkpoint.RewindCode
			default:
				m.rewindMode = checkpoint.RewindBoth
			}
			m.modalRev++
			return m, nil
		}
	case "ctrl+f":
		if m.modal == modalModel {
			items := m.buildModalItems()
			if m.modalIdx >= 0 && m.modalIdx < len(items) && !items[m.modalIdx].IsHeader {
				ref := items[m.modalIdx].ID
				fav := m.app.ToggleFavoriteModel(ref)
				m.modalRev++
				if fav {
					m.app.Print("starred " + ref)
				} else {
					m.app.Print("unstarred " + ref)
				}
			}
			return m, nil
		}
	case "enter":
		items := m.buildModalItems()
		if m.modalIdx < 0 || m.modalIdx >= len(items) || items[m.modalIdx].IsHeader {
			return m, nil
		}
		sel := items[m.modalIdx]
		switch m.modal {
		case modalModel:
			m.app.SetModel(sel.ID)
			prov, _ := ai.ParseModelRef(sel.ID)
			if !m.app.HasProviderAuth(prov) {
				m.app.Print("model set to " + sel.ID + " (run /connect to add an API key for " + prov + ")")
			} else {
				m.app.Print("model switched to " + sel.ID)
			}
			m.closeModal(false)
			return m, nil
		case modalConnect:
			if ai.Presets[sel.ID].NoAuth {
				if m.app.HasProviderAuth(sel.ID) {
					if chosen := m.app.pickModelForProvider(sel.ID); chosen != "" {
						m.app.SetModel(chosen)
						m.app.Print("switched to local provider " + sel.ID + " (" + chosen + ")")
					}
					m.openModal(modalModel)
					return m, refreshCatalogCmd(m.app)
				}
				m.app.Print(providerDisplayName(sel.ID) + " is not running locally — start it and re-open /connect or /model")
				return m, refreshCatalogCmd(m.app)
			}
			m.connectTarget = sel.ID
			m.openModal(modalConnectKey)
			m.connectTarget = sel.ID
			return m, nil
		case modalTheme:
			m.app.SetTheme(sel.ID)
			m.app.Print("theme set to " + sel.ID)
			m.closeModal(false)
			return m, nil
		case modalSession:
			if err := m.app.ResumeSession(sel.ID); err != nil {
				m.app.Print("resume failed: " + err.Error())
			} else {
				m.renderCache = NewRenderCache()
				m.scrollOffset = 0
				m.scrollPinned = false
			}
			m.closeModal(false)
			return m, nil
		case modalCommands, modalHelp:
			if sel.ID == "" {
				// Non-executable info row (e.g. keyboard shortcut in Help).
				return m, nil
			}
			m.closeModal(false)
			if commandNeedsArg(sel.ID) {
				s := "/" + sel.ID + " "
				m.setInput(s, len([]rune(s)))
				return m, nil
			}
			return m.executeSlash("/" + sel.ID)
		case modalPermissions:
			if sel.ID == "" {
				return m, nil
			}
			if m.app.SetPermMode(sel.ID) {
				m.app.Print("permission mode: " + ModeLabel(sel.ID))
			}
			m.closeModal(false)
			return m, nil
		case modalRewind:
			if sel.ID == "" {
				return m, nil
			}
			parts := strings.SplitN(sel.ID, ":", 2)
			if len(parts) == 2 {
				mode := m.rewindMode
				if mode == "" {
					mode = checkpoint.RewindBoth
				}
				if err := m.app.RewindTo(parts[0], parts[1], mode); err != nil {
					m.app.Print("rewind failed: " + err.Error())
				} else {
					m.app.Print(fmt.Sprintf("rewound (%s) to %s", mode, sel.Label))
				}
			}
			m.closeModal(false)
			return m, nil
		case modalDoctor, modalInfo:
			infoKind := m.infoKind
			m.closeModal(false)
			if infoKind == "skills" && strings.HasPrefix(sel.ID, "skill:") {
				return m.executeSlash("/" + sel.ID)
			}
			return m, nil
		}
	case "backspace":
		if r := []rune(m.modalQuery); len(r) > 0 {
			m.modalQuery = string(r[:len(r)-1])
			m.modalIdx = 0
			m.modalScroll = 0
			m.modalRev++
			m.ensureValidModalIdx()
		}
		return m, nil
	default:
		if ins := sanitizedKeyText(msg, false); ins != "" {
			m.modalQuery += ins
			m.modalIdx = 0
			m.modalScroll = 0
			m.modalRev++
			m.ensureValidModalIdx()
			return m, nil
		}
	}
	return m, nil
}

// sanitizedKeyText filters out Windows coninput modifier-only NUL key events
// (e.g. pressing Ctrl/Alt alone emits KeyRunes{'\x00'}), Alt chords, and
// control characters while keeping normal printable text (and newlines/tabs
// when allowNewline is true).
func sanitizedKeyText(msg tea.KeyMsg, allowNewline bool) string {
	if (msg.Type != tea.KeyRunes && msg.Type != tea.KeySpace) || msg.Alt {
		return ""
	}
	if msg.Type == tea.KeySpace && len(msg.Runes) == 0 {
		return " "
	}
	s := string(msg.Runes)
	if allowNewline {
		s = strings.ReplaceAll(s, "\r\n", "\n")
	}
	var b strings.Builder
	for _, r := range s {
		if r == 0 || r == 0x7f {
			continue
		}
		if allowNewline && (r == '\r' || r == '\n' || r == '\t') {
			if r == '\r' {
				b.WriteByte('\n')
			} else {
				b.WriteRune(r)
			}
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (m model) modalTitleAndFooter() (title, footer string) {
	switch m.modal {
	case modalModel:
		return "Select model", "Connect provider ctrl+a   Favorite ctrl+f   Select enter"
	case modalConnect:
		return "Connect an integration", "Configure key enter   Back esc"
	case modalConnectKey:
		return "Connect " + providerDisplayName(m.connectTarget), "Paste or type API key   Save enter   Back esc"
	case modalTheme:
		return "Select theme", "Live preview ↑/↓   Apply enter   Cancel esc"
	case modalSession:
		scope := "all projects ctrl+a"
		if m.sessionAllProjects {
			scope = "current project ctrl+a"
		}
		return "Sessions", "delete ctrl+d   rename ctrl+r   " + scope
	case modalSessionRename:
		return "Rename session", "Save enter   Back esc"
	case modalCommands:
		return "Commands", "Run enter   Close esc"
	case modalHelp:
		return "Help & Commands", "Run command enter   Scroll ↑/↓   Close esc"
	case modalDoctor:
		return "Doctor Diagnostics", "Scroll ↑/↓   Close enter / esc"
	case modalPermissions:
		return "Permissions", "Apply mode enter   Cancel esc"
	case modalRewind:
		mode := m.rewindMode
		if mode == "" {
			mode = checkpoint.RewindBoth
		}
		return "Rewind Checkpoint", fmt.Sprintf("Rewind (%s) enter   Mode tab   Cancel esc", mode)
	case modalInfo:
		_, title := m.modalItemsWithTitle()
		if title == "" {
			title = "Details"
		}
		return title, "Scroll ↑/↓   Close enter / esc"
	default:
		return "", ""
	}
}

func fitExactWidth(s string, width int) string {
	if width <= 0 {
		return ""
	}
	w := ansi.StringWidth(s)
	if w > width {
		s = ansi.Truncate(s, width, "…")
		w = ansi.StringWidth(s)
	}
	if w < width {
		s += strings.Repeat(" ", width-w)
	}
	return s
}

type modalRowStyles struct {
	sel    lipgloss.Style
	pref   lipgloss.Style
	prefOK lipgloss.Style
	label  lipgloss.Style
	dim    lipgloss.Style
	header lipgloss.Style
}

func newModalRowStyles(t Theme, selBg, selFg, headerFg lipgloss.TerminalColor) modalRowStyles {
	return modalRowStyles{
		sel:    lipgloss.NewStyle().Background(selBg).Foreground(selFg).Bold(true),
		pref:   lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Accent)),
		prefOK: lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Success)),
		label:  lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text)),
		dim:    lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)),
		header: lipgloss.NewStyle().Foreground(headerFg).Bold(true),
	}
}

func renderModalItemRow(it pickerItem, selected bool, innerW int, t Theme, selBg, selFg lipgloss.TerminalColor) string {
	return renderModalItemRowStyled(it, selected, innerW, t.NoColor, newModalRowStyles(t, selBg, selFg, selBg))
}

func renderModalItemRowStyled(it pickerItem, selected bool, innerW int, noColor bool, rs modalRowStyles) string {
	if innerW <= 0 {
		return ""
	}
	lead := ""
	if noColor {
		if selected {
			lead = ">"
		} else {
			lead = " "
		}
	}
	leadW := ansi.StringWidth(lead)
	availW := max(0, innerW-leadW)

	badge := ""
	if it.Badge != "" && availW > 8 {
		maxBadgeW := min(availW/2, max(0, availW-6))
		badge = ansi.Truncate(it.Badge, maxBadgeW, "…")
	}
	badgeW := ansi.StringWidth(badge)
	gapMin := 0
	if badgeW > 0 {
		gapMin = 1
	}
	leftBudget := max(0, availW-badgeW-gapMin)

	pref := ansi.Truncate(it.Prefix, leftBudget, "")
	prefW := ansi.StringWidth(pref)
	rem := leftBudget - prefW

	lbl := ansi.Truncate(it.Label, rem, "…")
	lblW := ansi.StringWidth(lbl)
	rem -= lblW

	sub := ""
	if it.Sublabel != "" && rem > 3 {
		sub = "  " + ansi.Truncate(it.Sublabel, rem-2, "…")
		rem -= ansi.StringWidth(sub)
	}
	leftW := prefW + lblW + ansi.StringWidth(sub)
	padW := max(0, availW-leftW-badgeW)
	midPad := strings.Repeat(" ", padW)

	if selected {
		if noColor {
			return fitExactWidth(lead+pref+lbl+sub+midPad+badge, innerW)
		}
		return rs.sel.Render(pref + lbl + sub + midPad + badge)
	}
	if noColor {
		return fitExactWidth(lead+pref+lbl+sub+midPad+badge, innerW)
	}

	prefStyle := rs.pref
	if it.PrefixOK {
		prefStyle = rs.prefOK
	}
	return prefStyle.Render(pref) +
		rs.label.Render(lbl) +
		rs.dim.Render(sub+midPad+badge)
}

func (m model) renderModalBox() string {
	t := m.app.Theme
	_, innerW, padX, padY, bodyRows := modalBoxDims(m.width, m.height)

	selBg := lipgloss.Color(t.Palette.Accent)
	selFg := t.selectFg()
	headerFg := lipgloss.Color(t.Palette.Accent)
	if t.NoColor {
		selBg = ""
		headerFg = ""
	}

	title, footer := m.modalTitleAndFooter()

	// Title line: bold left (+ optional dim subtitle for Sessions), dim "esc" right.
	subtitle := ""
	if m.modal == modalSession {
		if m.sessionAllProjects {
			subtitle = " all projects"
		} else if base := filepath.Base(m.app.Root); base != "" && base != "." {
			subtitle = " for " + base
		}
	}
	escTxt := "esc"
	escW := ansi.StringWidth(escTxt)
	var titleLine string
	if innerW <= escW+2 {
		titleLine = fitExactWidth(title, innerW)
		if !t.NoColor {
			titleLine = lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text)).Bold(true).Render(titleLine)
		}
	} else {
		leftBudget := innerW - escW - 1
		titleFit := ansi.Truncate(title, leftBudget, "…")
		remSub := max(0, leftBudget-ansi.StringWidth(titleFit))
		subFit := ""
		if subtitle != "" && remSub > 2 {
			subFit = ansi.Truncate(subtitle, remSub, "…")
		}
		gap := max(1, innerW-ansi.StringWidth(titleFit)-ansi.StringWidth(subFit)-escW)
		if t.NoColor {
			titleLine = titleFit + subFit + strings.Repeat(" ", gap) + escTxt
		} else {
			titleLine = lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text)).Bold(true).Render(titleFit) +
				lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(subFit) +
				strings.Repeat(" ", gap) +
				lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(escTxt)
		}
	}

	fillRow := func(s string, st lipgloss.Style) string {
		exact := fitExactWidth(s, innerW)
		if t.NoColor {
			return exact
		}
		return st.Render(exact)
	}
	blankRow := strings.Repeat(" ", innerW)

	var lines []string
	lines = append(lines, titleLine)
	lines = append(lines, blankRow)

	if m.modal == modalSessionRename {
		info := "Enter a new title for this session"
		lines = append(lines, fillRow(info, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))
		lines = append(lines, blankRow)

		display := "(type session title)"
		fg := lipgloss.Color(t.Palette.Dim)
		if len(m.renameBuf) > 0 {
			display = m.renameBuf + "▏"
			fg = lipgloss.Color(t.Palette.Text)
		}
		lines = append(lines, fillRow("> "+ansi.Truncate(display, max(0, innerW-2), ""), lipgloss.NewStyle().Foreground(fg)))
		lines = append(lines, blankRow)
	} else if m.modal == modalConnectKey {
		prov := m.connectTarget
		envHint := ""
		if p, ok := ai.Presets[prov]; ok && p.EnvVar != "" {
			envHint = " (or set " + p.EnvVar + ")"
		}
		info := fmt.Sprintf("API key saved locally in ~/.config/affer/auth.json%s", envHint)
		lines = append(lines, fillRow(info, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))
		lines = append(lines, blankRow)

		masked := "(paste or type API key)"
		fg := lipgloss.Color(t.Palette.Dim)
		if len(m.connectKeyBuf) > 0 {
			r := []rune(m.connectKeyBuf)
			if len(r) <= 4 {
				masked = strings.Repeat("•", len(r)) + "▏"
			} else {
				masked = strings.Repeat("•", min(24, len(r)-4)) + string(r[len(r)-4:]) + "▏"
			}
			fg = lipgloss.Color(t.Palette.Text)
		}
		lines = append(lines, fillRow("> "+ansi.Truncate(masked, max(0, innerW-2), ""), lipgloss.NewStyle().Foreground(fg)))
		lines = append(lines, blankRow)
	} else {
		// Search input row.
		searchDisplay := "Search"
		searchFg := lipgloss.Color(t.Palette.Dim)
		if m.modalQuery != "" {
			searchDisplay = m.modalQuery + "▏"
			searchFg = lipgloss.Color(t.Palette.Text)
		}
		lines = append(lines, fillRow(ansi.Truncate(searchDisplay, innerW, ""), lipgloss.NewStyle().Foreground(searchFg)))
		lines = append(lines, blankRow)

		items := m.buildModalItems()
		renderedBody := 0
		if len(items) == 0 {
			emptyMsg := "  no matches"
			if m.modal == modalModel && m.modalQuery == "" {
				emptyMsg = "  no connected providers (press ctrl+a or run /connect)"
			}
			lines = append(lines, fillRow(emptyMsg, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))
			renderedBody = 1
		} else {
			// Read-only window calculation anchored to m.modalScroll (never mutates m).
			start := m.modalScroll
			if start < 0 {
				start = 0
			}
			if m.modalIdx < start {
				start = m.modalIdx
				if start > 0 && items[start-1].IsHeader {
					start--
				}
			} else if m.modalIdx >= start+bodyRows {
				start = m.modalIdx - bodyRows + 1
			}
			maxStart := max(0, len(items)-bodyRows)
			if start > maxStart {
				start = maxStart
			}
			end := min(len(items), start+bodyRows)

			rs := newModalRowStyles(t, selBg, selFg, headerFg)
			for i := start; i < end; i++ {
				it := items[i]
				if it.IsHeader {
					lines = append(lines, fillRow(it.Header, rs.header))
				} else {
					lines = append(lines, renderModalItemRowStyled(it, i == m.modalIdx, innerW, t.NoColor, rs))
				}
				renderedBody++
			}
		}
		// Pad body to exact fixed bodyRows so the modal height and position
		// stay 100% anchored while filtering or moving selection.
		for renderedBody < bodyRows {
			lines = append(lines, blankRow)
			renderedBody++
		}
		lines = append(lines, blankRow)
	}

	// Footer hint line.
	lines = append(lines, fillRow(footer, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))

	content := strings.Join(lines, "\n")
	return sharpBoxStyle(t, "", padY, padX).Render(content)
}

type modalBgBaseKey struct {
	baseView  string
	width     int
	height    int
	themeName string
	dimColor  string
	noColor   bool
}

type modalBgMarginKey struct {
	left       int
	rightStart int
}

// modalBgCache memoizes the stripped/dimmed background lines and left/right
// margins for compositeModal so navigating inside an open modal avoids
// re-stripping, re-cutting, and re-dimming unchanged workspace rows on every
// keypress.
type modalBgCache struct {
	baseValid  bool
	baseKey    modalBgBaseKey
	plainLines []string
	dimLines   []string

	marginValid bool
	marginKey   modalBgMarginKey
	leftDim     []string
	rightDim    []string
	leftW       []int
	rightW      []int

	baseBuilds   int
	marginBuilds int
}

// compositeModal renders modalBox centered over a dimmed version of baseView
// so the underlying workspace context remains subtly visible around the card.
// Every output line is strictly clamped to width cells and exact height lines
// so Windows ConPTY / PowerShell 5.1 never wraps or desyncs Bubble Tea diffs.
func compositeModal(baseView, modalBox string, width, height int, t Theme) string {
	return compositeModalCached(nil, baseView, modalBox, width, height, t)
}

func compositeModalCached(cache *modalBgCache, baseView, modalBox string, width, height int, t Theme) string {
	if width <= 0 || height <= 0 {
		return modalBox
	}

	mLines := strings.Split(modalBox, "\n")
	if len(mLines) > height {
		mLines = mLines[:height]
	}
	mH := len(mLines)
	mWidths := make([]int, mH)
	mW := 0
	for i, ml := range mLines {
		w := ansi.StringWidth(ml)
		if w > width {
			mLines[i] = ansi.Truncate(ml, width, "")
			w = ansi.StringWidth(mLines[i])
		}
		mWidths[i] = w
		if w > mW {
			mW = w
		}
	}
	if mW > width {
		mW = width
	}

	top := max(0, (height-mH)/2)
	left := max(0, (width-mW)/2)
	rightStart := left + mW

	if cache == nil {
		var local modalBgCache
		cache = &local
	}

	bKey := modalBgBaseKey{
		baseView:  baseView,
		width:     width,
		height:    height,
		themeName: t.Palette.Name,
		dimColor:  t.Palette.Dim,
		noColor:   t.NoColor,
	}
	if !cache.baseValid || cache.baseKey != bKey {
		bgLines := strings.Split(baseView, "\n")
		plainLines := make([]string, height)
		dimLines := make([]string, height)
		for y := 0; y < height; y++ {
			var raw string
			if y < len(bgLines) {
				raw = bgLines[y]
			}
			plain := ansi.Strip(raw)
			if w := ansi.StringWidth(plain); w < width {
				plain += strings.Repeat(" ", width-w)
			} else if w > width {
				plain = ansi.Truncate(plain, width, "")
			}
			plainLines[y] = plain
			if t.NoColor {
				dimLines[y] = plain
			} else {
				dimLines[y] = t.Dim.Render(plain)
			}
		}
		cache.baseKey = bKey
		cache.baseValid = true
		cache.plainLines = plainLines
		cache.dimLines = dimLines
		cache.marginValid = false
		cache.baseBuilds++
	}

	mKey := modalBgMarginKey{left: left, rightStart: rightStart}
	if !cache.marginValid || cache.marginKey != mKey {
		leftDim := make([]string, height)
		rightDim := make([]string, height)
		leftW := make([]int, height)
		rightW := make([]int, height)
		for y := 0; y < height; y++ {
			plain := cache.plainLines[y]
			leftPart := ansi.Cut(plain, 0, left)
			rightPart := ""
			if rightStart < width {
				rightPart = ansi.Cut(plain, rightStart, width)
			}
			leftW[y] = ansi.StringWidth(leftPart)
			if rightPart != "" {
				rightW[y] = ansi.StringWidth(rightPart)
			}
			if t.NoColor {
				leftDim[y] = leftPart
				rightDim[y] = rightPart
			} else {
				leftDim[y] = t.Dim.Render(leftPart)
				rightDim[y] = t.Dim.Render(rightPart)
			}
		}
		cache.marginKey = mKey
		cache.marginValid = true
		cache.leftDim = leftDim
		cache.rightDim = rightDim
		cache.leftW = leftW
		cache.rightW = rightW
		cache.marginBuilds++
	}

	out := make([]string, height)
	for y := 0; y < height; y++ {
		if y < top || y >= top+mH {
			out[y] = cache.dimLines[y]
			continue
		}
		idx := y - top
		ml := mLines[idx]
		mw := mWidths[idx]
		if mw < mW {
			ml += strings.Repeat(" ", mW-mw)
			mw = mW
		} else if mw > mW {
			ml = ansi.Truncate(ml, mW, "")
			mw = ansi.StringWidth(ml)
		}
		line := cache.leftDim[y] + ml + cache.rightDim[y]
		if cache.leftW[y]+mw+cache.rightW[y] > width && ansi.StringWidth(line) > width {
			line = ansi.Truncate(line, width, "")
		}
		out[y] = line
	}
	return strings.Join(out, "\n")
}

func sessionActivityMs(s SessionInfo) int64 {
	ts := s.RecencyAt
	if s.TimeUpdated > ts {
		ts = s.TimeUpdated
	}
	if s.TimeCreated > ts {
		ts = s.TimeCreated
	}
	return ts
}

func sessionDisplayTitle(s SessionInfo, ts time.Time) string {
	if title := strings.TrimSpace(s.Title); title != "" {
		return title
	}
	for _, cand := range []string{s.FirstUserMessage, s.Preview} {
		collapsed := strings.Join(strings.Fields(strings.TrimSpace(cand)), " ")
		if collapsed != "" {
			return truncate(collapsed, 52)
		}
	}
	if !ts.IsZero() {
		return "New session — " + ts.UTC().Format("2006-01-02T15:04:05Z")
	}
	return "New session"
}
