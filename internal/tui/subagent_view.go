package tui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func (m *model) openSubagentsModal() {
	m.modal = modalSubagents
	m.subagentIdx = 0
	m.subagentScroll = 0
	m.slashDismissed = true
	if m.app != nil && m.app.Subagents != nil {
		// If there are no running subagents right now, show completed/inactive
		// subagents immediately so the user doesn't land on an empty panel.
		if !m.app.Subagents.HasRunning() && m.app.Subagents.Count() > 0 {
			m.subagentShowInactive = true
		} else if m.app.Subagents.HasRunning() {
			m.subagentShowInactive = false
		}
	}
}

func (m model) subagentItems() []SubagentSnapshot {
	if m.app == nil || m.app.Subagents == nil {
		return nil
	}
	return m.app.Subagents.Snapshot(m.subagentShowInactive)
}

func (m *model) clampSubagentIdx(n int) {
	if n <= 0 {
		m.subagentIdx = 0
		return
	}
	if m.subagentIdx < 0 {
		m.subagentIdx = 0
	}
	if m.subagentIdx >= n {
		m.subagentIdx = n - 1
	}
}

func (m *model) scrollSubagentBy(delta int) {
	m.subagentScroll += delta
	if m.subagentScroll < 0 {
		m.subagentScroll = 0
	}
}

func (m model) handleSubagentKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	items := m.subagentItems()
	m.clampSubagentIdx(len(items))

	switch msg.String() {
	case "esc", "ctrl+g":
		m.modal = modalNone
		m.subagentScroll = 0
		m.queueClamp()
		return m, nil
	case "up", "k":
		if len(items) > 0 && m.subagentIdx > 0 {
			m.subagentIdx--
			m.subagentScroll = 0
		}
		return m, nil
	case "down", "j":
		if len(items) > 0 && m.subagentIdx < len(items)-1 {
			m.subagentIdx++
			m.subagentScroll = 0
		}
		return m, nil
	case "ctrl+a":
		m.subagentShowInactive = !m.subagentShowInactive
		nextItems := m.subagentItems()
		m.clampSubagentIdx(len(nextItems))
		m.subagentScroll = 0
		return m, nil
	case "ctrl+d":
		if len(items) > 0 && m.app != nil && m.app.Subagents != nil {
			sel := items[m.subagentIdx]
			if sel.IsActive() {
				m.app.Subagents.Cancel(sel.ID)
			}
		}
		return m, nil
	case "pgup", "ctrl+u", "shift+up":
		m.scrollSubagentBy(m.scrollStep())
		return m, nil
	case "pgdown", "shift+down":
		m.scrollSubagentBy(-m.scrollStep())
		return m, nil
	}
	return m, nil
}

func subagentStatusTitle(status string) string {
	switch status {
	case SubagentRunning:
		return "Running"
	case SubagentFailed:
		return "Failed"
	case SubagentCancelled:
		return "Cancelled"
	default:
		return "Done"
	}
}

func renderSubagentPromptHeader(sel SubagentSnapshot, width int, t Theme) []string {
	barColor := t.Palette.Accent
	switch sel.Status {
	case SubagentDone:
		barColor = t.Palette.Success
	case SubagentFailed:
		barColor = t.Palette.Error
	case SubagentCancelled:
		barColor = t.Palette.Warning
	}
	innerW := max(16, width-4)
	var bodyLines []string
	bodyLines = append(bodyLines, "You are a subagent spawned by another session.")
	if strings.TrimSpace(sel.Model) != "" {
		bodyLines = append(bodyLines, "model: "+sel.Model)
	}
	if prompt := strings.TrimSpace(sel.Prompt); prompt != "" {
		wrapped := strings.Split(ansi.Wrap(prompt, innerW, " \t-"), "\n")
		const maxPromptLines = 6
		if len(wrapped) > maxPromptLines {
			wrapped = append(wrapped[:maxPromptLines-1], "…")
		}
		bodyLines = append(bodyLines, wrapped...)
	}

	bar := "│"
	if !t.NoColor {
		bar = lipgloss.NewStyle().Foreground(lipgloss.Color(barColor)).Bold(true).Render("│")
	}

	out := make([]string, 0, len(bodyLines))
	for i, ln := range bodyLines {
		clipped := ansi.Truncate(ln, innerW, "…")
		if t.NoColor {
			out = append(out, " "+bar+" "+clipped)
			continue
		}
		var styled string
		if i == 1 && strings.HasPrefix(ln, "model: ") {
			styled = t.Dim.Render(clipped)
		} else {
			styled = t.Text.Render(clipped)
		}
		out = append(out, " "+bar+" "+styled)
	}
	return out
}

