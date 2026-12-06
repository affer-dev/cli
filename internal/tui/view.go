package tui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/checkpoint"
	"github.com/affer-dev/affer/internal/commands"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/version"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// appVersion matches the CLI version banner.
const appVersion = version.Version

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

const (
	defaultWidth  = 100
	defaultHeight = 24
)

var userNameOnce sync.Once
var userName string

// currentUserName returns the OS username once (stripping Windows domain prefixes), "" on failure.
func currentUserName() string {
	userNameOnce.Do(func() {
		if u, err := user.Current(); err == nil {
			userName = cleanUserName(u.Username)
		}
	})
	return userName
}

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

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case clipboardMsg:
		return m.applyClipboard(msg)
	case customExpandedMsg:
		m.customBusy = false
		m.app.mu.Lock()
		m.app.expanding = false
		m.app.cancel = nil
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
		return m, pumpEvents(m.evCh)
	case agentDoneMsg:
		m.evCh = nil
		m.runStart = time.Time{}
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
			return m, m.startRun("[loop] "+prompt)
		}
		return m, loopTick()
	case uiRequestMsg:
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

func (m *model) setInput(s string, cursor int) {
	m.inputRevision++
	runes := []rune(s)
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(runes) {
		cursor = len(runes)
	}
	if m.app.Input != s {
		m.slashDismissed = false
		m.slashIdx = 0
	}
	m.verticalInput = false
	m.inputColumn = 0
	m.app.Input = s
	m.cursor = cursor
}

func (m model) executeSlash(text string) (tea.Model, tea.Cmd) {
	return m.executeSlashWithDraft(text, m.app.Input)
}

