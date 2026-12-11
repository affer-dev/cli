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

type agentEventBatchMsg []schema.AgentEvent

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
	readClipboard        func(context.Context) (clipboardContent, error)
	clipboardPending     bool
	pastedSeq            int
	pastedBlocks         map[string]string
	inputRevision        uint64
	spinnerScheduled     bool
	historySearch        bool
	historyQuery         string
	historyMatch         int
	initialPrompt        string
	showSessionPicker    bool
	app                  *App
	evCh                 <-chan schema.AgentEvent // active run's event channel, nil if idle
	spinner              int
	width                int
	height               int
	scrollOffset         int // lines scrolled up from bottom (0 = follow latest)
	cursor               int // rune offset inside m.app.Input
	history              []string
	histIdx              int // -1 when not browsing history
	askBuf               string
	askCursor            int
	permIdx              int
	permFeedback         string
	runStart             time.Time // current run's start, zero when idle
	confirm              bool      // ctrl+c quit confirmation pending
	confirmAt            time.Time
	escapeAt             time.Time
	inputColumn          int
	verticalInput        bool
	compacting           bool
	customBusy           bool
	scrollTop            int
	scrollPinned         bool
	req                  *uiRequestMsg
	reqWaiting           bool
	renderCache          *RenderCache
	quitting             bool
	slashIdx             int
	slashScroll          int
	slashDismissed       bool
	modal                modalKind
	modalQuery           string
	modalIdx             int
	modalScroll          int
	modalRev             uint64
	modalItemsCache      *modalItemsCache
	modalBgCache         *modalBgCache
	connectTarget        string
	connectKeyBuf        string
	themeBackup          string
	sessionAllProjects   bool
	renameTarget         string
	renameBuf            string
	infoKind             string
	rewindMode           checkpoint.RewindMode
	vimNormal            bool
	vimPending           string
	diffReport           DiffReport
	diffRev              uint64
	diffDocCache         *diffDocCache
	completionCache      *completionCache
	diffFileIdx          int
	diffScroll           int
	diffHoriz            int
	diffSideTop          int
	diffSingle           bool
	diffShowHelp         bool
	subagentIdx          int
	subagentScroll       int
	subagentShowInactive bool
	animFrame            int  // monotonically increasing animation frame (spinner ticks)
	introFrame           int  // logo intro progress, 0..introFrames
	introActive          bool // logo intro is playing
	frame                *FrameSnapshot
	pendingScrollDelta   int
	needsClamp           bool
	metrics              *frameMetrics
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
		readClipboard:   readClipboard,
		history:         promptHistory(app),
		app:             app,
		width:           defaultWidth,
		height:          defaultHeight,
		histIdx:         -1,
		renderCache:     NewRenderCache(),
		diffDocCache:    &diffDocCache{},
		completionCache: &completionCache{},
		modalItemsCache: &modalItemsCache{},
		modalBgCache:    &modalBgCache{},
		introActive:     app != nil && app.AnimationsEnabled(),
		reqWaiting:      app != nil && app.reqCh != nil,
	}
}

func (m *model) armWaitRequest() tea.Cmd {
	if m.reqWaiting || m.req != nil || m.app == nil || m.app.reqCh == nil {
		return nil
	}
	m.reqWaiting = true
	return waitRequest(m.app.reqCh, m.app.closedCh)
}

func dismissUIRequest(req uiRequest) {
	if req.reply == nil {
		return
	}
	var rep uiReply
	if req.kind == "permission" {
		rep = uiReply{tier: permissions.TierDeny}
	} else {
		rep = uiReply{abort: true}
	}
	select {
	case req.reply <- rep:
	default:
	}
}

func (m model) Init() tea.Cmd {
	cmds := []tea.Cmd{waitRequest(m.app.reqCh, m.app.closedCh), refreshCatalogCmd(m.app), loopTick(), func() tea.Msg {
		return startupMsg{m.initialPrompt, m.showSessionPicker}
	}}
	if m.introActive {
		cmds = append(cmds, introTick())
	}
	return tea.Batch(cmds...)
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.updateState(msg)
	if nm, ok := next.(model); ok {
		nm.rebuildFrame()
		return nm, cmd
	}
	return next, cmd
}

