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
		finish := func(tier permissions.Tier, feedback string) (tea.Model, tea.Cmd) {
			m.req = nil
			m.permIdx = 0
			m.permFeedback = ""
			req.req.reply <- uiReply{tier: tier, answer: strings.TrimSpace(feedback)}
			return m, m.armWaitRequest()
		}
		switch msg.String() {
		case "up":
			m.permIdx = (m.permIdx + 2) % 3
			return m, nil
		case "down":
			m.permIdx = (m.permIdx + 1) % 3
			return m, nil
		case "esc", "ctrl+c":
			return finish(permissions.TierDeny, "")
		case "ctrl+o":
			return finish(permissions.TierAllowSession, "")
		case "enter":
			switch m.permIdx {
			case 0:
				return finish(permissions.TierAllowSession, "")
			case 1:
				return finish(permissions.TierAllowOnce, "")
			default:
				return finish(permissions.TierDeny, m.permFeedback)
			}
		case "backspace":
			if m.permIdx == 2 {
				if r := []rune(m.permFeedback); len(r) > 0 {
					prev := stepInputCursor(m.permFeedback, len(r), -1)
					m.permFeedback = string(r[:prev])
				}
			}
			return m, nil
		}
		if m.permIdx == 2 {
			if ins := sanitizedKeyText(msg, false); ins != "" {
				m.permFeedback += ins
			}
			return m, nil
		}
		switch msg.String() {
		case "k":
			m.permIdx = (m.permIdx + 2) % 3
			return m, nil
		case "j":
			m.permIdx = (m.permIdx + 1) % 3
			return m, nil
		case "1", "a", "A":
			return finish(permissions.TierAllowSession, "")
		case "2", "y", "Y":
			return finish(permissions.TierAllowOnce, "")
		case "3":
			m.permIdx = 2
			return m, nil
		case "n", "N":
			return finish(permissions.TierDeny, "")
		default:
			return m, nil
		}
	case "ask":
		runes := []rune(m.askBuf)
		m.askCursor = min(max(0, m.askCursor), len(runes))
		insertAsk := func(s string) {
			insRunes := []rune(s)
			updated := make([]rune, 0, len(runes)+len(insRunes))
			updated = append(updated, runes[:m.askCursor]...)
			updated = append(updated, insRunes...)
			updated = append(updated, runes[m.askCursor:]...)
			m.askBuf = string(updated)
			m.askCursor += len(insRunes)
		}
		switch msg.String() {
		case "esc", "ctrl+c":
			m.req = nil
			m.askBuf = ""
			m.askCursor = 0
			req.req.reply <- uiReply{abort: true}
		case "enter":
			ans := strings.TrimSpace(m.askBuf)
			m.req = nil
			m.askBuf = ""
			m.askCursor = 0
			req.req.reply <- uiReply{answer: ans}
		case "shift+enter", "alt+enter", "ctrl+j":
			insertAsk("\n")
			return m, nil
		case "left":
			if m.askCursor > 0 {
				m.askCursor = stepInputCursor(m.askBuf, m.askCursor, -1)
			}
			return m, nil
		case "right":
			if m.askCursor < len(runes) {
				m.askCursor = stepInputCursor(m.askBuf, m.askCursor, 1)
			}
			return m, nil
		case "home", "ctrl+a":
			m.askCursor = 0
			return m, nil
		case "end", "ctrl+e":
			m.askCursor = len(runes)
			return m, nil
		case "up":
			innerW, _ := popupBoxInnerWidth(m.width)
			if pos, ok := moveCursorVertical(m.askBuf, m.askCursor, max(4, innerW-3), -1); ok {
				m.askCursor = pos
			}
			return m, nil
		case "down":
			innerW, _ := popupBoxInnerWidth(m.width)
			if pos, ok := moveCursorVertical(m.askBuf, m.askCursor, max(4, innerW-3), 1); ok {
				m.askCursor = pos
			}
			return m, nil
		case "backspace":
			if m.askCursor > 0 {
				prev := stepInputCursor(m.askBuf, m.askCursor, -1)
				m.askBuf = string(runes[:prev]) + string(runes[m.askCursor:])
				m.askCursor = prev
			}
			return m, nil
		case "delete":
			if m.askCursor < len(runes) {
				next := stepInputCursor(m.askBuf, m.askCursor, 1)
				m.askBuf = string(runes[:m.askCursor]) + string(runes[next:])
			}
			return m, nil
		case "ctrl+w", "alt+backspace":
			if m.askCursor > 0 {
				i := m.askCursor
				for i > 0 && (runes[i-1] == ' ' || runes[i-1] == '\t') {
					i--
				}
				for i > 0 && runes[i-1] != ' ' && runes[i-1] != '\t' && runes[i-1] != '\n' {
					i--
				}
				if i == m.askCursor && i > 0 {
					i--
				}
				m.askBuf = string(runes[:i]) + string(runes[m.askCursor:])
				m.askCursor = i
			}
			return m, nil
		case "ctrl+u":
			if m.askCursor > 0 {
				start := m.askCursor
				for start > 0 && runes[start-1] != '\n' {
					start--
				}
				if start == m.askCursor {
					start = 0
				}
				m.askBuf = string(runes[:start]) + string(runes[m.askCursor:])
				m.askCursor = start
			}
			return m, nil
		default:
			if ins := sanitizedKeyText(msg, true); ins != "" {
				insertAsk(ins)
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
	case "ctrl+c", "ctrl+d", "ctrl+p", "ctrl+k", "f2", "alt+m", "ctrl+t", "ctrl+g", "shift+tab", "ctrl+o", "pgup", "pgdown", "enter":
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
		if key != "enter" && key != "ctrl+p" && key != "ctrl+k" && key != "f2" && key != "alt+m" && key != "ctrl+t" && key != "ctrl+g" {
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
