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

func renderNoMatchSlashPopup(width int, t Theme) string {
	if width < 32 {
		width = 32
	}
	innerW := width - 4
	if innerW < 24 {
		innerW = 24
	}
	msg := ansi.Truncate("  No matching commands (press Enter or /help)", innerW, "…")
	if t.NoColor {
		content := "Commands\n" + msg + "\nClose esc"
		return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1).Render(content)
	}
	header := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Accent)).Bold(true).Render("Commands")
	body := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(msg)
	footer := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render("Close esc")
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color(t.Palette.Border)).
		Padding(0, 1).
		Render(header + "\n" + body + "\n" + footer)
}

func (m *model) clampSlashIdx(matches []slashMatch) {
	if len(matches) == 0 {
		m.slashIdx = 0
		return
	}
	if m.slashIdx < 0 {
		m.slashIdx = len(matches) - 1
	}
	if m.slashIdx >= len(matches) {
		m.slashIdx = 0
	}
}

// renderSlashPopup renders the slash-command autocomplete popup in the unified
// model-selector card style (rounded border, elevated surface, blue section
// header, coral/accent selection highlight, and dim shortcut footer).
func renderSlashPopup(matches []slashMatch, selectedIdx int, width int, t Theme) string {
	if len(matches) == 0 {
		return ""
	}
	if width < 32 {
		width = 32
	}
	const maxVisible = 8
	if selectedIdx < 0 {
		selectedIdx = 0
	}
	if selectedIdx >= len(matches) {
		selectedIdx = len(matches) - 1
	}
	start := 0
	if len(matches) > maxVisible {
		if selectedIdx >= maxVisible {
			start = selectedIdx - maxVisible + 1
		}
		if start+maxVisible > len(matches) {
			start = len(matches) - maxVisible
		}
	}
	end := start + maxVisible
	if end > len(matches) {
		end = len(matches)
	}

	// Box spans composer width with 1-cell border + 1-cell horizontal padding on each side.
	innerW := width - 4
	if innerW < 24 {
		innerW = 24
	}
	contentW := innerW - 1 // reserve 1 column for scrollbar when needed
	if contentW < 20 {
		contentW = 20
	}
	cmdCol := 18
	for i := start; i < end; i++ {
		lbl := matches[i].Name
		if matches[i].ArgHint != "" && !matches[i].IsArg {
			lbl += " " + matches[i].ArgHint
		}
		if w := ansi.StringWidth(lbl) + 2; w > cmdCol {
			cmdCol = w
		}
	}
	maxCol := min(32, contentW/2)
	if maxCol < 14 {
		maxCol = 14
	}
	if cmdCol > maxCol {
		cmdCol = maxCol
	}
	if contentW < 42 && cmdCol > 18 {
		cmdCol = 16
	}
	descCol := contentW - cmdCol - 3 // 2-char prefix + 1 space gap
	if descCol < 4 {
		descCol = 4
	}

	selBg := lipgloss.Color(t.Palette.Accent)
	selFg := t.selectFg()
	headerFg := lipgloss.Color(t.Palette.Accent)
	if t.NoColor {
		selBg = ""
		headerFg = ""
	}

	fillRow := func(s string, st lipgloss.Style) string {
		w := ansi.StringWidth(s)
		if w < innerW {
			s += strings.Repeat(" ", innerW-w)
		}
		return st.Render(s)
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
	hdrGap := max(1, innerW-ansi.StringWidth(hdrLeft)-ansi.StringWidth(hdrRight))
	if t.NoColor {
		rows = append(rows, hdrLeft+strings.Repeat(" ", hdrGap)+hdrRight)
	} else {
		rows = append(rows,
			lipgloss.NewStyle().Foreground(headerFg).Bold(true).Render(hdrLeft)+
				strings.Repeat(" ", hdrGap)+
				lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(hdrRight))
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
		desc := ansi.Truncate(descRaw, descCol, "…")

		sbGlyph := " "
		if total > vis {
			rel := i - start
			if rel >= thumbStart && rel < thumbStart+thumbLen {
				sbGlyph = "┃"
			} else {
				sbGlyph = "│"
			}
		}

		if i == selectedIdx {
			line := "● " + namePad + " " + desc
			if w := ansi.StringWidth(line); w < contentW {
				line += strings.Repeat(" ", contentW-w)
			}
			if t.NoColor {
				rows = append(rows, ">"+line+sbGlyph)
			} else {
				st := lipgloss.NewStyle().Background(selBg).Foreground(selFg).Bold(true)
				sb := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(sbGlyph)
				rows = append(rows, st.Render(line)+sb)
			}
		} else {
			leftPart := "  " + namePad + " "
			rightPad := max(0, contentW-ansi.StringWidth(leftPart)-ansi.StringWidth(desc))
			rightPart := desc + strings.Repeat(" ", rightPad)
			if t.NoColor {
				rows = append(rows, " "+leftPart+rightPart+sbGlyph)
			} else {
				rowStr := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text)).Render(leftPart) +
					lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(rightPart+sbGlyph)
				rows = append(rows, rowStr)
			}
		}
	}

	// Footer hint row matching the model selector footer.
	footer := ansi.Truncate("Select enter   Complete tab   Close esc", innerW, "…")
	if t.NoColor {
		rows = append(rows, footer)
	} else {
		rows = append(rows, fillRow(footer, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))
	}

	content := strings.Join(rows, "\n")
	if t.NoColor {
		return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1).Render(content)
	}
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color(t.Palette.Border)).
		Padding(0, 1).
		Render(content)
}

