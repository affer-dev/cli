package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/config"
)

func TestEffortAutocompleteDynamicByModel(t *testing.T) {
	spec, ok := FindCommandSpec(nil, "effort")
	if !ok || spec.CompleteArg == nil {
		t.Fatal("expected /effort command with CompleteArg")
	}

	valuesOf := func(cands []ArgCandidate) []string {
		out := make([]string, 0, len(cands))
		for _, c := range cands {
			out = append(out, c.Value)
		}
		return out
	}

	// Non-reasoning model -> no effort completions.
	app := &App{modelRef: "openai/gpt-4o"}
	if got := valuesOf(spec.CompleteArg("", app)); len(got) != 0 {
		t.Fatalf("gpt-4o completions = %v, want empty", got)
	}

	// high-capped model -> up to high + default, no xhigh/max/ultra.
	app.modelRef = "openai/o4-mini"
	gotHigh := valuesOf(spec.CompleteArg("", app))
	wantHigh := []string{"low", "medium", "high", "default"}
	if !slices.Equal(gotHigh, wantHigh) {
		t.Fatalf("o4-mini completions = %v, want %v", gotHigh, wantHigh)
	}

	// xhigh-capped model -> up to xhigh + default, no max/ultra.
	app.modelRef = "openai/gpt-5.2"
	gotXHigh := valuesOf(spec.CompleteArg("", app))
	wantXHigh := []string{"low", "medium", "high", "xhigh", "default"}
	if !slices.Equal(gotXHigh, wantXHigh) {
		t.Fatalf("gpt-5.2 completions = %v, want %v", gotXHigh, wantXHigh)
	}

	// max-capped model -> up to max + default, never ultra.
	app.modelRef = "anthropic/claude-opus-5"
	gotMax := valuesOf(spec.CompleteArg("", app))
	wantMax := []string{"low", "medium", "high", "xhigh", "max", "default"}
	if !slices.Equal(gotMax, wantMax) {
		t.Fatalf("claude-opus-5 completions = %v, want %v", gotMax, wantMax)
	}
	if slices.Contains(gotMax, "ultra") {
		t.Fatalf("completions must never include ultra: %v", gotMax)
	}
}

func TestEffortClampingOnCommandAndModelSwitch(t *testing.T) {
	cfg := config.NewDefault()
	app := &App{
		Cfg:      cfg,
		Theme:    GetTheme("affer"),
		VM:       NewViewModel(),
		modelRef: "anthropic/claude-opus-5",
	}

	// Setting "ultra" on claude-opus-5 clamps to "max" and never displays "ultra".
	app.SetEffort("ultra")
	if got := app.CurrentEffort(); got != "max" {
		t.Fatalf("claude-opus-5 ultra -> %q, want max", got)
	}
	if status := app.StatusSummary(); !strings.Contains(status, "effort max") || strings.Contains(status, "ultra") {
		t.Fatalf("StatusSummary = %q, want effort max without ultra", status)
	}

	// Switching to a high-capped model clamps effort from max -> high.
	app.SetModel("openai/o4-mini")
	if got := app.CurrentEffort(); got != "high" {
		t.Fatalf("after switch to o4-mini: CurrentEffort = %q, want high", got)
	}
	if status := app.StatusSummary(); !strings.Contains(status, "effort high") {
		t.Fatalf("StatusSummary after o4-mini switch = %q", status)
	}

	// Switching to a non-reasoning model clears effective effort.
	app.SetModel("openai/gpt-4o")
	if got := app.CurrentEffort(); got != "" {
		t.Fatalf("after switch to gpt-4o: CurrentEffort = %q, want empty", got)
	}
	if status := app.StatusSummary(); strings.Contains(status, "effort ") {
		t.Fatalf("StatusSummary on non-reasoning model should omit effort: %q", status)
	}

	// Running /effort on a non-reasoning model prints a clear unsupported message.
	spec, _ := FindCommandSpec(app, "effort")
	spec.Execute(ParsedInput{Name: "effort", Args: "high"}, app)
	if !strings.Contains(app.VM.Notice, "does not support reasoning effort") {
		t.Fatalf("expected unsupported notice, got %q", app.VM.Notice)
	}
}
