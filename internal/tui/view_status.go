package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/charmbracelet/x/ansi"
)

// renderFooterPrefix renders all footer rows above the composer card (leading
// blank line, animated status, active permission/ask prompt, quit confirm,
// slash popup, and history search bar) so their exact height can be measured
// before the single composer render.
func (m model) renderFooterPrefix() ([]string, string) {
	t := m.app.Theme
	running := m.app.IsRunning()

	// Lead with one blank breathing line above footer controls.
	footParts := []string{""}
	animate := m.app.AnimationsEnabled()
	statusLine := ""
	if s := RenderStatusAnimated(m.app.VM, t, m.elapsed(), m.animFrame, animate); s != "" {
		statusLine = ansi.Truncate(s, max(20, m.width), "…")
		footParts = append(footParts, statusLine)
	}
	if m.req != nil {
		footParts = append(footParts, m.renderRequestPrompt())
	}
	if m.confirm && !running {
		footParts = append(footParts, t.Error.Render("press Ctrl+C again to quit"))
	}
	if matches := m.completionMatches(); len(matches) > 0 {
		m.clampSlashIdx(matches)
		footParts = append(footParts, renderSlashPopup(matches, m.slashIdx, m.width, t))
	} else if m.hasNoSlashMatchPopup() {
		footParts = append(footParts, renderNoMatchSlashPopup(m.width, t))
	}
	if m.historySearch {
		match := "(no match)"
		if m.historyMatch >= 0 && m.historyMatch < len(m.history) {
			match = m.history[m.historyMatch]
		}
		footParts = append(footParts, t.Dim.Render(ansi.Truncate("history search: "+m.historyQuery+" → "+match, max(20, m.width), "…")))
	}
	return footParts, statusLine
}

// renderFooterComplete appends the composer card (with optional scroll status)
// to prefixParts and joins the full footer string in a single pass.
func (m model) renderFooterComplete(prefixParts []string, maxScrollOff int) string {
	if m.metrics != nil {
		m.metrics.footerRenders++
	}
	t := m.app.Theme
	running := m.app.IsRunning()
	focused := m.modal == modalNone && m.req == nil
	animate := m.app.AnimationsEnabled()

	scrollInfo := ""
	if m.scrollOffset > 0 && maxScrollOff > 0 {
		clamped := min(m.scrollOffset, maxScrollOff)
		if m.scrollPinned {
			clamped = max(0, maxScrollOff-m.scrollTop)
		}
		scrollInfo = fmt.Sprintf("↑ scrolled %d/%d", clamped, maxScrollOff)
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

	used, limit, cost := m.app.ContextUsage()
	var meter string
	if limit > 0 {
		meter = fmt.Sprintf("context %s/%s (%.0f%%)", humanTokens(int64(used)), humanTokens(int64(limit)), float64(used)*100/float64(limit))
	} else {
		meter = fmt.Sprintf("context %s", humanTokens(int64(used)))
	}
	switch {
	case m.app.PricingUnknown():
		// Rates unknown: say so once per session, then omit the field.
		if m.app.consumeCostUnknownNotice() {
			meter += " · cost unavailable"
		}
	default:
		meter += fmt.Sprintf(" · $%.4f", cost)
	}

	pulse := -1.0
	if animate && running {
		pulse = breathe(m.animFrame, 16)
	}
	parts := make([]string, len(prefixParts), len(prefixParts)+1)
	copy(parts, prefixParts)
	parts = append(parts, renderComposerAnimated(m.app.Input, m.cursor, t, m.width, m.app.ModelRef(), m.app.PermMode(), hasAuth, running, focused, vimTag, meter, scrollInfo, pulse))
	return strings.Join(parts, "\n")
}

func (m model) renderFooter(maxScrollOff int) string {
	prefixParts, _ := m.renderFooterPrefix()
	return m.renderFooterComplete(prefixParts, maxScrollOff)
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