func (m model) executeSlashWithDraft(text, prevDraft string) (tea.Model, tea.Cmd) {
	p := ParseInput(text)
	if p.Kind != InputSlash {
		if m.app.IsRunning() {
			return m, nil
		}
		if p.Kind == InputShell {
			return m, m.startShell(p.Text)
		}
		return m, m.startRun(p.Text)
	}
	if cmd, ok := commands.Find(m.app.Custom, p.Name); ok && !IsBuiltin(p.Name) {
		if m.customBusy || m.app.IsRunning() || m.compacting {
			m.app.Print("session is busy")
			return m, nil
		}
		m.customBusy = true
		sid := m.app.SessionID()
		ctx, cancel := context.WithCancel(context.Background())
		m.app.mu.Lock()
		m.app.expanding = true
		m.app.cancel = cancel
		m.app.mu.Unlock()
		return m, func() tea.Msg {
			defer cancel()
			out, err := m.app.expandCustomCommand(ctx, cmd, p.Args)
			return customExpandedMsg{text: out, found: true, sessionID: sid, err: err}
		}
	}
	if (m.compacting || m.customBusy) && p.Name != "exit" && p.Name != "quit" && p.Name != "help" {
		m.app.Print("session is busy")
		if m.app.Input == "" {
			m.setInput(text, len([]rune(text)))
		}
		return m, nil
	}
	if p.Name == "compact" && !m.app.IsRunning() {
		if m.compacting {
			return m, nil
		}
		m.compacting = true
		m.app.Print("compacting session context…")
		m.clampScroll()
		return m, compactSessionCmd(m.app)
	}
	if p.Name == "diff" {
		m.clampScroll()
		return m, diffCmd(m.app)
	}

	m.app.mu.Lock()
	prevSession := m.app.sessionID
	m.app.exitReq = false
	m.app.pendingSubmit = ""
	m.app.pendingModal = ""
	m.app.pendingEditor = false
	m.app.pendingBtw = ""
	m.app.mu.Unlock()

	Dispatch(p, m.app)

	m.app.mu.Lock()
	sessionChanged := m.app.sessionID != prevSession
	exiting := m.app.exitReq
	queued := m.app.pendingSubmit
	modalReq := m.app.pendingModal
	editorReq := m.app.pendingEditor
	btwReq := m.app.pendingBtw
	m.app.pendingSubmit = ""
	m.app.pendingModal = ""
	m.app.pendingEditor = false
	m.app.pendingBtw = ""
	m.app.mu.Unlock()
	if sessionChanged {
		m.renderCache = NewRenderCache()
		m.scrollOffset = 0
		m.scrollPinned = false
	}

	if exiting {
		m.quitting = true
		return m, tea.Quit
	}
	if editorReq {
		seed := strings.TrimSpace(p.Args)
		if seed == "" && strings.TrimSpace(prevDraft) != "" && ParseInput(prevDraft).Name != "editor" {
			seed = prevDraft
		}
		return m, openExternalEditorCmd(seed)
	}
	if !m.app.VimMode() {
		m.vimNormal = false
		m.vimPending = ""
	}
	switch {
	case modalReq == "model":
		m.openModal(modalModel)
		return m, refreshCatalogCmd(m.app)
	case modalReq == "connect":
		m.openModal(modalConnect)
		return m, nil
	case modalReq == "theme":
		m.openModal(modalTheme)
		return m, nil
	case modalReq == "session":
		m.openModal(modalSession)
		return m, nil
	case modalReq == "commands":
		m.openModal(modalCommands)
		return m, nil
	case modalReq == "help":
		m.openModal(modalHelp)
		return m, nil
	case modalReq == "doctor":
		m.openModal(modalDoctor)
		return m, nil
	case modalReq == "permissions":
		m.openModal(modalPermissions)
		return m, nil
	case modalReq == "rewind":
		m.openModal(modalRewind)
		return m, nil
	case strings.HasPrefix(modalReq, "info:"):
		m.infoKind = strings.TrimPrefix(modalReq, "info:")
		m.openModal(modalInfo)
		return m, nil
	}
	if btwReq != "" {
		m.app.Print("btw — answering side question…")
		return m, btwCmd(m.app, btwReq)
	}
	if queued != "" {
		if m.app.IsRunning() {
			if qi, err := m.app.EnqueuePrompt(queued); err == nil && qi != nil {
				m.app.Print(fmt.Sprintf("queued prompt %s (rev=%d)", qi.ID, qi.Revision))
			} else {
				m.app.Print("response still running — press Esc or Ctrl+C to interrupt")
			}
			return m, nil
		}
		return m, m.startRun(queued)
	}
	m.clampScroll()
	return m, nil
}

func (m *model) queueCurrentInput() {
	raw := strings.TrimSpace(m.app.Input)
	if raw == "" {
		return
	}
	p := ParseInput(raw)
	if p.Kind == InputShell {
		m.app.Print("direct shell commands cannot be queued")
		return
	}
	if p.Kind != InputSlash {
		qi, err := m.app.EnqueuePrompt(p.Text)
		if err != nil {
			m.app.Print("queue failed: " + err.Error())
			return
		}
		m.setInput("", 0)
		m.histIdx = -1
		m.app.Print(fmt.Sprintf("queued prompt %s (%d pending)", previewLine(p.Text, 48), max(1, m.app.QueuedCount())))
		_ = qi
		return
	}
	spec, ok := FindCommandSpec(m.app, p.Name)
	if _, custom := commands.Find(m.app.Custom, p.Name); custom && !IsBuiltin(p.Name) {
		if _, err := m.app.EnqueuePrompt(raw); err != nil {
			m.app.Print("queue failed: " + err.Error())
			return
		}
		m.addHistory(raw)
		m.setInput("", 0)
		m.histIdx = -1
		return
	}
	if ok && !spec.Queueable {
		m.app.Print(fmt.Sprintf("cannot queue /%s while response is running", spec.Name))
		return
	}
	if !ok {
		m.app.Print("unknown command: /" + p.Name)
		return
	}
	m.setInput("", 0)
	m.histIdx = -1
	Dispatch(p, m.app)
}

