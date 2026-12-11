package tui

import (
	"time"

	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
)

// loopTickMsg wakes the UI loop to check whether a /loop interval fired.
type loopTickMsg struct{}

var loopTickInterval = time.Second

func loopTick() tea.Cmd {
	return tea.Tick(loopTickInterval, func(time.Time) tea.Msg { return loopTickMsg{} })
}

type startupMsg struct {
	prompt string
	picker bool
}

func spinnerTick() tea.Cmd {
	return tea.Tick(75*time.Millisecond, func(time.Time) tea.Msg { return spinnerTickMsg{} })
}

func waitRequest(ch <-chan uiRequest, closed <-chan struct{}) tea.Cmd {
	return func() tea.Msg {
		select {
		case r, ok := <-ch:
			if !ok {
				return nil
			}
			return uiRequestMsg{req: r}
		case <-closed:
			return nil
		}
	}
}

// streamBatchWindow paces rapid text_delta / reasoning_delta bursts to ~120fps
// so fast models do not trigger a full-screen repaint on every SSE token.
var streamBatchWindow = 8 * time.Millisecond

func isStreamDeltaEvent(typ string) bool {
	return typ == "text_delta" || typ == "reasoning_delta"
}

// pumpEvents waits for the next agent event, drains any already-buffered
// follow-up events, and—when streaming text/reasoning deltas—coalesces
// additional deltas arriving within streamBatchWindow (~8ms / ~120fps).
// Non-delta events (tool_start, tool_result, status, complete, error) flush
// immediately with zero timer delay.
func pumpEvents(ch <-chan schema.AgentEvent) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return agentDoneMsg{}
		}
		var batch []schema.AgentEvent
		appendEv := func(e schema.AgentEvent) {
			if len(batch) == 0 {
				batch = make([]schema.AgentEvent, 0, 16)
				batch = append(batch, ev)
			}
			batch = append(batch, e)
		}
		flush := func() tea.Msg {
			if len(batch) == 0 {
				return agentEventMsg(ev)
			}
			return agentEventBatchMsg(batch)
		}

		const maxBatch = 128
		deltaOnly := isStreamDeltaEvent(ev.Type)
		// Non-blocking drain of already-buffered events.
		draining := true
		for draining && len(batch) < maxBatch {
			select {
			case next, ok := <-ch:
				if !ok {
					return flush()
				}
				appendEv(next)
				if !isStreamDeltaEvent(next.Type) {
					deltaOnly = false
				}
			default:
				draining = false
			}
		}
		if !deltaOnly || streamBatchWindow <= 0 || len(batch) >= maxBatch {
			return flush()
		}

		timer := time.NewTimer(streamBatchWindow)
		defer timer.Stop()
		for len(batch) < maxBatch {
			select {
			case next, ok := <-ch:
				if !ok {
					return flush()
				}
				appendEv(next)
				if !isStreamDeltaEvent(next.Type) {
					return flush()
				}
			case <-timer.C:
				return flush()
			}
		}
		return flush()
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
	m.app.VM.Status = schema.PhaseThinking
	m.app.VM.Done = false
	m.app.VM.rev++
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
	m.queueScroll(delta)
	m.rebuildFrame()
}

func (m *model) clampScroll() {
	if m.scrollOffset <= 0 {
		m.scrollOffset = 0
		m.scrollPinned = false
		return
	}
	m.queueClamp()
	m.rebuildFrame()
}

func (m model) maxScroll() int {
	if m.height <= 0 {
		return 0
	}
	if m.frame != nil && m.frame.Stamp == m.currentStamp() {
		return m.frame.MaxScroll
	}
	return m.buildFrame().MaxScroll
}
