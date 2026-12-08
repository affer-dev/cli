package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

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