func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if msg.String() != "up" && msg.String() != "down" {
		m.verticalInput = false
	}
	if msg.String() != "esc" {
		m.escapeAt = time.Time{}
	}
	if m.historySearch {
		return m.handleHistorySearchKey(msg)
	}
	if msg.String() != "ctrl+c" {
		m.confirm = false
	}
	if m.modal != modalNone {
		return m.handleModalKey(msg)
	}
	if m.req != nil {
		return m.handlePromptKey(msg)
	}
	if m.app.VimMode() && m.vimNormal {
		return m.handleVimNormalKey(msg)
	}
	matches := m.completionMatches()
	switch msg.String() {
	case "ctrl+c":
		if m.app.IsRunning() {
			m.app.Interrupt()
			m.app.Print("interrupting…")
			return m, nil
		}
		if m.app.Input != "" {
			m.addHistory(m.app.Input)
			m.setInput("", 0)
			m.confirm = false
			return m, nil
		}
		if m.confirm && time.Since(m.confirmAt) <= 2*time.Second {
			m.quitting = true
			return m, tea.Quit
		}
		m.confirm = true
		m.confirmAt = time.Now()
		return m, nil
	case "ctrl+d":
		if m.app.IsRunning() {
			m.app.Interrupt()
			return m, nil
		}
		if m.app.Input != "" {
			runes := []rune(m.app.Input)
			if m.cursor < len(runes) {
				m.setInput(string(append(runes[:m.cursor], runes[m.cursor+1:]...)), m.cursor)
			}
			return m, nil
		}
		m.quitting = true
		return m, tea.Quit
	case "ctrl+v", "alt+v":
		cmd := m.pasteClipboard()
		return m, cmd
	case "ctrl+f":
		// Attach a file: drop an @ token at the cursor and let the existing
		// path completer take over (SPEC: Ctrl+F or @path attaches files).
		runes := []rune(m.app.Input)
		cursor := m.cursor
		if cursor > len(runes) {
			cursor = len(runes)
		}
		m.setInput(string(runes[:cursor])+"@"+string(runes[cursor:]), cursor+1)
		return m, nil
	case "esc":
		if m.app.IsRunning() {
			m.app.Interrupt()
			return m, nil
		}
		if len(matches) > 0 {
			m.slashDismissed = true
			return m, nil
		}
		if m.app.VimMode() {
			m.vimNormal = true
			m.vimPending = ""
			if m.cursor > 0 && m.cursor == len([]rune(m.app.Input)) {
				m.cursor--
			}
			return m, nil
		}
		if m.app.Input == "" {
			if !m.escapeAt.IsZero() && time.Since(m.escapeAt) <= time.Second {
				for i := len(m.app.VM.Messages) - 1; i >= 0; i-- {
					if entry := m.app.VM.Messages[i]; entry.Role == schema.RoleUser {
						m.setInput(entry.Text, len([]rune(entry.Text)))
						break
					}
				}
				m.escapeAt = time.Time{}
			} else {
				m.escapeAt = time.Now()
			}
		}
		m.scrollOffset = 0
		m.scrollPinned = false
		return m, nil
	case "ctrl+p", "ctrl+k":
		m.openModal(modalCommands)
		return m, nil
	case "f2", "alt+m":
		m.openModal(modalModel)
		return m, refreshCatalogCmd(m.app)
	case "ctrl+t":
		m.openModal(modalTheme)
		return m, nil
	case "shift+tab":
		next := m.app.CyclePermMode()
		m.app.Print("permission mode: " + ModeLabel(next))
		return m, nil
	case "ctrl+o":
		vm := m.app.VM
		hasCollapsible := false
		expand := false
		for _, mm := range vm.Messages {
			if mm.Thinking != nil {
				hasCollapsible = true
				if !mm.Thinking.Expanded {
					expand = true
				}
			}
			for _, r := range mm.ToolRows {
				hasCollapsible = true
				if !r.Expanded {
					expand = true
				}
			}
		}
		if hasCollapsible {
			for _, mm := range vm.Messages {
				if mm.Thinking != nil {
					mm.Thinking.Expanded = expand
				}
				for _, r := range mm.ToolRows {
					r.Expanded = expand
				}
			}
		}
		m.clampScroll()
		return m, nil
	case "pgup", "ctrl+u", "shift+up":
		m.scrollBy(m.scrollStep())
		return m, nil
	case "pgdown", "shift+down":
		m.scrollBy(-m.scrollStep())
		return m, nil
	case "up":
		if len(matches) > 0 {
			m.slashIdx--
			m.clampSlashIdx(matches)
			return m, nil
		}
		if m.app.Input != "" && m.histIdx < 0 && m.moveInputVertical(-1) {
			return m, nil
		}
		if len(m.history) == 0 || (m.app.Input != "" && m.histIdx < 0) {
			return m, nil
		}
		if m.histIdx < 0 {
			m.histIdx = len(m.history) - 1
		} else if m.histIdx > 0 {
			m.histIdx--
		}
		entry := m.history[m.histIdx]
		m.setInput(entry, len([]rune(entry)))
		return m, nil
	case "down":
		if len(matches) > 0 {
			m.slashIdx++
			m.clampSlashIdx(matches)
			return m, nil
		}
		if m.app.Input != "" && m.histIdx < 0 && m.moveInputVertical(1) {
			return m, nil
		}
		if m.histIdx < 0 {
			return m, nil
		}
		if m.histIdx < len(m.history)-1 {
			m.histIdx++
			entry := m.history[m.histIdx]
			m.setInput(entry, len([]rune(entry)))
		} else {
			m.histIdx = -1
			m.setInput("", 0)
		}
		return m, nil
	case "left":
		if m.cursor > 0 {
			m.cursor = stepInputCursor(m.app.Input, m.cursor, -1)
		}
		return m, nil
	case "ctrl+r":
		m.historySearch = true
		m.historyQuery = ""
		m.historyMatch = len(m.history) - 1
		return m, nil
	case "right":
		if m.cursor < len([]rune(m.app.Input)) {
			m.cursor = stepInputCursor(m.app.Input, m.cursor, 1)
		}
		return m, nil
	case "home":
		rows := inputRows(m.app.Input, max(4, max(24, m.width)-7))
		m.cursor = rows[cursorInputRow(rows, m.cursor)].start
		return m, nil
	case "ctrl+a":
		m.cursor = 0
		return m, nil
	case "end":
		rows := inputRows(m.app.Input, max(4, max(24, m.width)-7))
		m.cursor = rows[cursorInputRow(rows, m.cursor)].end
		return m, nil
	case "ctrl+e":
		m.cursor = len([]rune(m.app.Input))
		return m, nil
	case "tab":
		if len(matches) > 0 {
			m.clampSlashIdx(matches)
			sel := matches[m.slashIdx]
			if sel.IsFile {
				m.acceptFileMatch(sel)
				return m, nil
			}
			if sel.IsArg && sel.Fill != "" {
				m.setInput(sel.Fill, len([]rune(sel.Fill)))
				m.slashDismissed = true
				return m, nil
			}
			next := sel.Name + " "
			name := strings.TrimPrefix(sel.Name, "/")
			keepOpen := false
			if sp, ok := FindCommandSpec(m.app, name); ok && sp.CompleteArg != nil {
				keepOpen = true
			}
			m.setInput(next, len([]rune(next)))
			m.slashDismissed = !keepOpen
			return m, nil
		}
		if m.app.IsRunning() && strings.TrimSpace(m.app.Input) != "" {
			m.queueCurrentInput()
		}
		return m, nil
	case "shift+enter", "alt+enter":
		runes := []rune(m.app.Input)
		if m.cursor > len(runes) {
			m.cursor = len(runes)
		}
		updated := string(runes[:m.cursor]) + "\n" + string(runes[m.cursor:])
		m.setInput(updated, m.cursor+1)
		return m, nil
	case "enter":
		m.confirm = false
		if len(matches) > 0 {
			m.clampSlashIdx(matches)
			sel := matches[m.slashIdx]
			if sel.IsFile {
				m.acceptFileMatch(sel)
				return m, nil
			}
			if sel.IsArg && sel.Fill != "" {
				m.setInput("", 0)
				m.histIdx = -1
				m.addHistory(sel.Fill)
				m.scrollOffset = 0
				return m.executeSlashWithDraft(sel.Fill, "")
			}
			name := strings.TrimPrefix(sel.Name, "/")
			if commandNeedsArg(name) {
				next := sel.Name + " "
				keepOpen := false
				if sp, ok := FindCommandSpec(m.app, name); ok && sp.CompleteArg != nil {
					keepOpen = true
				}
				m.setInput(next, len([]rune(next)))
				m.slashDismissed = !keepOpen
				return m, nil
			}
			prevDraft := m.app.Input
			m.setInput("", 0)
			m.histIdx = -1
			m.addHistory(sel.Name)
			m.scrollOffset = 0
			return m.executeSlashWithDraft(sel.Name, prevDraft)
		}
		text := m.app.Input
		if strings.TrimSpace(text) == "" {
			m.setInput("", 0)
			m.histIdx = -1
			return m, nil
		}
		// Block sending another chat message while a response is still running,
		// preserving any draft text typed in the composer.
		if p := ParseInput(text); p.Kind != InputSlash && (m.app.IsRunning() || m.compacting || m.customBusy) {
			return m, nil
		}
		m.setInput("", 0)
		m.histIdx = -1
		m.addHistory(text)
		m.scrollOffset = 0
		return m.executeSlashWithDraft(text, text)
	case "backspace":
		runes := []rune(m.app.Input)
		if m.cursor > len(runes) {
			m.cursor = len(runes)
		}
		if m.cursor > 0 {
			previous := stepInputCursor(m.app.Input, m.cursor, -1)
			updated := string(runes[:previous]) + string(runes[m.cursor:])
			m.setInput(updated, previous)
		}
		return m, nil
	case "delete":
		runes := []rune(m.app.Input)
		if m.cursor < len(runes) {
			updated := string(runes[:m.cursor]) + string(runes[stepInputCursor(m.app.Input, m.cursor, 1):])
			m.setInput(updated, m.cursor)
		}
		return m, nil
	default:
		if ins := sanitizedKeyText(msg, true); ins != "" {
			m.histIdx = -1
			runes := []rune(m.app.Input)
			if m.cursor > len(runes) {
				m.cursor = len(runes)
			}
			insRunes := []rune(ins)
			updated := string(runes[:m.cursor]) + ins + string(runes[m.cursor:])
			m.setInput(updated, m.cursor+len(insRunes))
		}
		return m, nil
	}
}

