package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func colorTheme() Theme { return NewTheme(builtinPalettes["affer"], false) }

func TestAnimationsEnabledToggles(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("AFFER_NO_ANIMATION", "")
	t.Setenv("AFFER_REDUCED_MOTION", "")
	app := &App{Theme: colorTheme(), Cfg: &config.Config{}}
	if !app.AnimationsEnabled() {
		t.Fatal("animations should default on for a color TTY")
	}
	t.Setenv("AFFER_NO_ANIMATION", "1")
	if app.AnimationsEnabled() {
		t.Fatal("AFFER_NO_ANIMATION must disable motion")
	}
	t.Setenv("AFFER_NO_ANIMATION", "")
	t.Setenv("AFFER_REDUCED_MOTION", "true")
	if app.AnimationsEnabled() {
		t.Fatal("AFFER_REDUCED_MOTION must disable motion")
	}
	t.Setenv("AFFER_REDUCED_MOTION", "")
	off := false
	app.Cfg.TUI.Animations = &off
	if app.AnimationsEnabled() {
		t.Fatal("tui.animations=false must disable motion")
	}
	app.Cfg.TUI.Animations = nil
	app.headless = true
	if app.AnimationsEnabled() {
		t.Fatal("headless must not animate")
	}
	app.headless = false
	app.Theme = NewTheme(builtinPalettes["affer"], true)
	if app.AnimationsEnabled() {
		t.Fatal("NO_COLOR theme must not animate")
	}
}

func TestShimmerKeepsTextAndWidth(t *testing.T) {
	th := colorTheme()
	for f := 0; f < 40; f++ {
		out := shimmerText("Thinking…", th.Palette.Accent, th.Palette.Strong, f, false)
		if ansi.Strip(out) != "Thinking…" {
			t.Fatalf("frame %d changed text: %q", f, ansi.Strip(out))
		}
	}
}

func TestStatusStaticFallbackUnchanged(t *testing.T) {
	th := colorTheme()
	vm := NewViewModel()
	vm.Apply(schema.AgentEvent{Type: "status", Status: schema.PhaseThinking})
	if RenderStatusAnimated(vm, th, 3*time.Second, 7, false) != RenderStatus(vm, th, 3*time.Second) {
		t.Fatal("animate=false must match the static status line")
	}
	anim := ansi.Strip(RenderStatusAnimated(vm, th, 3*time.Second, 7, true))
	if !strings.Contains(anim, "Thinking…") || !strings.Contains(anim, "3s") {
		t.Fatalf("animated status lost content: %q", anim)
	}
	if got := fmtElapsed(65 * time.Second); got != "1m 05s" {
		t.Fatalf("fmtElapsed = %q", got)
	}
}

func TestLogoIntroSettlesOnStaticLogo(t *testing.T) {
	th := colorTheme()
	in := BannerInfo{AppName: "affer", Version: "1.0", Model: "x/y", Cwd: "/p"}
	static := RenderBanner(in, th, 100)
	if RenderBannerAnimated(in, th, 100, 1) != static {
		t.Fatal("final intro frame must equal the static banner")
	}
	for _, ph := range []float64{0, 0.25, 0.5, 0.9} {
		if got := ansi.Strip(RenderBannerAnimated(in, th, 100, ph)); got != ansi.Strip(static) {
			t.Fatalf("phase %.2f changed banner text/layout", ph)
		}
	}
}

func TestIntroTickStopsAfterIntro(t *testing.T) {
	m := model{introActive: true, app: &App{Theme: colorTheme()}}
	var last tea.Cmd
	for i := 0; i < introFrames+5 && m.introActive; i++ {
		nm, c := m.Update(introTickMsg{})
		m = nm.(model)
		last = c
	}
	if m.introActive || m.introFrame != introFrames {
		t.Fatalf("intro never finished: active=%v frame=%d", m.introActive, m.introFrame)
	}
	if last != nil {
		t.Fatal("intro must not schedule another tick after finishing")
	}
}

func TestUserMessageFullWidthBar(t *testing.T) {
	th := colorTheme()
	out := renderUserMessage(strings.Repeat("word ", 40), th, 60)
	lines := strings.Split(out, "\n")
	if len(lines) < 2 {
		t.Fatalf("expected wrapping, got %d lines", len(lines))
	}
	for i, l := range lines {
		if w := ansi.StringWidth(l); w != 60 {
			t.Fatalf("line %d width %d, want 60", i, w)
		}
	}
	if !strings.HasPrefix(ansi.Strip(lines[0]), " ❯ word") {
		t.Fatalf("missing marker: %q", ansi.Strip(lines[0]))
	}
}

func TestRunningToolRowUsesSpinnerOnlyWhenAnimated(t *testing.T) {
	th := colorTheme()
	row := &ToolRow{Tool: "bash", State: ToolRunning}
	if !strings.Contains(ansi.Strip(renderToolRow(row, th, "⠙", 80)), "⠙ bash") {
		t.Fatal("animated running row should show the spinner")
	}
	if !strings.Contains(ansi.Strip(renderToolRow(row, th, "", 80)), "◌ bash") {
		t.Fatal("static running row should keep the running glyph")
	}
}

func TestAfferSpinnerFramesAndDeClaudifiedStatus(t *testing.T) {
	forbidden := []string{"✢", "✳", "✶", "✻", "✽"}
	for _, g := range afferSpinnerFrames {
		if w := ansi.StringWidth(g); w != 1 {
			t.Fatalf("spinner glyph %q has width %d, want 1", g, w)
		}
		for _, bad := range forbidden {
			if g == bad {
				t.Fatalf("spinner must not reuse Claude star glyph %q", bad)
			}
		}
	}

	th := colorTheme()
	phases := []struct {
		phase schema.AgentPhase
		label string
	}{
		{schema.PhaseThinking, "Thinking…"},
		{schema.PhaseGenerating, "Generating…"},
		{schema.PhaseTool, "Running tools…"},
		{schema.PhaseWaitingPermission, "Waiting for permission…"},
	}
	for _, p := range phases {
		vm := NewViewModel()
		vm.Apply(schema.AgentEvent{Type: "status", Status: p.phase})
		for f := 0; f < len(afferSpinnerFrames); f++ {
			got := ansi.Strip(RenderStatusAnimated(vm, th, 2*time.Second, f, true))
			orb := ansi.Strip(RenderThinkingOrb(OrbStateForViewModel(vm), f, th, true))
			wantPrefix := orb + " " + p.label
			if !strings.HasPrefix(got, wantPrefix) {
				t.Fatalf("phase=%s frame=%d: got %q, want prefix %q", p.phase, f, got, wantPrefix)
			}
		}
	}

	// Idle model must schedule zero spinner ticks.
	app := &App{Theme: th, Cfg: &config.Config{}, VM: NewViewModel()}
	m := newModel(app)
	m.introActive = false
	_, cmd := m.Update(spinnerTickMsg{})
	if cmd != nil {
		t.Fatal("idle spinnerTickMsg must not schedule another tick")
	}
}