// renderRequestCard renders permission and ask-tool prompts in the unified
// model-selector card theme.
func renderRequestCard(title, section, body, inputLine, footer string, width int, t Theme) string {
	if width < 32 {
		width = 32
	}
	innerW := width - 4
	if innerW < 24 {
		innerW = 24
	}
	headerFg := lipgloss.Color(t.Palette.Accent)
	if t.NoColor {
		headerFg = ""
	}

	fillRow := func(s string, st lipgloss.Style) string {
		w := ansi.StringWidth(s)
		if w < innerW {
			s += strings.Repeat(" ", innerW-w)
		}
		return st.Render(s)
	}

	var lines []string
	escTxt := "esc"
	gap := max(1, innerW-ansi.StringWidth(title)-len(escTxt))
	if t.NoColor {
		lines = append(lines, title+strings.Repeat(" ", gap)+escTxt)
	} else {
		lines = append(lines,
			lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text)).Bold(true).Render(title)+
				strings.Repeat(" ", gap)+
				lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(escTxt))
	}

	if section != "" {
		sec := ansi.Truncate(section, innerW, "…")
		if t.NoColor {
			lines = append(lines, sec)
		} else {
			lines = append(lines, fillRow(sec, lipgloss.NewStyle().Foreground(headerFg).Bold(true)))
		}
	}

	if body != "" {
		for _, bl := range strings.Split(body, "\n") {
			bl = ansi.Truncate(bl, innerW, "…")
			if t.NoColor {
				lines = append(lines, bl)
			} else {
				lines = append(lines, fillRow(bl, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text))))
			}
		}
	}

	if inputLine != "" {
		inClip := ansi.Truncate(inputLine, innerW, "…")
		if t.NoColor {
			lines = append(lines, inClip)
		} else {
			lines = append(lines, fillRow(inClip, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text))))
		}
	}

	if footer != "" {
		footClip := ansi.Truncate(footer, innerW, "…")
		if t.NoColor {
			lines = append(lines, footClip)
		} else {
			lines = append(lines, fillRow(footClip, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))
		}
	}

	content := strings.Join(lines, "\n")
	if t.NoColor {
		return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1).Render(content)
	}
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color(t.Palette.Border)).
		Padding(0, 1).
		Render(content)
}

// --- Modal opening & building ---