func (m model) handlePromptKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	req := m.req
	switch req.req.kind {
	case "permission":
		switch msg.String() {
		case "y", "Y":
			m.req = nil
			req.req.reply <- uiReply{tier: permissions.TierAllowOnce}
		case "a", "A":
			m.req = nil
			req.req.reply <- uiReply{tier: permissions.TierAllowSession}
		case "n", "N", "esc", "ctrl+c":
			m.req = nil
			req.req.reply <- uiReply{tier: permissions.TierDeny}
		default:
			return m, nil
		}
	case "ask":
		switch msg.String() {
		case "esc", "ctrl+c":
			m.req = nil
			m.askBuf = ""
			req.req.reply <- uiReply{abort: true}
		case "enter":
			ans := strings.TrimSpace(m.askBuf)
			m.req = nil
			m.askBuf = ""
			req.req.reply <- uiReply{answer: ans}
		case "backspace":
			if r := []rune(m.askBuf); len(r) > 0 {
				m.askBuf = string(r[:len(r)-1])
			}
		default:
			if ins := sanitizedKeyText(msg, false); ins != "" {
				m.askBuf += ins
			}
		}
	}
	return m, nil
}

func (m model) renderFooter(maxScrollOff int) string {
	t := m.app.Theme
	running := m.app.IsRunning()
	focused := m.modal == modalNone && m.req == nil

	// Lead with one blank breathing line above footer controls.
	footParts := []string{""}
	animate := m.app.AnimationsEnabled()
	if s := RenderStatusAnimated(m.app.VM, t, m.elapsed(), m.animFrame, animate); s != "" {
		footParts = append(footParts, s)
	}
	if m.req != nil {
		footParts = append(footParts, m.renderRequestPrompt())
	}
	if m.confirm && !running {
		footParts = append(footParts, t.Error.Render("press Ctrl+C again to quit"))
	}
	if m.scrollOffset > 0 && maxScrollOff > 0 {
		clamped := min(m.scrollOffset, maxScrollOff)
		if m.scrollPinned {
			clamped = max(0, maxScrollOff-m.scrollTop)
		}
		footParts = append(footParts, t.Dim.Render(fmt.Sprintf("↑ scrolled %d / %d lines (pgdn/esc to return)", clamped, maxScrollOff)))
	}
	if matches := m.completionMatches(); len(matches) > 0 {
		m.clampSlashIdx(matches)
		footParts = append(footParts, renderSlashPopup(matches, m.slashIdx, m.width, t))
		if running {
			footParts = append(footParts, RenderRunningHintAnimated(t, m.width, m.app.QueuedCount(), m.animFrame, animate))
		}
	} else if m.hasNoSlashMatchPopup() {
		footParts = append(footParts, renderNoMatchSlashPopup(m.width, t))
		if running {
			footParts = append(footParts, RenderRunningHintAnimated(t, m.width, m.app.QueuedCount(), m.animFrame, animate))
		}
	} else if running {
		footParts = append(footParts, RenderRunningHintAnimated(t, m.width, m.app.QueuedCount(), m.animFrame, animate))
		// Keep one blank gap between streaming hint and combined status/composer block.
		footParts = append(footParts, "")
	}

	curProv, _ := ai.ParseModelRef(m.app.ModelRef())
	hasAuth := m.app.HasProviderAuth(curProv)
	vimTag := ""
	if m.app.VimMode() {
		if m.vimNormal {
			vimTag = "NORMAL"
		} else {
			vimTag = "INSERT"
		}
	}
	if m.historySearch {
		match := "(no match)"
		if m.historyMatch >= 0 && m.historyMatch < len(m.history) {
			match = m.history[m.historyMatch]
		}
		footParts = append(footParts, t.Dim.Render(ansi.Truncate("history search: "+m.historyQuery+" → "+match, max(20, m.width), "…")))
	}

	used, limit, cost := m.app.ContextUsage()
	meter := fmt.Sprintf("context %d tokens · $%.4f", used, cost)
	if limit > 0 {
		meter = fmt.Sprintf("context %d/%d (%.0f%%) · $%.4f", used, limit, float64(used)*100/float64(limit), cost)
	}
	if m.app.PricingUnknown() {
		meter = strings.ReplaceAll(meter, fmt.Sprintf("$%.4f", cost), fmt.Sprintf("known $%.4f (partial; rates unknown)", cost))
	}

	pulse := -1.0
	if animate && running {
		pulse = breathe(m.animFrame, 16)
	}
	footParts = append(footParts, renderComposerAnimated(m.app.Input, m.cursor, t, m.width, m.app.ModelRef(), m.app.PermMode(), hasAuth, running, focused, vimTag, meter, pulse))
	return strings.Join(footParts, "\n")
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

func (m model) hasNoSlashMatchPopup() bool {
	return m.modal == modalNone && m.req == nil && !m.slashDismissed &&
		len(m.app.Input) > 1 && strings.HasPrefix(m.app.Input, "/") &&
		!strings.ContainsAny(m.app.Input, " \t\n")
}

func (m model) elapsed() time.Duration {
	if m.runStart.IsZero() {
		return 0
	}
	return time.Since(m.runStart)
}

// renderBanner assembles the welcome banner info from app state.
func (m model) renderBanner(t Theme) string {
	in := BannerInfo{
		AppName: "affer",
		Version: appVersion,
		User:    currentUserName(),
		Model:   m.app.ModelRef(),
		Cwd:     m.app.Root,
	}
	if ag, ok := m.app.Cfg.Agents["main"]; ok {
		in.Effort = ag.ReasoningEffort
	}
	return RenderBannerAnimated(in, t, m.width, introPhase(m.introFrame, m.introActive))
}

func (m model) renderRequestPrompt() string {
	t := m.app.Theme
	r := m.req.req
	switch r.kind {
	case "permission":
		body := fmt.Sprintf("Allow %s? — %s", r.call.Tool, r.preview)
		lines := strings.Split(ansi.Wrap(body, max(12, m.width-8), " \t-"), "\n")
		if budget := max(2, m.height-12); len(lines) > budget {
			body = strings.Join(lines[:budget-1], "\n") + "\n[... preview shortened to fit; inspect the source for full details]"
		} else {
			body = strings.Join(lines, "\n")
		}
		allowLabel := "Allow once y   Always allow a   Deny n / esc"
		if r.call.Tool == "bash" {
			allowLabel = "Allow once y   Allow this command for session a   Deny n / esc"
		}
		return renderRequestCard(
			"Permission required",
			r.call.Tool,
			body,
			"",
			allowLabel,
			m.width,
			t,
		)
	case "ask":
		q := r.question
		opts := strings.Join(q.Options, " / ")
		body := q.Question
		if opts != "" {
			body += " (" + opts + ")"
		}
		header := q.Header
		if header == "" {
			header = "Question"
		}
		return renderRequestCard(
			"Input requested",
			header,
			body,
			"> "+m.askBuf+"▏",
			"Submit enter   Cancel esc",
			m.width,
			t,
		)
	}
	return ""
}

var _ = lipgloss.NewStyle

func (m model) handleVimNormalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	runes := []rune(m.app.Input)
	switch key {
	case "ctrl+c", "ctrl+d", "ctrl+p", "ctrl+k", "f2", "alt+m", "ctrl+t", "shift+tab", "ctrl+o", "pgup", "pgdown", "enter":
		// Delegate global shortcuts and enter submission to standard handler.
		m.vimPending = ""
		m.vimNormal = false
		next, cmd := m.handleKey(msg)
		if key == "enter" && m.app.IsRunning() && ParseInput(m.app.Input).Kind != InputSlash {
			nm := next.(model)
			nm.vimNormal = true
			return nm, cmd
		}
		if key != "enter" && key != "ctrl+p" && key != "ctrl+k" && key != "f2" && key != "alt+m" && key != "ctrl+t" {
			nm := next.(model)
			nm.vimNormal = true
			return nm, cmd
		}
		return next, cmd
	case "esc":
		m.vimPending = ""
		if m.app.IsRunning() {
			m.app.Interrupt()
			return m, nil
		}
		m.scrollOffset = 0
		return m, nil
	case "i":
		m.vimNormal = false
		m.vimPending = ""
		return m, nil
	case "I":
		m.cursor = 0
		m.vimNormal = false
		m.vimPending = ""
		return m, nil
	case "a":
		if m.cursor < len(runes) {
			m.cursor++
		}
		m.vimNormal = false
		m.vimPending = ""
		return m, nil
	case "A":
		m.cursor = len(runes)
		m.vimNormal = false
		m.vimPending = ""
		return m, nil
	case "h", "left":
		m.vimPending = ""
		if m.cursor > 0 {
			m.cursor--
		}
		return m, nil
	case "l", "right":
		m.vimPending = ""
		if m.cursor < len(runes) {
			m.cursor++
		}
		return m, nil
	case "0", "^":
		m.vimPending = ""
		m.cursor = 0
		return m, nil
	case "$":
		m.vimPending = ""
		m.cursor = len(runes)
		return m, nil
	case "w":
		m.vimPending = ""
		i := m.cursor
		for i < len(runes) && !unicode.IsSpace(runes[i]) {
			i++
		}
		for i < len(runes) && unicode.IsSpace(runes[i]) {
			i++
		}
		m.cursor = i
		return m, nil
	case "b":
		m.vimPending = ""
		i := m.cursor
		if i > 0 {
			i--
		}
		for i > 0 && unicode.IsSpace(runes[i]) {
			i--
		}
		for i > 0 && !unicode.IsSpace(runes[i-1]) {
			i--
		}
		m.cursor = i
		return m, nil
	case "x":
		m.vimPending = ""
		if m.cursor < len(runes) {
			updated := string(runes[:m.cursor]) + string(runes[m.cursor+1:])
			m.setInput(updated, m.cursor)
		}
		return m, nil
	case "d":
		if m.vimPending == "d" {
			m.vimPending = ""
			m.setInput("", 0)
			return m, nil
		}
		m.vimPending = "d"
		return m, nil
	case "c":
		if m.vimPending == "c" {
			m.vimPending = ""
			m.setInput("", 0)
			m.vimNormal = false
			return m, nil
		}
		m.vimPending = "c"
		return m, nil
	case "k", "up":
		m.vimPending = ""
		if len(m.history) > 0 {
			if m.histIdx < 0 {
				m.histIdx = len(m.history) - 1
			} else if m.histIdx > 0 {
				m.histIdx--
			}
			entry := m.history[m.histIdx]
			m.setInput(entry, len([]rune(entry)))
		}
		return m, nil
	case "j", "down":
		m.vimPending = ""
		if m.histIdx >= 0 {
			if m.histIdx < len(m.history)-1 {
				m.histIdx++
				entry := m.history[m.histIdx]
				m.setInput(entry, len([]rune(entry)))
			} else {
				m.histIdx = -1
				m.setInput("", 0)
			}
		}
		return m, nil
	default:
		m.vimPending = ""
		return m, nil
	}
}

