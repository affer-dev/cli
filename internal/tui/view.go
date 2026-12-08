package tui

import (
	"context"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/checkpoint"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
)

// agentEventMsg carries one agent event into the Bubble Tea loop; the
// event is applied to the view model on the Update thread (no races).
type agentEventMsg schema.AgentEvent

type agentDoneMsg struct{}

type spinnerTickMsg struct{}

// uiRequestMsg carries a permission/ask prompt into the loop.
type uiRequestMsg struct{ req uiRequest }

type editorDoneMsg struct {
	content string
	err     error
}

type compactDoneMsg struct {
	err error
}

type diffDoneMsg struct {
	report DiffReport
}

// model is the Bubble Tea model wrapping App.
type model struct {
	readClipboard      func(context.Context) (clipboardContent, error)
	clipboardPending   bool
	inputRevision      uint64
	spinnerScheduled   bool
	historySearch      bool
	historyQuery       string
	historyMatch       int
	initialPrompt      string
	showSessionPicker  bool
	app                *App
	evCh               <-chan schema.AgentEvent // active run's event channel, nil if idle
	spinner            int
	width              int
	height             int
	scrollOffset       int // lines scrolled up from bottom (0 = follow latest)
	cursor             int // rune offset inside m.app.Input
	history            []string
	histIdx            int // -1 when not browsing history
	askBuf             string
	runStart           time.Time // current run's start, zero when idle
	confirm            bool      // ctrl+c quit confirmation pending
	confirmAt          time.Time
	escapeAt           time.Time
	inputColumn        int
	verticalInput      bool
	compacting         bool
	customBusy         bool
	scrollTop          int
	scrollPinned       bool
	req                *uiRequestMsg
	renderCache        *RenderCache
	quitting           bool
	slashIdx           int
	slashDismissed     bool
	modal              modalKind
	modalQuery         string
	modalIdx           int
	modalScroll        int
	connectTarget      string
	connectKeyBuf      string
	themeBackup        string
	sessionAllProjects bool
	renameTarget       string
	renameBuf          string
	infoKind           string
	rewindMode         checkpoint.RewindMode
	vimNormal          bool
	vimPending         string
	diffReport         DiffReport
	diffFileIdx        int
	diffScroll         int
	diffHoriz          int
	diffSideTop        int
	diffSingle         bool
	diffShowHelp       bool
	animFrame          int  // monotonically increasing animation frame (spinner ticks)
	introFrame         int  // logo intro progress, 0..introFrames
	introActive        bool // logo intro is playing
}

func newModel(app *App) model {
	if app != nil {
		app.submitAsync = func(text string) {
			app.mu.Lock()
			app.pendingSubmit = text
			app.mu.Unlock()
		}
	}
	return model{
		readClipboard: readClipboard,
		history:       promptHistory(app),
		app:           app,
		width:         defaultWidth,
		height:        defaultHeight,
		histIdx:       -1,
		renderCache:   NewRenderCache(),
		introActive:   app != nil && app.AnimationsEnabled(),
	}
}

