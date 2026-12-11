package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

	// Unreachable and unconfigured local providers must NOT report connected.
	for _, prov := range []string{"ollama", "llamacpp", "vllm"} {
		if app.HasProviderAuth(prov) {
			t.Fatalf("HasProviderAuth(%q) = true when unreachable and unconfigured, want false", prov)
		}
	}

	// Explicit models in affer.json mark the local provider configured unless disabled.
	app.Cfg.Providers["ollama"] = &config.ProviderConfig{
		Disabled: false,
		Models:   []string{"custom-local:7b"},
	}
	if !app.HasProviderAuth("ollama") {
		t.Fatal("HasProviderAuth(ollama) = false when explicit Models configured, want true")
	}
	app.Cfg.Providers["ollama"].Disabled = true
	if app.HasProviderAuth("ollama") {
		t.Fatal("HasProviderAuth(ollama) = true when Disabled == true, want false")
	}
}

func TestLocalProviderConnectAndModelPickerReachability(t *testing.T) {
	app, _ := newTestApp(t)
	if app.Cfg.Providers == nil {
		app.Cfg.Providers = map[string]*config.ProviderConfig{}
	}

	// 1. Before any local server is reachable: /connect shows "local · not running"
	//    without a checkmark, and /model hides phantom ollama/llama3.2 & qwen2.5-coder:7b.
	mdl := newModel(app)
	mdl.openModal(modalConnect)
	connectItems := mdl.buildModalItems()
	for _, prov := range []string{"ollama", "llamacpp", "vllm"} {
		found := false
		for _, it := range connectItems {
			if it.ID == prov {
				found = true
				if it.Connected || it.PrefixOK || it.Prefix != "  " {
					t.Fatalf("/connect %s unexpected connected state: %+v", prov, it)
				}
				if it.Badge != "local · not running" {
					t.Fatalf("/connect %s badge = %q, want %q", prov, it.Badge, "local · not running")
				}
			}
		}
		if !found {
			t.Fatalf("/connect missing local provider %q", prov)
		}
	}

	mdl.openModal(modalModel)
	modelItems := mdl.buildModalItems()
	for _, it := range modelItems {
		if it.IsHeader && strings.Contains(it.Header, "Ollama") {
			t.Fatalf("unreachable Ollama header leaked into /model: %+v", it)
		}
		if strings.HasPrefix(it.ID, "ollama/") {
			t.Fatalf("phantom ollama model %q leaked into /model", it.ID)
		}
	}

	// 2. Stand up a mock Ollama server with only qwen3:8b and refresh catalogs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{{"name": "qwen3:8b"}},
			})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info": map[string]any{"general.context_length": 32768},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	app.Cfg.Providers["ollama"] = &config.ProviderConfig{
		BaseURL: srv.URL + "/v1",
	}
	// Point llamacpp and vllm at closed localhost ports (disable them) so RefreshConnectedCatalogs is instant.
	app.Cfg.Providers["llamacpp"] = &config.ProviderConfig{Disabled: true}
	app.Cfg.Providers["vllm"] = &config.ProviderConfig{Disabled: true}

	app.RefreshConnectedCatalogs(context.Background())

	if !app.HasProviderAuth("ollama") || !app.IsLocalProviderReachable("ollama") {
		t.Fatal("expected reachable mock ollama to report HasProviderAuth=true and IsLocalProviderReachable=true")
	}

	mdl.openModal(modalConnect)
	connectItems = mdl.buildModalItems()
	for _, it := range connectItems {
		if it.ID == "ollama" {
			if !it.Connected || !it.PrefixOK || it.Prefix != "✓ " || it.Badge != "local · running" {
				t.Fatalf("reachable /connect ollama item = %+v, want connected + local · running", it)
			}
		}
	}

	mdl.openModal(modalModel)
	modelItems = mdl.buildModalItems()
	foundHeader := false
	foundDiscovered := false
	for _, it := range modelItems {
		if it.IsHeader && strings.Contains(it.Header, "Ollama (Local)") && strings.Contains(it.Header, "✓") {
			foundHeader = true
		}
		if it.ID == "ollama/qwen3:8b" {
			foundDiscovered = true
		}
		if it.ID == "ollama/llama3.2" || it.ID == "ollama/qwen2.5-coder:7b" {
			t.Fatalf("phantom builtin model %q should not appear when server only exposes qwen3:8b", it.ID)
		}
	}
	if !foundHeader || !foundDiscovered {
		t.Fatalf("expected Ollama (Local) ✓ header (%v) and ollama/qwen3:8b (%v) in /model", foundHeader, foundDiscovered)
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
