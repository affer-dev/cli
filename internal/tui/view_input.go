package tui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/affer-dev/affer/internal/commands"
	"github.com/affer-dev/affer/internal/fsutil"
	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
)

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
		m.slashScroll = 0
	}
	m.verticalInput = false
	m.inputColumn = 0
	m.app.Input = s
	m.cursor = cursor
	if s == "" {
		m.clearPastedBlocks()
	}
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
		m.app.runCtx = ctx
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
		m.queueClamp()
		return m, compactSessionCmd(m.app)
	}
	if p.Name == "diff" {
		m.queueClamp()
		return m, diffCmd(m.app)
	}
	if p.Name == "subagents" {
		m.openSubagentsModal()
		return m, nil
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
		m.clearPastedBlocks()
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
		return m, openExternalEditorCmd(m.expandPastedBlocks(seed))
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
				m.app.PrintQueued(qi.ID, fmt.Sprintf("queued prompt %s (rev=%d)", qi.ID, qi.Revision))
			} else {
				m.app.Print("response still running — press Esc or Ctrl+C to interrupt")
			}
			return m, nil
		}
		return m, m.startRun(queued)
	}
	m.queueClamp()
	return m, nil
}

func (m *model) queueCurrentInput() {
	raw := strings.TrimSpace(m.expandPastedBlocks(m.app.Input))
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
		m.app.PrintQueued(qi.ID, fmt.Sprintf("queued prompt %s (%d pending)", previewLine(p.Text, 48), max(1, m.app.QueuedCount())))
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
			m.addHistory(m.expandPastedBlocks(m.app.Input))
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
	case "ctrl+g":
		m.openSubagentsModal()
		return m, nil
	case "ctrl+o":
		vm := m.app.VM
		vm.ExpandedAll = !vm.ExpandedAll
		for _, mm := range vm.Messages {
			if mm.Thinking != nil {
				mm.Thinking.Expanded = vm.ExpandedAll
			}
			for _, r := range mm.ToolRows {
				r.Expanded = vm.ExpandedAll
			}
		}
		vm.rev++
		m.queueClamp()
		return m, nil
	case "pgup", "ctrl+u", "shift+up":
		m.queueScroll(m.scrollStep())
		return m, nil
	case "pgdown", "shift+down":
		m.queueScroll(-m.scrollStep())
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
			prevDraft := m.expandPastedBlocks(m.app.Input)
			m.setInput("", 0)
			m.histIdx = -1
			m.addHistory(sel.Name)
			m.scrollOffset = 0
			return m.executeSlashWithDraft(sel.Name, prevDraft)
		}
		text := m.expandPastedBlocks(m.app.Input)
		if strings.TrimSpace(text) == "" {
			m.setInput("", 0)
			m.histIdx = -1
			return m, nil
		}
		// While a response runs, Enter queues the draft like Tab does instead
		// of silently dropping it; compact/custom expansion still swallows.
		if p := ParseInput(text); p.Kind != InputSlash && m.app.IsRunning() {
			m.addHistory(text)
			m.scrollOffset = 0
			m.queueCurrentInput()
			return m, nil
		}
		if p := ParseInput(text); p.Kind != InputSlash && (m.compacting || m.customBusy) {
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
			before := string(runes[:m.cursor])
			for tok := range m.pastedBlocks {
				if strings.HasSuffix(before, tok) {
					newCursor := m.cursor - len([]rune(tok))
					updated := string(runes[:newCursor]) + string(runes[m.cursor:])
					if !strings.Contains(updated, tok) {
						delete(m.pastedBlocks, tok)
					}
					m.setInput(updated, newCursor)
					return m, nil
				}
			}
			previous := stepInputCursor(m.app.Input, m.cursor, -1)
			updated := string(runes[:previous]) + string(runes[m.cursor:])
			m.setInput(updated, previous)
		}
		return m, nil
	case "delete":
		runes := []rune(m.app.Input)
		if m.cursor < len(runes) {
			after := string(runes[m.cursor:])
			for tok := range m.pastedBlocks {
				if strings.HasPrefix(after, tok) {
					end := m.cursor + len([]rune(tok))
					updated := string(runes[:m.cursor]) + string(runes[end:])
					if !strings.Contains(updated, tok) {
						delete(m.pastedBlocks, tok)
					}
					m.setInput(updated, m.cursor)
					return m, nil
				}
			}
			updated := string(runes[:m.cursor]) + string(runes[stepInputCursor(m.app.Input, m.cursor, 1):])
			m.setInput(updated, m.cursor)
		}
		return m, nil
	default:
		if ins := sanitizedKeyText(msg, true); ins != "" {
			if msg.Paste {
				m.insertPastedText(ins)
				return m, nil
			}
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

	parts := splitEditorCommand(editor)
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		_ = os.Remove(tmpPath)
		return func() tea.Msg { return editorDoneMsg{err: fmt.Errorf("invalid editor command %q", editor)} }
	}
	args := append(parts[1:], tmpPath)
	c := exec.Command(parts[0], args...)
	return tea.ExecProcess(c, func(execErr error) tea.Msg {
		defer os.Remove(tmpPath)
		if execErr != nil {
			return editorDoneMsg{err: execErr}
		}
		data, rerr := readBoundedTUIFile(tmpPath, maxTUIFileReadBytes)
		if rerr != nil {
			return editorDoneMsg{err: rerr}
		}
		return editorDoneMsg{content: string(data)}
	})
}

const maxTUIFileReadBytes int64 = 4 << 20

func readBoundedTUIFile(path string, maxBytes int64) ([]byte, error) {
	data, _, err := fsutil.ReadBoundedRegularFile(path, maxBytes)
	return data, err
}

// splitEditorCommand splits a $VISUAL/$EDITOR string into argv tokens,
// respecting single- and double-quoted segments while preserving Windows
// backslashes (only treating \" inside double quotes as an escaped quote).
func splitEditorCommand(raw string) []string {
	var args []string
	var cur strings.Builder
	inToken := false
	quote := rune(0)
	runes := []rune(raw)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case quote == '"':
			if r == '\\' && i+1 < len(runes) && runes[i+1] == '"' {
				cur.WriteRune('"')
				i++
			} else if r == '"' {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote = r
			inToken = true
		case unicode.IsSpace(r):
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteRune(r)
			inToken = true
		}
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args
}