func (m *model) openModal(kind modalKind) {
	m.modal = kind
	m.modalQuery = ""
	m.modalIdx = 0
	m.modalScroll = 0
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

func (m model) buildModalItems() []pickerItem {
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
		return items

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
				badge = "local / no key"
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
		return items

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
		return items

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
		return items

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
		return items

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
		return items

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
		return items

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
		return items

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
		return items

	case modalInfo:
		_, allItems := m.app.InspectorItems(m.infoKind)
		if q == "" {
			return allItems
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
		return filtered
	}
	return nil
}

func (m *model) ensureValidModalIdx() {
	items := m.buildModalItems()
	if len(items) == 0 {
		m.modalIdx = 0
		return
	}
	if m.modalIdx >= len(items) {
		m.modalIdx = len(items) - 1
	}
	if m.modalIdx < 0 {
		m.modalIdx = 0
	}
	if !items[m.modalIdx].IsHeader {
		return
	}
	for i := m.modalIdx; i < len(items); i++ {
		if !items[i].IsHeader {
			m.modalIdx = i
			return
		}
	}
	for i := m.modalIdx; i >= 0; i-- {
		if !items[i].IsHeader {
			m.modalIdx = i
			return
		}
	}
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

	// Live preview when browsing themes.
	if m.modal == modalTheme {
		m.app.SetTheme(items[m.modalIdx].ID)
	}
}

func (m model) handleModalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.modal == modalDiff {
		return m.handleDiffKey(msg)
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
			return m, nil
		}
	case "ctrl+f":
		if m.modal == modalModel {
			items := m.buildModalItems()
			if m.modalIdx >= 0 && m.modalIdx < len(items) && !items[m.modalIdx].IsHeader {
				ref := items[m.modalIdx].ID
				fav := m.app.ToggleFavoriteModel(ref)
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
				if chosen := m.app.pickModelForProvider(sel.ID); chosen != "" {
					m.app.SetModel(chosen)
					m.app.Print("switched to local provider " + sel.ID + " (" + chosen + ")")
				}
				m.openModal(modalModel)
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
			m.ensureValidModalIdx()
		}
		return m, nil
	default:
		if ins := sanitizedKeyText(msg, false); ins != "" {
			m.modalQuery += ins
			m.modalIdx = 0
			m.modalScroll = 0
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

func (m *model) modalTitleAndFooter() (title, footer string) {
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
		title, _ := m.app.InspectorItems(m.infoKind)
		if title == "" {
			title = "Details"
		}
		return title, "Scroll ↑/↓   Close enter / esc"
	default:
		return "", ""
	}
}

func (m *model) renderModalBox() string {
	t := m.app.Theme
	boxW := min(68, max(38, m.width-8))
	innerW := boxW - 4 // padding left/right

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
	gap := max(1, innerW-ansi.StringWidth(title)-ansi.StringWidth(subtitle)-len(escTxt))
	var titleLine string
	if t.NoColor {
		titleLine = title + subtitle + strings.Repeat(" ", gap) + escTxt
	} else {
		titleLine = lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text)).Bold(true).Render(title) +
			lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(subtitle) +
			strings.Repeat(" ", gap) +
			lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim)).Render(escTxt)
	}

	fillRow := func(s string, st lipgloss.Style) string {
		w := ansi.StringWidth(s)
		if w < innerW {
			s += strings.Repeat(" ", innerW-w)
		}
		return st.Render(s)
	}

	var lines []string
	lines = append(lines, titleLine)
	lines = append(lines, strings.Repeat(" ", innerW))

	if m.modal == modalSessionRename {
		info := "Enter a new title for this session"
		lines = append(lines, fillRow(ansi.Truncate(info, innerW, "…"), lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))
		lines = append(lines, strings.Repeat(" ", innerW))

		display := "(type session title)"
		fg := lipgloss.Color(t.Palette.Dim)
		if len(m.renameBuf) > 0 {
			display = m.renameBuf + "▏"
			fg = lipgloss.Color(t.Palette.Text)
		}
		lines = append(lines, fillRow("> "+ansi.Truncate(display, innerW-2, ""), lipgloss.NewStyle().Foreground(fg)))
		lines = append(lines, strings.Repeat(" ", innerW))
	} else if m.modal == modalConnectKey {
		prov := m.connectTarget
		envHint := ""
		if p, ok := ai.Presets[prov]; ok && p.EnvVar != "" {
			envHint = " (or set " + p.EnvVar + ")"
		}
		info := fmt.Sprintf("API key saved locally in ~/.config/affer/auth.json%s", envHint)
		info = ansi.Truncate(info, innerW, "…")
		lines = append(lines, fillRow(info, lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))
		lines = append(lines, strings.Repeat(" ", innerW))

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
		lines = append(lines, fillRow("> "+ansi.Truncate(masked, innerW-2, ""), lipgloss.NewStyle().Foreground(fg)))
		lines = append(lines, strings.Repeat(" ", innerW))
	} else {
		// Search input row.
		searchDisplay := "Search"
		searchFg := lipgloss.Color(t.Palette.Dim)
		if m.modalQuery != "" {
			searchDisplay = m.modalQuery + "▏"
			searchFg = lipgloss.Color(t.Palette.Text)
		}
		lines = append(lines, fillRow(ansi.Truncate(searchDisplay, innerW, ""), lipgloss.NewStyle().Foreground(searchFg)))
		lines = append(lines, strings.Repeat(" ", innerW))

		items := m.buildModalItems()
		maxBodyRows := max(6, min(16, m.height-11))
		if len(items) == 0 {
			emptyMsg := "  no matches"
			if m.modal == modalModel && m.modalQuery == "" {
				emptyMsg = "  no connected providers (press ctrl+a or run /connect)"
			}
			lines = append(lines, fillRow(ansi.Truncate(emptyMsg, innerW, "…"), lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))
		} else {
			start := m.modalScroll
			if m.modalIdx < start {
				start = m.modalIdx
			}
			if m.modalIdx >= start+maxBodyRows {
				start = m.modalIdx - maxBodyRows + 1
			}
			// Keep section header visible right above if selected item is first in section.
			if start > 0 && start == m.modalIdx && items[start-1].IsHeader {
				start--
			}
			if start+maxBodyRows > len(items) {
				start = max(0, len(items)-maxBodyRows)
			}
			m.modalScroll = start
			end := min(len(items), start+maxBodyRows)

			for i := start; i < end; i++ {
				it := items[i]
				if it.IsHeader {
					hdr := ansi.Truncate(it.Header, innerW, "…")
					lines = append(lines, fillRow(hdr, lipgloss.NewStyle().Foreground(headerFg).Bold(true)))
					continue
				}

				selected := i == m.modalIdx
				badge := ansi.Truncate(it.Badge, innerW/2, "…")
				badgeW := ansi.StringWidth(badge)
				leftMax := innerW - badgeW
				if badgeW > 0 {
					leftMax -= 2
				}
				leftRaw := it.Prefix + it.Label
				if it.Sublabel != "" {
					leftRaw += "  " + it.Sublabel
				}
				leftTxt := ansi.Truncate(leftRaw, max(4, leftMax), "…")
				midPad := strings.Repeat(" ", max(1, innerW-ansi.StringWidth(leftTxt)-badgeW))

				if selected {
					if t.NoColor {
						lines = append(lines, ">"+leftTxt+midPad+badge)
					} else {
						st := lipgloss.NewStyle().Background(selBg).Foreground(selFg).Bold(true)
						lines = append(lines, st.Render(leftTxt+midPad+badge))
					}
				} else if t.NoColor {
					lines = append(lines, " "+leftTxt+midPad+badge)
				} else {
					prefStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Accent))
					if it.PrefixOK {
						prefStyle = lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Success))
					}
					lblStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Text))
					dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))

					var lblText string
					if it.Sublabel != "" {
						// Render sublabel dimmed.
						availLbl := max(4, leftMax-ansi.StringWidth(it.Prefix))
						lblText = ansi.Truncate(it.Label, availLbl, "…")
						subAvail := max(0, availLbl-ansi.StringWidth(lblText)-1)
						subTxt := ""
						if subAvail > 2 {
							subTxt = " " + ansi.Truncate(it.Sublabel, subAvail, "…")
						}
						row := prefStyle.Render(it.Prefix) +
							lblStyle.Render(lblText) +
							dimStyle.Render(subTxt+midPad+badge)
						lines = append(lines, row)
					} else {
						availLbl := max(4, leftMax-ansi.StringWidth(it.Prefix))
						lblText = ansi.Truncate(it.Label, availLbl, "…")
						row := prefStyle.Render(it.Prefix) +
							lblStyle.Render(lblText) +
							dimStyle.Render(midPad+badge)
						lines = append(lines, row)
					}
				}
			}
		}
		lines = append(lines, strings.Repeat(" ", innerW))
	}

	// Footer hint line.
	lines = append(lines, fillRow(ansi.Truncate(footer, innerW, "…"), lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Dim))))

	content := strings.Join(lines, "\n")
	if t.NoColor {
		return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(1, 1).Render(content)
	}
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color(t.Palette.Border)).
		Padding(1, 1).
		Render(content)
}

