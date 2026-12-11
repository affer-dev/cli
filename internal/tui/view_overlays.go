package tui

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
)

func (m model) renderRequestPrompt() string {
	t := m.app.Theme
	r := m.req.req
	switch r.kind {
	case "permission":
		return renderPermissionPromptForAgent(
			r.subagentLabel,
			r.call.Tool,
			r.preview,
			m.permIdx,
			m.permFeedback,
			m.width,
			m.height,
			t,
		)
	case "ask":
		q := r.question
		opts := strings.Join(q.Options, " / ")
		body := q.Question
		if opts != "" {
			body += " (" + opts + ")"
		}
		innerW, _ := popupBoxInnerWidth(m.width)
		lines := strings.Split(ansi.Wrap(body, max(12, innerW), " \t-"), "\n")
		if budget := max(2, m.height-14); m.height > 0 && len(lines) > budget {
			body = strings.Join(lines[:budget-1], "\n") + "\n[... question shortened to fit]"
		} else {
			body = strings.Join(lines, "\n")
		}
		header := q.Header
		if header == "" {
			header = "Question"
		}
		askMaxRows := 10
		if m.height > 0 {
			askMaxRows = max(6, min(12, m.height/3))
		}
		inputBlock, _ := formatWrappedAskInput(m.askBuf, m.askCursor, innerW, askMaxRows)
		return renderRequestCard(
			"Input requested",
			header,
			body,
			inputBlock,
			"Submit enter   Cancel esc",
			m.width,
			t,
		)
	}
	return ""
}
