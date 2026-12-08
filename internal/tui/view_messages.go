package tui

import (
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
)

// loopTickMsg wakes the UI loop to check whether a /loop interval fired.
type loopTickMsg struct{}

func loopTick() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return loopTickMsg{} })
}

type startupMsg struct {
	prompt string
	picker bool
}

func spinnerTick() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg { return spinnerTickMsg{} })
}

func waitRequest(ch <-chan uiRequest) tea.Cmd {
	return func() tea.Msg {
		r, ok := <-ch
		if !ok {
			return nil
		}
		return uiRequestMsg{req: r}
	}
}

// pumpEvents reads one event per command invocation.
func pumpEvents(ch <-chan schema.AgentEvent) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return agentDoneMsg{}
		}
		return agentEventMsg(ev)
	}
}

func compactSessionCmd(app *App) tea.Cmd {
	if app == nil {
		return nil
	}
	run, err := app.prepareCompact()
	return func() tea.Msg {
		if err != nil {
			return compactDoneMsg{err: err}
		}
		return compactDoneMsg{err: run()}
	}
}

func diffCmd(app *App) tea.Cmd {
	if app == nil {
		return nil
	}
	return func() tea.Msg {
		return diffDoneMsg{report: app.CollectDiff()}
	}
}

// startRun submits a prompt and begins pumping events.
func (m *model) startRun(text string) tea.Cmd {
	return m.startPrompt(text, true)
}

func (m *model) startPrompt(text string, resolveFiles bool) tea.Cmd {
	evCh, ok := m.app.submitPrompt(text, resolveFiles)
	if !ok {
		if m.app.Input == "" {
			m.setInput(text, len([]rune(text)))
		}
		return nil
	}
	m.app.VM.Apply(schema.AgentEvent{Type: "user_message", Text: text})
	m.evCh = evCh
	m.runStart = time.Now()
	if !m.spinnerScheduled {
		m.spinnerScheduled = true
		return tea.Batch(pumpEvents(evCh), spinnerTick())
	}
	return pumpEvents(evCh)
}

func (m model) scrollStep() int {
	step := m.height / 2
	if step < 3 {
		step = 3
	}
	return step
}

func (m *model) scrollBy(delta int) {
	maxOff := m.maxScroll()
	if m.scrollPinned && m.scrollOffset > 0 {
		m.scrollOffset = max(0, maxOff-m.scrollTop)
	}
	m.scrollOffset += delta
	m.clampScroll()
	m.scrollPinned = m.scrollOffset > 0
	m.scrollTop = max(0, m.maxScroll()-m.scrollOffset)
}

func (m *model) clampScroll() {
	if m.scrollOffset <= 0 {
		m.scrollOffset = 0
		m.scrollPinned = false
		return
	}
	maxOff := m.maxScroll()
	if m.scrollOffset > maxOff {
		m.scrollOffset = maxOff
	}
	if m.scrollOffset == 0 {
		m.scrollPinned = false
	}
}

func (m model) maxScroll() int {
	if m.height <= 0 {
		return 0
	}
	lines, vpH, _ := m.layoutParts()
	if len(lines) <= vpH {
		return 0
	}
	return len(lines) - vpH
}

func (m model) layoutParts() (bodyLines []string, vpH int, footStr string) {
	t := m.app.Theme
	var topBuf strings.Builder
	// Keep the welcome banner at the top of the scrollable transcript so
	// scrolling up always reaches the header cleanly.
	topBuf.WriteString(m.renderBanner(t))
	spin := ""
	if m.app.AnimationsEnabled() {
		spin = spinnerFrames[m.spinner]
	}
	conv := RenderConversationCached(m.app.VM, t, m.width, spin, m.renderCache, m.app.IsRawMode(), m.app.IsThinkingHidden())
	if conv != "" {
		topBuf.WriteString("\n\n")
		topBuf.WriteString(conv)
	}
	bodyStr := strings.TrimSuffix(topBuf.String(), "\n")
	if bodyStr != "" {
		bodyLines = strings.Split(bodyStr, "\n")
	}

	// Pass 1: measure footer height without scroll notice, then compute exact maxScroll.
	footNoScroll := m.renderFooter(0)
	footLines := strings.Count(footNoScroll, "\n") + 1
	vpH = m.height - footLines
	if vpH < 3 {
		vpH = 3
	}
	maxOff := max(0, len(bodyLines)-vpH)

	// Pass 2: if scrolled and scrollable, include the scroll status line and adjust vpH by 1.
	if m.scrollOffset > 0 && maxOff > 0 {
		footStr = m.renderFooter(maxOff)
		footLines = strings.Count(footStr, "\n") + 1
		vpH = m.height - footLines
		if vpH < 3 {
			vpH = 3
		}
	} else {
		footStr = footNoScroll
	}
	return bodyLines, vpH, footStr
}