func (m model) renderSubagentSwitcher(items []SubagentSnapshot, width int, t Theme) string {
	innerW, padX := popupBoxInnerWidth(width)
	textFg := lipgloss.Color(t.Palette.Text)
	dimFg := lipgloss.Color(t.Palette.Dim)
	accentFg := lipgloss.Color(t.Palette.Accent)
	selBg := lipgloss.Color(t.Palette.Accent)
	selFg := lipgloss.Color(t.Palette.SelectFg)
	if t.NoColor {
		textFg, dimFg, accentFg, selBg, selFg = "", "", "", "", ""
	}

	fillRow := func(s string, st lipgloss.Style) string {
		exact := fitExactWidth(s, innerW)
		if t.NoColor {
			return exact
		}
		return st.Render(exact)
	}

	var rows []string
	// Header row: Subagents (left) | esc (right)
	title := "Subagents"
	escTxt := "esc"
	escW := ansi.StringWidth(escTxt)
	if innerW <= escW+2 {
		rows = append(rows, fillRow(title, lipgloss.NewStyle().Foreground(textFg).Bold(true)))
	} else {
		titleFit := ansi.Truncate(title, innerW-escW-1, "…")
		gap := max(1, innerW-ansi.StringWidth(titleFit)-escW)
		if t.NoColor {
			rows = append(rows, fitExactWidth(titleFit+strings.Repeat(" ", gap)+escTxt, innerW))
		} else {
			rows = append(rows,
				lipgloss.NewStyle().Foreground(textFg).Bold(true).Render(titleFit)+
					strings.Repeat(" ", gap)+
					lipgloss.NewStyle().Foreground(dimFg).Render(escTxt))
		}
	}
	rows = append(rows, strings.Repeat(" ", innerW))

	mainModel := ""
	if m.app != nil {
		mainModel = m.app.ModelRef()
	}

	if len(items) == 0 {
		msg := "No subagents dispatched in this session yet."
		if m.app != nil && m.app.Subagents != nil && m.app.Subagents.Count() > 0 && !m.subagentShowInactive {
			msg = "No active subagents — press ctrl+a to show inactive."
		}
		rows = append(rows, fillRow(msg, lipgloss.NewStyle().Foreground(dimFg)))
	} else {
		const maxVisible = 6
		start := 0
		if m.subagentIdx >= maxVisible {
			start = m.subagentIdx - maxVisible + 1
		}
		end := min(len(items), start+maxVisible)
		for i := start; i < end; i++ {
			it := items[i]
			label := strings.TrimSpace(it.Label)
			if label == "" {
				label = "agent"
			}
			left := label
			if it.Description != "" {
				left += ": " + it.Description
			}
			if it.Model != "" && mainModel != "" && !strings.EqualFold(it.Model, mainModel) {
				left += " [" + it.Model + "]"
			}
			status := subagentStatusTitle(it.Status)
			statusW := ansi.StringWidth(status)
			availLeft := max(4, innerW-statusW-2)
			leftFit := ansi.Truncate(left, availLeft, "…")
			gap := max(1, innerW-ansi.StringWidth(leftFit)-statusW)
			line := leftFit + strings.Repeat(" ", gap) + status

			selected := i == m.subagentIdx
			if t.NoColor {
				if selected {
					rows = append(rows, fitExactWidth("> "+line, innerW))
				} else {
					rows = append(rows, fitExactWidth("  "+line, innerW))
				}
				continue
			}
			if selected {
				rowSt := lipgloss.NewStyle().Foreground(selFg).Background(selBg).Bold(true)
				rows = append(rows, rowSt.Render(fitExactWidth(line, innerW)))
			} else {
				statusFg := dimFg
				switch it.Status {
				case SubagentRunning:
					statusFg = accentFg
				case SubagentDone:
					statusFg = lipgloss.Color(t.Palette.Success)
				case SubagentFailed:
					statusFg = lipgloss.Color(t.Palette.Error)
				case SubagentCancelled:
					statusFg = lipgloss.Color(t.Palette.Warning)
				}
				rows = append(rows,
					lipgloss.NewStyle().Foreground(textFg).Render(leftFit)+
						strings.Repeat(" ", gap)+
						lipgloss.NewStyle().Foreground(statusFg).Render(status))
			}
		}
	}

	rows = append(rows, strings.Repeat(" ", innerW))
	inactiveHint := "show inactive ctrl+a"
	if m.subagentShowInactive {
		inactiveHint = "hide inactive ctrl+a"
	}
	footer := fmt.Sprintf("interrupt ctrl+d   %s   ↑/↓ switch   esc back", inactiveHint)
	rows = append(rows, fillRow(footer, lipgloss.NewStyle().Foreground(dimFg)))

	return sharpBoxStyle(t, "", 0, padX).Render(strings.Join(rows, "\n"))
}

