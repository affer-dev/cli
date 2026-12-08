package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
)

func newDeterministicGoldenModel(t *testing.T) model {
	t.Helper()
	t.Setenv("NO_COLOR", "1")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")

	cfg := config.NewDefault()
	cfg.Model = config.ModelRef{Provider: "openai", ID: "gpt-4o"}
	app := &App{
		Cfg:      cfg,
		Theme:    GetTheme("affer"),
		VM:       NewViewModel(),
		Root:     "/tmp/golden-proj",
		modelRef: "openai/gpt-4o",
		headless: true,
	}
	m := newModel(app)
	m.width = 80
	m.height = 24
	m.introActive = false
	return m
}

func TestFrameSnapshotOneLayoutOneFooterPerEvent(t *testing.T) {
	m := newDeterministicGoldenModel(t)
	metrics := &frameMetrics{}
	m.metrics = metrics

	assertStep := func(label string, msg tea.Msg, wantLayouts, wantFooters int) {
		t.Helper()
		metrics.layoutPasses = 0
		metrics.footerRenders = 0
		next, _ := m.Update(msg)
		m = next.(model)
		v1 := m.View()
		v2 := m.View() // repeated View() must reuse immutable snapshot
		if v1 != v2 {
			t.Fatalf("%s: consecutive View() calls diverged", label)
		}
		if metrics.layoutPasses != wantLayouts || metrics.footerRenders != wantFooters {
			t.Fatalf("%s: got layoutPasses=%d footerRenders=%d, want %d/%d",
				label, metrics.layoutPasses, metrics.footerRenders, wantLayouts, wantFooters)
		}
	}

	assertStep("window_size", tea.WindowSizeMsg{Width: 80, Height: 24}, 1, 1)
	assertStep("key_rune_a", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}}, 1, 1)
	assertStep("key_rune_b", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}}, 1, 1)
	assertStep("agent_user_msg", agentEventMsg(schema.AgentEvent{Type: "user_message", Text: "hello"}), 1, 1)
	assertStep("agent_text_delta", agentEventMsg(schema.AgentEvent{Type: "text_delta", Text: "world"}), 1, 1)

	// Active spinner tick while running updates frame once.
	m.app.mu.Lock()
	m.app.running = true
	m.app.mu.Unlock()
	assertStep("active_spinner_tick", spinnerTickMsg{}, 1, 1)

	// Idle spinner tick changes no state and performs zero layout/footer work.
	m.app.mu.Lock()
	m.app.running = false
	m.app.mu.Unlock()
	assertStep("idle_spinner_tick_after_state_change", spinnerTickMsg{}, 1, 1)
	assertStep("idle_spinner_tick_noop", spinnerTickMsg{}, 0, 0)
}

func TestWheelEventNoDuplicatedWork(t *testing.T) {
	m := newDeterministicGoldenModel(t)
	metrics := &frameMetrics{}
	m.metrics = metrics

	// Populate enough messages to guarantee scroll overflow.
	for i := 0; i < 30; i++ {
		next, _ := m.Update(agentEventMsg(schema.AgentEvent{
			Type: "user_message",
			Text: fmt.Sprintf("overflow message %d", i),
		}))
		m = next.(model)
	}
	if m.maxScroll() == 0 {
		t.Fatal("expected scrollable transcript")
	}

	// Each wheel event + View() must run exactly 1 layout pass and 1 footer render
	// (pre-change ran 4 layout passes and 8 footer renders per wheel tick).
	steps := []struct {
		name      string
		btn       tea.MouseButton
		wantOff   int
		wantBadge bool
	}{
		{"wheel_up_1", tea.MouseButtonWheelUp, 3, true},
		{"wheel_up_2", tea.MouseButtonWheelUp, 6, true},
		{"wheel_down_1", tea.MouseButtonWheelDown, 3, true},
		{"wheel_down_2", tea.MouseButtonWheelDown, 0, false},
	}

	for _, st := range steps {
		metrics.layoutPasses = 0
		metrics.footerRenders = 0
		next, _ := m.Update(tea.MouseMsg{Button: st.btn})
		m = next.(model)
		view := m.View()
		if metrics.layoutPasses != 1 || metrics.footerRenders != 1 {
			t.Fatalf("%s: got layoutPasses=%d footerRenders=%d, want 1/1",
				st.name, metrics.layoutPasses, metrics.footerRenders)
		}
		if m.scrollOffset != st.wantOff {
			t.Fatalf("%s: scrollOffset=%d, want %d", st.name, m.scrollOffset, st.wantOff)
		}
		hasBadge := strings.Contains(view, "↑ scrolled")
		if hasBadge != st.wantBadge {
			t.Fatalf("%s: scroll badge=%v, want %v", st.name, hasBadge, st.wantBadge)
		}
	}
}