// compositeModal renders modalBox centered over a dimmed version of baseView
// so the underlying workspace context remains subtly visible around the card.
func compositeModal(baseView, modalBox string, width, height int, t Theme) string {
	if width <= 0 || height <= 0 {
		return modalBox
	}
	bgLines := strings.Split(baseView, "\n")
	for len(bgLines) < height {
		bgLines = append(bgLines, "")
	}
	if len(bgLines) > height {
		bgLines = bgLines[:height]
	}

	mLines := strings.Split(modalBox, "\n")
	mH := len(mLines)
	mW := 0
	for _, ml := range mLines {
		if w := ansi.StringWidth(ml); w > mW {
			mW = w
		}
	}

	top := max(0, (height-mH)/2)
	left := max(0, (width-mW)/2)
	rightStart := left + mW

	out := make([]string, height)
	for y := 0; y < height; y++ {
		plain := ansi.Strip(bgLines[y])
		if w := ansi.StringWidth(plain); w < width {
			plain += strings.Repeat(" ", width-w)
		} else if w > width {
			plain = ansi.Truncate(plain, width, "")
		}

		if y < top || y >= top+mH {
			if t.NoColor {
				out[y] = plain
			} else {
				out[y] = t.Dim.Render(plain)
			}
			continue
		}

		leftPart := ansi.Cut(plain, 0, left)
		rightPart := ""
		if rightStart < width {
			rightPart = ansi.Cut(plain, rightStart, width)
		}
		ml := mLines[y-top]
		if mw := ansi.StringWidth(ml); mw < mW {
			ml += strings.Repeat(" ", mW-mw)
		}
		if t.NoColor {
			out[y] = leftPart + ml + rightPart
		} else {
			out[y] = t.Dim.Render(leftPart) + ml + t.Dim.Render(rightPart)
		}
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
