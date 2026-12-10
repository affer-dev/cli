package tui

import (
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/permissions"
)

func TestHasProviderAuthDisabledNoAuth(t *testing.T) {
	app, _ := newTestApp(t)
	if app.Cfg.Providers == nil {
		app.Cfg.Providers = map[string]*config.ProviderConfig{}
	}

	app.Cfg.Providers["ollama"] = &config.ProviderConfig{Disabled: true}
	if app.HasProviderAuth("ollama") {
		t.Fatal("HasProviderAuth(ollama) = true when Disabled == true, want false")
	}

	app.Cfg.Providers["ollama"] = &config.ProviderConfig{Disabled: false}
	if !app.HasProviderAuth("ollama") {
		t.Fatal("HasProviderAuth(ollama) = false when Disabled == false, want true")
	}
}

func TestProviderDisplayNameUTF8(t *testing.T) {
	got := providerDisplayName("éclair")
	if !utf8.ValidString(got) {
		t.Fatalf("providerDisplayName produced invalid UTF-8: %q", got)
	}
	if got != "Éclair" {
		t.Fatalf("providerDisplayName(éclair) = %q, want Éclair", got)
	}
}

func TestPickInitialPermMode(t *testing.T) {
	dir := t.TempDir()
	// Missing state file falls back to ModeDefault.
	if got := pickInitialPermMode(nil, dir); got != permissions.ModeDefault {
		t.Fatalf("missing state = %q, want %q", got, permissions.ModeDefault)
	}

	// Valid LastPermMode in tui-state.json is restored.
	statePath := filepath.Join(dir, "tui-state.json")
	if err := os.WriteFile(statePath, []byte(`{"lastPermMode":"plan"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := pickInitialPermMode(nil, dir); got != permissions.ModePlan {
		t.Fatalf("valid state = %q, want %q", got, permissions.ModePlan)
	}

	// Invalid LastPermMode falls back to ModeDefault.
	if err := os.WriteFile(statePath, []byte(`{"lastPermMode":"not-a-mode"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := pickInitialPermMode(nil, dir); got != permissions.ModeDefault {
		t.Fatalf("invalid state = %q, want %q", got, permissions.ModeDefault)
	}
}
