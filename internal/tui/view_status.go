package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/charmbracelet/x/ansi"
)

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
	} else if m.hasNoSlashMatchPopup() {
		footParts = append(footParts, renderNoMatchSlashPopup(m.width, t))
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
	meter := fmt.Sprintf("context %s · $%.4f", humanTokens(int64(used)), cost)
	if limit > 0 {
		meter = fmt.Sprintf("context %s/%s (%.0f%%) · $%.4f", humanTokens(int64(used)), humanTokens(int64(limit)), float64(used)*100/float64(limit), cost)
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