func TestAuthCacheNotReadPerTickAndInvalidatesExplicitly(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("NO_COLOR", "1")
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("OPENAI_API_KEY", "")

	authPath := paths.AuthPath()
	if err := os.MkdirAll(filepath.Dir(authPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveAuth(authPath, config.AuthStore{"openai": "sk-initial"}); err != nil {
		t.Fatal(err)
	}

	var authReads atomic.Int32
	cfg := config.NewDefault()
	cfg.Model = config.ModelRef{Provider: "openai", ID: "gpt-4o"}
	app := &App{
		Cfg:      cfg,
		Theme:    GetTheme("affer"),
		VM:       NewViewModel(),
		Root:     tmp,
		modelRef: "openai/gpt-4o",
		headless: true,
		authLoader: func(path string) (config.AuthStore, error) {
			authReads.Add(1)
			return config.LoadAuth(path)
		},
	}

	m := newModel(app)
	m.width = 80
	m.height = 24
	m.introActive = false
	app.mu.Lock()
	app.running = true
	app.mu.Unlock()

	// Drive 20 active 10Hz spinner ticks + Views: auth.json must be read once.
	for i := 0; i < 20; i++ {
		next, _ := m.Update(spinnerTickMsg{})
		m = next.(model)
		_ = m.View()
	}
	if got := authReads.Load(); got != 1 {
		t.Fatalf("auth.json read %d times across 20 ticks, want 1", got)
	}
	if !app.HasProviderAuth("openai") {
		t.Fatal("expected openai auth from cached auth.json")
	}
	if got := authReads.Load(); got != 1 {
		t.Fatalf("subsequent HasProviderAuth re-read disk: reads=%d", got)
	}

	// Explicit invalidation (SaveProviderKey) forces a fresh disk read on next lookup.
	if _, err := app.SaveProviderKey("anthropic", "sk-anth"); err != nil {
		t.Fatalf("SaveProviderKey: %v", err)
	}
	if !app.HasProviderAuth("anthropic") {
		t.Fatal("expected anthropic auth after SaveProviderKey")
	}
	if got := authReads.Load(); got != 2 {
		t.Fatalf("expected 1 reload after SaveProviderKey invalidation, got %d total reads", got)
	}

	// External edit to auth.json is picked up after InvalidateAuthCache().
	if err := config.SaveAuth(authPath, config.AuthStore{}); err != nil {
		t.Fatal(err)
	}
	// Still cached until explicitly invalidated.
	if !app.HasProviderAuth("openai") {
		t.Fatal("expected cached auth before invalidation")
	}
	app.InvalidateAuthCache()
	if app.HasProviderAuth("openai") {
		t.Fatal("expected openai auth cleared after InvalidateAuthCache")
	}
	if got := authReads.Load(); got != 3 {
		t.Fatalf("expected 3 total reads after explicit invalidation, got %d", got)
	}
}

func TestFrameSnapshotGoldenByteIdentical(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "frame_golden.json"))
	if err != nil {
		t.Fatalf("read golden file: %v", err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("unmarshal golden file: %v", err)
	}

	m := newDeterministicGoldenModel(t)
	user := currentUserName()
	check := func(name string, mdl model) {
		t.Helper()
		got := mdl.View()
		if user != "" {
			got = strings.ReplaceAll(got, user, "<USER>")
		}
		exp, ok := want[name]
		if !ok {
			t.Fatalf("missing golden entry %q", name)
		}
		if got != exp {
			t.Fatalf("golden mismatch for %q:\n--- GOT ---\n%s\n--- WANT ---\n%s", name, got, exp)
		}
	}

	// 1. Initial welcome
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = next.(model)
	check("01_initial_welcome", m)

	// 2. Typing input
	for _, r := range "hello world" {
		next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = next.(model)
	}
	check("02_typing_input", m)

	// 3. Slash popup
	m.setInput("", 0)
	for _, r := range "/mo" {
		next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = next.(model)
	}
	check("03_slash_popup", m)

	// 4. Messages at bottom
	m.setInput("", 0)
	for i := 0; i < 20; i++ {
		next, _ = m.Update(agentEventMsg(schema.AgentEvent{
			Type: "user_message",
			Text: fmt.Sprintf("user prompt number %d", i),
		}))
		m = next.(model)
		next, _ = m.Update(agentEventMsg(schema.AgentEvent{
			Type: "text_delta",
			Text: fmt.Sprintf("assistant reply number %d with some text", i),
		}))
		m = next.(model)
		next, _ = m.Update(agentEventMsg(schema.AgentEvent{
			Type: "round_end",
		}))
		m = next.(model)
	}
	check("04_messages_bottom", m)

	// 5. Wheel up once
	next, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp})
	m = next.(model)
	check("05_wheel_up", m)

	// 6. Wheel up again
	next, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp})
	m = next.(model)
	check("06_wheel_up_again", m)

	// 7. PgUp to top
	for i := 0; i < 30; i++ {
		next, _ = m.Update(tea.KeyMsg{Type: tea.KeyPgUp})
		m = next.(model)
	}
	check("07_pgup_top", m)

	// 8. Wheel down from top
	next, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown})
	m = next.(model)
	check("08_wheel_down", m)

	// 9. Esc to bottom
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)
	check("09_esc_to_bottom", m)

	// 10. Window resize
	next, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = next.(model)
	check("10_window_resize", m)

	// 11. Help modal
	next, _ = m.executeSlash("/help")
	m = next.(model)
	check("11_help_modal", m)
}
