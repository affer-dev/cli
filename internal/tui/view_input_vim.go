package tui

import (
	"strings"
	"unicode"

	"github.com/affer-dev/affer/internal/permissions"
	tea "github.com/charmbracelet/bubbletea"
)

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
				prev := stepInputCursor(m.askBuf, len(r), -1)
				m.askBuf = string(r[:prev])
			}
			return m, nil
		default:
			if ins := sanitizedKeyText(msg, false); ins != "" {
				m.askBuf += ins
			}
			return m, nil
		}
	default:
		return m, nil
	}
	// Re-arm the single request listener now that m.req is cleared so the next
	// queued permission/ask prompt in reqCh can be delivered.
	return m, m.armWaitRequest()
}

func (m model) handleVimNormalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	runes := []rune(m.app.Input)
	m.cursor = min(max(0, m.cursor), len(runes))
	switch key {
	case "ctrl+c", "ctrl+d", "ctrl+p", "ctrl+k", "f2", "alt+m", "ctrl+t", "shift+tab", "ctrl+o", "pgup", "pgdown", "enter":
		// Delegate global shortcuts and enter submission to standard handler.
		m.vimPending = ""
		m.verticalInput = false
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
		m.verticalInput = false
		if m.app.IsRunning() {
			m.app.Interrupt()
			return m, nil
		}
		m.scrollOffset = 0
		return m, nil
	case "i":
		m.vimNormal = false
		m.vimPending = ""
		m.verticalInput = false
		return m, nil
	case "I":
		m.cursor = 0
		m.vimNormal = false
		m.vimPending = ""
		m.verticalInput = false
		return m, nil
	case "a":
		if m.cursor < len(runes) {
			m.cursor = stepInputCursor(m.app.Input, m.cursor, 1)
		}
		m.vimNormal = false
		m.vimPending = ""
		m.verticalInput = false
		return m, nil
	case "A":
		m.cursor = len(runes)
		m.vimNormal = false
		m.vimPending = ""
		m.verticalInput = false
		return m, nil
	case "h", "left":
		m.vimPending = ""
		m.verticalInput = false
		if m.cursor > 0 {
			m.cursor = stepInputCursor(m.app.Input, m.cursor, -1)
		}
		return m, nil
	case "l", "right":
		m.vimPending = ""
		m.verticalInput = false
		if m.cursor < len(runes) {
			m.cursor = stepInputCursor(m.app.Input, m.cursor, 1)
		}
		return m, nil
	case "0", "^":
		m.vimPending = ""
		m.verticalInput = false
		m.cursor = 0
		return m, nil
	case "$":
		m.vimPending = ""
		m.verticalInput = false
		m.cursor = len(runes)
		return m, nil
	case "w":
		m.vimPending = ""
		m.verticalInput = false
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
		m.verticalInput = false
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
		m.verticalInput = false
		if m.cursor < len(runes) {
			end := stepInputCursor(m.app.Input, m.cursor, 1)
			updated := string(runes[:m.cursor]) + string(runes[end:])
			m.setInput(updated, m.cursor)
		}
		return m, nil
	case "d":
		m.verticalInput = false
		if m.vimPending == "d" {
			m.vimPending = ""
			m.setInput("", 0)
			return m, nil
		}
		m.vimPending = "d"
		return m, nil
	case "c":
		m.verticalInput = false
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
		if m.moveInputVertical(-1) {
			return m, nil
		}
		m.verticalInput = false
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
		if m.moveInputVertical(1) {
			return m, nil
		}
		m.verticalInput = false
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