func (m model) renderSubagentView() string {
	t := m.app.Theme
	w := max(24, m.width)
	h := max(12, m.height)

	items := m.subagentItems()
	m.clampSubagentIdx(len(items))

	switcher := m.renderSubagentSwitcher(items, w, t)
	switcherLines := strings.Split(switcher, "\n")
	topBudget := max(4, h-len(switcherLines)-1)

	var topLines []string
	if len(items) == 0 {
		msg := "No subagents to inspect."
		if m.app != nil && m.app.Subagents != nil && m.app.Subagents.Count() > 0 && !m.subagentShowInactive {
			msg = "All subagents have finished. Press ctrl+a to inspect inactive subagents."
		}
		topLines = append(topLines, "", "  "+t.Dim.Render(msg))
	} else {
		sel := items[m.subagentIdx]
		headerLines := renderSubagentPromptHeader(sel, w, t)
		topLines = append(topLines, headerLines...)
		topLines = append(topLines, "")

		spin := ""
		if m.app.AnimationsEnabled() {
			spin = spinnerFrames[m.spinner]
		}
		var transcript []string
		if m.app != nil && m.app.Subagents != nil {
			transcript = m.app.Subagents.RenderTranscript(sel.ID, t, w, spin, m.app.IsRawMode(), m.app.IsThinkingHidden())
		}
		if len(transcript) == 0 {
			if sel.IsActive() {
				glyph := "◌"
				if spin != "" && !t.NoColor {
					glyph = spin
				}
				transcript = []string{"  " + t.Accent.Render(glyph) + " " + t.Dim.Render("Subagent working…")}
			} else if sel.Summary != "" {
				transcript = []string{"  " + t.Text.Render(sel.Summary)}
			}
		}

		// Window the transcript inside the remaining top pane budget.
		transBudget := max(1, topBudget-len(topLines))
		if len(transcript) > transBudget {
			maxScroll := len(transcript) - transBudget
			scroll := min(max(0, m.subagentScroll), maxScroll)
			end := len(transcript) - scroll
			start := max(0, end-transBudget)
			transcript = transcript[start:end]
		}
		topLines = append(topLines, transcript...)
	}

	if len(topLines) > topBudget {
		topLines = topLines[:topBudget]
	}
	for len(topLines) < topBudget {
		topLines = append(topLines, "")
	}

	all := make([]string, 0, len(topLines)+1+len(switcherLines))
	all = append(all, topLines...)
	all = append(all, "")
	all = append(all, switcherLines...)
	return strings.Join(all, "\n")
}