func (m model) updateState(msg tea.Msg) (tea.Model, tea.Cmd) {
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
		if m.modal != modalNone {
			m.syncModalScroll()
		}
		m.queueClamp()
		return m, nil
	case spinnerTickMsg:
		m.spinnerScheduled = false
		hasSubRunning := m.app != nil && m.app.Subagents != nil && m.app.Subagents.HasRunning()
		if m.evCh == nil && !m.app.IsRunning() && !hasSubRunning {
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
		m.modalRev++
		return m, nil
	case compactDoneMsg:
		m.compacting = false
		if msg.err != nil {
			m.app.Print("compact failed: " + msg.err.Error())
		} else {
			m.app.Print("context compacted: older turns replaced with a summary")
		}
		m.queueClamp()
		return m, nil
	case diffDoneMsg:
		if len(msg.report.Files) == 0 {
			if m.modal == modalDiff {
				m.modal = modalNone
			}
			m.app.Print(msg.report.FormatSummary())
			m.queueClamp()
			return m, nil
		}
		m.diffReport = msg.report
		m.diffRev++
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
		m.applyAgentEvent(schema.AgentEvent(msg))
		return m, pumpEvents(m.evCh)
	case agentEventBatchMsg:
		for _, ev := range msg {
			m.applyAgentEvent(ev)
		}
		return m, pumpEvents(m.evCh)
	case agentDoneMsg:
		m.evCh = nil
		m.runStart = time.Time{}
		var cmd tea.Cmd
		if m.req != nil {
			dismissUIRequest(m.req.req)
			m.req = nil // drop any prompt orphaned by an aborted run
			m.askBuf = ""
			m.askCursor = 0
			m.askCursor = 0
			cmd = m.armWaitRequest()
		}
		m.queueClamp()
		return m, cmd
	case btwMsg:
		if msg.err != nil {
			m.app.Print("btw failed: " + msg.err.Error())
		} else if strings.TrimSpace(msg.text) != "" {
			m.app.Print("btw — " + msg.question + "\n\n" + msg.text)
		} else {
			m.app.Print("btw — no answer")
		}
		m.queueClamp()
		return m, nil
	case loopTickMsg:
		if prompt, ok := m.app.LoopDue(); ok {
			m.app.Print("loop firing: " + previewLine(prompt, 60))
			return m, tea.Batch(m.startRun("[loop] "+prompt), loopTick())
		}
		return m, loopTick()
	case uiRequestMsg:
		// Receiving a uiRequestMsg consumes the single active waitRequest listener.
		m.reqWaiting = false
		if !m.app.IsRunning() {
			// The run already ended (e.g. interrupted while this request sat
			// buffered in reqCh). Answer it so the sender never blocks, but
			// don't surface a dead prompt.
			dismissUIRequest(msg.req)
			return m, m.armWaitRequest()
		}
		if m.req != nil {
			// Defensive guard: with a single listener this should not happen,
			// but never clobber an active unanswered prompt.
			dismissUIRequest(msg.req)
			return m, nil
		}
		m.askBuf = ""
		m.askCursor = 0
		m.permIdx = 0
		m.permFeedback = ""
		m.req = &msg
		// Keep the listener paused while this prompt is on screen so queued
		// requests remain buffered in reqCh and cannot clobber m.req.
		// handlePromptKey (or agentDoneMsg on abort) re-arms it once cleared.
		return m, nil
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
		if m.modal == modalSubagents {
			switch msg.Button {
			case tea.MouseButtonWheelUp:
				m.scrollSubagentBy(3)
			case tea.MouseButtonWheelDown:
				m.scrollSubagentBy(-3)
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
			m.queueScroll(3)
		case tea.MouseButtonWheelDown:
			m.queueScroll(-3)
		}
		return m, nil
	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m *model) applyAgentEvent(ev schema.AgentEvent) {
	m.app.VM.Apply(ev)
	if ev.Type == "queued_sent" {
		if m.renderCache != nil {
			m.renderCache.entries = map[int]renderCacheEntry{}
			m.renderCache.prefixes = map[int]renderCacheEntry{}
		}
		m.queueClamp()
	}
}

func (m model) View() string {
	if m.frame != nil && m.frame.Stamp == m.currentStamp() {
		return m.frame.Rendered
	}
	return m.buildFrame().Rendered
}
