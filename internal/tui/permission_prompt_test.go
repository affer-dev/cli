package tui

import (
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/permissions"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func newPermModel(t *testing.T, tool, preview string) (model, chan uiReply) {
	t.Helper()
	app, _ := newTestApp(t)
	app.mu.Lock()
	app.running = true
	app.mu.Unlock()
	m := newModel(app)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})
	m = next.(model)

	reply := make(chan uiReply, 1)
	next, _ = m.Update(uiRequestMsg{req: uiRequest{
		kind:    "permission",
		call:    permissions.ToolCall{Tool: tool},
		preview: preview,
		reply:   reply,
	}})
	m = next.(model)
	return m, reply
}

func TestPermissionPromptRenderRadioAndClamping(t *testing.T) {
	m, _ := newPermModel(t, "bash", "echo permission-probe-ok > probe-out.txt")
	rendered := ansi.Strip(m.renderRequestPrompt())

	for _, want := range []string{
		"Permission required",
		"bash",
		"echo permission-probe-ok > probe-out.txt",
		"1 (●) Yes, and don't ask again for this command",
		"2 (○) Yes, proceed",
		"3 (○) No, reject (type to add feedback)",
		"↑/↓ or 1-3 select · enter confirm · ctrl+o allow session · esc cancel",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("permission prompt missing %q:\n%s", want, rendered)
		}
	}

	// Verify every rendered line fits within terminal width.
	for i, line := range strings.Split(rendered, "\n") {
		if w := ansi.StringWidth(line); w > m.width {
			t.Fatalf("line %d width %d exceeds terminal width %d: %q", i, w, m.width, line)
		}
	}

	// Non-bash tool uses tool-specific session label.
	m2, _ := newPermModel(t, "write", "probe-out.txt")
	r2 := ansi.Strip(m2.renderRequestPrompt())
	if !strings.Contains(r2, "1 (●) Yes, and always allow write for this session") {
		t.Fatalf("expected non-bash session label, got:\n%s", r2)
	}
}

func TestPermissionPromptArrowAndEnterSelection(t *testing.T) {
	// Default index 0 + Enter -> TierAllowSession
	m, reply := newPermModel(t, "bash", "ls -la")
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if m.req != nil {
		t.Fatal("expected m.req cleared after Enter")
	}
	if got := <-reply; got.tier != permissions.TierAllowSession {
		t.Fatalf("default Enter tier = %v, want TierAllowSession", got.tier)
	}

	// Down once (index 1) + Enter -> TierAllowOnce
	m, reply = newPermModel(t, "bash", "ls -la")
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(model)
	if m.permIdx != 1 {
		t.Fatalf("permIdx after Down = %d, want 1", m.permIdx)
	}
	if !strings.Contains(ansi.Strip(m.renderRequestPrompt()), "2 (●) Yes, proceed") {
		t.Fatalf("expected option 2 highlighted:\n%s", ansi.Strip(m.renderRequestPrompt()))
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if got := <-reply; got.tier != permissions.TierAllowOnce {
		t.Fatalf("Down+Enter tier = %v, want TierAllowOnce", got.tier)
	}

	// Up wraps from 0 to 2 (No, reject), type feedback + Backspace + Enter -> TierDeny with feedback.
	m, reply = newPermModel(t, "bash", "rm -rf tmp")
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = next.(model)
	if m.permIdx != 2 {
		t.Fatalf("permIdx after Up from 0 = %d, want 2", m.permIdx)
	}
	for _, r := range "no, use safe rmX" {
		next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = next.(model)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	m = next.(model)
	if m.permFeedback != "no, use safe rm" {
		t.Fatalf("permFeedback = %q, want %q", m.permFeedback, "no, use safe rm")
	}
	if !strings.Contains(ansi.Strip(m.renderRequestPrompt()), "3 (●) No, reject: no, use safe rm▏") {
		t.Fatalf("expected inline rejection feedback in render:\n%s", ansi.Strip(m.renderRequestPrompt()))
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	got := <-reply
	if got.tier != permissions.TierDeny || got.answer != "no, use safe rm" {
		t.Fatalf("reject with feedback = %+v, want TierDeny + feedback", got)
	}
	if m.permIdx != 0 || m.permFeedback != "" {
		t.Fatalf("expected permIdx/permFeedback reset after submit, got %d / %q", m.permIdx, m.permFeedback)
	}
}

func TestPermissionPromptHotkeysAndLegacyCompat(t *testing.T) {
	cases := []struct {
		name string
		key  tea.KeyMsg
		want permissions.Tier
	}{
		{"digit 1", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}}, permissions.TierAllowSession},
		{"digit 2", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}}, permissions.TierAllowOnce},
		{"ctrl+o", tea.KeyMsg{Type: tea.KeyCtrlO}, permissions.TierAllowSession},
		{"legacy y", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}}, permissions.TierAllowOnce},
		{"legacy a", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}}, permissions.TierAllowSession},
		{"legacy n", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}}, permissions.TierDeny},
		{"esc", tea.KeyMsg{Type: tea.KeyEsc}, permissions.TierDeny},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, reply := newPermModel(t, "bash", "echo hi")
			next, _ := m.Update(tc.key)
			m = next.(model)
			if m.req != nil {
				t.Fatalf("%s did not clear m.req", tc.name)
			}
			if got := <-reply; got.tier != tc.want {
				t.Fatalf("%s tier = %v, want %v", tc.name, got.tier, tc.want)
			}
		})
	}

	// Pressing '3' focuses option 2 (No, reject) so the user can type feedback before Enter.
	m, reply := newPermModel(t, "bash", "echo hi")
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'3'}})
	m = next.(model)
	if m.req == nil || m.permIdx != 2 {
		t.Fatalf("pressing 3 should focus reject option without submitting yet: req=%v permIdx=%d", m.req, m.permIdx)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if got := <-reply; got.tier != permissions.TierDeny || got.answer != "" {
		t.Fatalf("3+Enter = %+v, want TierDeny with empty feedback", got)
	}
}

func TestAskPermissionFnSurfacesRejectionFeedback(t *testing.T) {
	app, _ := newTestApp(t)
	ask := app.askPermissionFn()

	done := make(chan struct {
		tier permissions.Tier
		err  error
	}, 1)
	go func() {
		tier, err := ask(permissions.ToolCall{Tool: "bash"}, "rm foo")
		done <- struct {
			tier permissions.Tier
			err  error
		}{tier, err}
	}()

	req := <-app.reqCh
	req.reply <- uiReply{tier: permissions.TierDeny, answer: "please use git mv instead"}

	res := <-done
	if res.tier != permissions.TierDeny {
		t.Fatalf("tier = %v, want TierDeny", res.tier)
	}
	if res.err == nil || !strings.Contains(res.err.Error(), "please use git mv instead") {
		t.Fatalf("expected rejection feedback error, got %v", res.err)
	}
}