func openExternalEditorCmd(initial string) tea.Cmd {
	editor := strings.TrimSpace(os.Getenv("VISUAL"))
	if editor == "" {
		editor = strings.TrimSpace(os.Getenv("EDITOR"))
	}
	if editor == "" {
		if runtime.GOOS == "windows" {
			editor = "notepad"
		} else if _, err := exec.LookPath("nano"); err == nil {
			editor = "nano"
		} else {
			editor = "vi"
		}
	}
	f, err := os.CreateTemp("", "affer-prompt-*.md")
	if err != nil {
		return func() tea.Msg { return editorDoneMsg{err: err} }
	}
	tmpPath := f.Name()
	if _, err := f.WriteString(initial); err != nil {
		f.Close()
		_ = os.Remove(tmpPath)
		return func() tea.Msg { return editorDoneMsg{err: err} }
	}
	f.Close()

	parts := strings.Fields(editor)
	args := append(parts[1:], tmpPath)
	c := exec.Command(parts[0], args...)
	return tea.ExecProcess(c, func(execErr error) tea.Msg {
		defer os.Remove(tmpPath)
		if execErr != nil {
			return editorDoneMsg{err: execErr}
		}
		data, rerr := os.ReadFile(tmpPath)
		if rerr != nil {
			return editorDoneMsg{err: rerr}
		}
		return editorDoneMsg{content: string(data)}
	})
}