func (m model) Init() tea.Cmd {
	cmds := []tea.Cmd{waitRequest(m.app.reqCh), refreshCatalogCmd(m.app), loopTick(), func() tea.Msg {
		return startupMsg{m.initialPrompt, m.showSessionPicker}
	}}
	if m.introActive {
		cmds = append(cmds, introTick())
	}
	return tea.Batch(cmds...)
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case clipboardMsg:
		return m.applyClipboard(msg)
	case customExpandedMsg:
		m.customBusy = false
		m.app.mu.Lock()
		m.app.expanding = false
		m.app.cancel = nil
		m.app.runCtx = nil
		m.app.mu.Unlock()
		if msg.err != nil {
			m.app.Print("command failed: " + msg.err.Error())
			return m, nil
		}
		if msg.sessionID != m.app.SessionID() {
			m.app.Print("custom command finished after the session changed; result was not submitted")
			return m, nil
		}
		if !msg.found {
			m.app.Print("custom command was not found")
			return m, nil
		}
		if strings.TrimSpace(msg.text) != "" {
			return m, m.startPrompt(msg.text, false)
		}
		return m, nil
	case shellDoneMsg:
		m.app.mu.Lock()
		m.app.expanding = false
		m.app.cancel = nil
		m.app.runCtx = nil
		m.app.mu.Unlock()
		m.customBusy = false
		m.app.Print("!" + msg.command + "\n" + msg.result.Output)
		return m, nil
	case startupMsg:
		if msg.picker {
			m.openModal(modalSession)
		}
		if msg.prompt != "" {
			return m, m.startRun(msg.prompt)
		}
		return m, nil
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
		if msg.Height > 0 {
			m.height = msg.Height
		}
		m.clampScroll()
		return m, nil
	case spinnerTickMsg:
		m.spinnerScheduled = false
		if m.evCh == nil && !m.app.IsRunning() {
			return m, nil
		}
		m.spinnerScheduled = true
		m.spinner = (m.spinner + 1) % len(spinnerFrames)
		m.animFrame++
		return m, spinnerTick()
	case introTickMsg:
		if !m.introActive {
			return m, nil
		}
		m.introFrame++
		if m.introFrame >= introFrames {
			m.introActive = false // settle on the static logo; no more ticks
			return m, nil
		}
		return m, introTick()
	case catalogRefreshedMsg:
		return m, nil
	case compactDoneMsg:
		m.compacting = false
		if msg.err != nil {
			m.app.Print("compact failed: " + msg.err.Error())
		} else {
			m.app.Print("context compacted: older turns replaced with a summary")
		}
		m.clampScroll()
		return m, nil
	case diffDoneMsg:
		if len(msg.report.Files) == 0 {
			if m.modal == modalDiff {
				m.modal = modalNone
			}
			m.app.Print(msg.report.FormatSummary())
			m.clampScroll()
			return m, nil
		}
		m.diffReport = msg.report
		if m.diffFileIdx >= len(msg.report.Files) || m.diffFileIdx < 0 {
			m.diffFileIdx = 0
		}
		if m.modal != modalDiff {
			m.diffScroll = 0
			m.diffHoriz = 0
			m.diffSideTop = 0
			m.diffSingle = false
			m.diffShowHelp = false
			m.modal = modalDiff
		} else {
			m.scrollDiffBy(0)
		}
		return m, nil
	case editorDoneMsg:
		if msg.err != nil {
			m.app.Print("editor failed: " + msg.err.Error())
			return m, nil
		}
		trimmed := strings.TrimRight(msg.content, "\r\n")
		m.setInput(trimmed, len([]rune(trimmed)))
		m.app.Print("loaded prompt from external editor")
		return m, nil
	case agentEventMsg:
		m.app.VM.Apply(schema.AgentEvent(msg))
		if msg.Type == "queued_sent" {
			if m.renderCache != nil {
				m.renderCache.entries = map[int]renderCacheEntry{}
				m.renderCache.prefixes = map[int]renderCacheEntry{}
			}
			m.clampScroll()
		}
		return m, pumpEvents(m.evCh)
	case agentDoneMsg:
		m.evCh = nil
		m.runStart = time.Time{}
		m.req = nil // drop any prompt orphaned by an aborted run
		m.clampScroll()
		return m, nil
	case btwMsg:
		if msg.err != nil {
			m.app.Print("btw failed: " + msg.err.Error())
		} else if strings.TrimSpace(msg.text) != "" {
			m.app.Print("btw — " + msg.question + "\n\n" + msg.text)
		} else {
			m.app.Print("btw — no answer")
		}
		m.clampScroll()
		return m, nil
	case loopTickMsg:
		if prompt, ok := m.app.LoopDue(); ok {
			m.app.Print("loop firing: " + previewLine(prompt, 60))
			return m, m.startRun("[loop] " + prompt)
		}
		return m, loopTick()
	case uiRequestMsg:
		if !m.app.IsRunning() {
			// The run already ended (e.g. interrupted while this request sat
			// buffered in reqCh). Answer it so the sender never blocks, but
			// don't surface a dead prompt.
			if msg.req.kind == "permission" {
				msg.req.reply <- uiReply{tier: permissions.TierDeny}
			} else {
				msg.req.reply <- uiReply{abort: true}
			}
			return m, waitRequest(m.app.reqCh)
		}
		m.askBuf = ""
		m.req = &msg
		return m, waitRequest(m.app.reqCh)
	case tea.MouseMsg:
		if m.modal == modalDiff {
			switch msg.Button {
			case tea.MouseButtonWheelUp:
				m.scrollDiffBy(-3)
			case tea.MouseButtonWheelDown:
				m.scrollDiffBy(3)
			}
			return m, nil
		}
		if m.modal != modalNone {
			switch msg.Button {
			case tea.MouseButtonWheelUp:
				m.moveModalIdx(-1)
			case tea.MouseButtonWheelDown:
				m.moveModalIdx(1)
			}
			return m, nil
		}
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			m.scrollBy(3)
		case tea.MouseButtonWheelDown:
			m.scrollBy(-3)
		}
		return m, nil
	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m model) View() string {
	if m.modal == modalDiff {
		return m.renderDiffViewer()
	}
	t := m.app.Theme
	lines, vpH, footStr := m.layoutParts()

	var bodyStr string
	if m.height > 0 {
		if len(lines) > vpH {
			maxOff := len(lines) - vpH
			off := m.scrollOffset
			if off > maxOff {
				off = maxOff
			}
			if off < 0 {
				off = 0
			}
			end := len(lines) - off
			start := end - vpH
			if m.scrollPinned && m.scrollOffset > 0 {
				start = min(m.scrollTop, max(0, len(lines)-vpH))
				end = min(len(lines), start+vpH)
			}
			if start < 0 {
				start = 0
			}
			bodyStr = strings.Join(lines[start:end], "\n")
		} else {
			// When chat history is empty, vertically center the welcome card in the
			// empty viewport; once messages exist, keep transcript top-aligned.
			padLines := vpH - len(lines)
			emptyHistory := m.app.VM == nil || (len(m.app.VM.Messages) == 0 && m.app.VM.Notice == "" && m.app.VM.Error == "")
			topPad := 0
			botPad := padLines
			if emptyHistory && padLines > 1 {
				topPad = padLines / 2
				botPad = padLines - topPad
			}
			bodyStr = strings.Repeat("\n", topPad) + strings.Join(lines, "\n") + strings.Repeat("\n", max(0, botPad))
		}
	} else {
		bodyStr = strings.Join(lines, "\n")
	}

	base := footStr
	if bodyStr != "" {
		base = bodyStr + "\n" + footStr
	}

	if m.modal != modalNone {
		modalBox := m.renderModalBox()
		return compositeModal(base, modalBox, m.width, m.height, t)
	}
	return base
}
