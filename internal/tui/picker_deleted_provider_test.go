package tui

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/modelselect"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
)

func TestDeletedCustomProviderFilteredFromAuthAndModelPicker(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", dataDir)
	t.Setenv("NO_COLOR", "1")
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GROQ_API_KEY",
		"DEEPSEEK_API_KEY", "OPENROUTER_API_KEY", "GEMINI_API_KEY",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("GEMINI_API_KEY", "gem-live-key")

	// Persist a stale auth.json entry for a deleted custom provider "freepi".
	authPath := paths.AuthPath()
	if err := os.MkdirAll(filepath.Dir(authPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveAuth(authPath, config.AuthStore{
		"freepi": "stale-freepi-key",
		"openai": "sk-disabled-preset",
	}); err != nil {
		t.Fatal(err)
	}

	// Persist stale tui-state.json recent/favorite entries for deleted "freepi".
	modelselect.SaveState(dataDir, modelselect.State{
		LastModel: "freepi/deepseek-v4.1-flash",
		Recent:    []string{"freepi/deepseek-v4.1-flash", "gemini/gemini-2.5-flash"},
		Favorites: []string{"freepi/deepseek-v4.1-flash"},
	})

	cfg := config.NewDefault()
	cfg.Providers = map[string]*config.ProviderConfig{
		"openai": {Disabled: true},
	}

	app, err := NewApp(Options{Config: cfg, DataDir: dataDir})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	// Seed a stale cached catalog entry for deleted custom provider "freepi".
	app.catalogMu.Lock()
	if app.catalog == nil {
		app.catalog = map[string]schema.ModelPrice{}
	}
	app.catalog["freepi/deepseek-v4.1-flash"] = schema.ModelPrice{ContextWindow: 131072}
	app.catalogMu.Unlock()

	if app.HasProviderAuth("freepi") {
		t.Fatal("expected HasProviderAuth(freepi) == false for deleted custom provider with stale auth.json key")
	}
	if app.HasProviderAuth("openai") {
		t.Fatal("expected HasProviderAuth(openai) == false for disabled preset")
	}
	if !app.HasProviderAuth("gemini") {
		t.Fatal("expected HasProviderAuth(gemini) == true")
	}

	// Neither deleted "freepi" nor disabled "openai" should appear in CatalogModels or ConnectedCatalogModels.
	for _, mc := range app.CatalogModels() {
		if mc.Provider == "freepi" {
			t.Fatalf("deleted custom provider freepi leaked into CatalogModels: %+v", mc)
		}
		if mc.Provider == "openai" {
			t.Fatalf("disabled preset openai leaked into CatalogModels: %+v", mc)
		}
	}
	for _, mc := range app.ConnectedCatalogModels() {
		if mc.Provider == "freepi" || mc.Provider == "openai" {
			t.Fatalf("deleted/disabled provider leaked into ConnectedCatalogModels: %+v", mc)
		}
	}

	// If explicitly forced via --model (active cur), it still appears in CatalogModels
	// marked Active=true and Connected=false, and remains excluded from ConnectedCatalogModels.
	app.SetModel("freepi/deepseek-v4.1-flash")
	var foundForced bool
	for _, mc := range app.CatalogModels() {
		if mc.Ref == "freepi/deepseek-v4.1-flash" {
			foundForced = true
			if !mc.Active || mc.Connected {
				t.Fatalf("forced active deleted model = %+v, want Active=true Connected=false", mc)
			}
		}
	}
	if !foundForced {
		t.Fatal("expected explicitly forced active model to remain visible in CatalogModels")
	}
	for _, mc := range app.ConnectedCatalogModels() {
		if mc.Provider == "freepi" {
			t.Fatalf("forced deleted provider must not appear in ConnectedCatalogModels: %+v", mc)
		}
	}
}
