package runtime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/modelselect"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
)

func TestAssembleEquivalenceAcrossEntryPoints(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AFFER_DATA_DIR", dataDir)

	cfg := config.NewDefault()
	cfg.Data.Directory = dataDir
	cfg.Permissions.DefaultMode = string(permissions.ModeAcceptEdits)
	cfg.Permissions.Rules.Deny = []string{"Read(secrets/**)"}
	cfg.Offline = true

	kinds := []string{"run", "serve", "tui"}
	assembled := make([]*Runtime, 0, len(kinds))
	for _, kind := range kinds {
		rt, err := Assemble(context.Background(), Options{
			Config:      cfg,
			DataDir:     dataDir,
			ProjectDir:  root,
			SessionKind: kind,
			Originator:  "affer-" + kind,
		})
		if err != nil {
			t.Fatalf("Assemble(%s) failed: %v", kind, err)
		}
		defer rt.Close()
		assembled = append(assembled, rt)
	}

	base := assembled[0]
	for i, rt := range assembled {
		if rt.Store == nil || rt.Agent == nil || rt.Perm == nil || rt.Registry == nil || rt.Bus == nil || rt.Harness == nil {
			t.Fatalf("%s missing core dependency: %+v", kinds[i], rt)
		}
		if rt.DataDir != dataDir {
			t.Fatalf("%s DataDir=%q, want %q", kinds[i], rt.DataDir, dataDir)
		}
		if rt.ProjectDir != root {
			t.Fatalf("%s ProjectDir=%q, want %q", kinds[i], rt.ProjectDir, root)
		}
		if rt.Perm.Mode() != base.Perm.Mode() {
			t.Fatalf("%s Perm.Mode=%q, want %q", kinds[i], rt.Perm.Mode(), base.Perm.Mode())
		}
		if rt.Perm.ReadPathAllowed(filepath.Join(root, "secrets", "key.txt")) {
			t.Fatalf("%s failed to wire Read(secrets/**) deny rule", kinds[i])
		}
		if rt.Harness.Version != base.Harness.Version {
			t.Fatalf("%s Harness.Version=%q, want %q", kinds[i], rt.Harness.Version, base.Harness.Version)
		}
		if len(rt.Registry.Defs()) != len(base.Registry.Defs()) {
			t.Fatalf("%s Registry tools=%d, want %d", kinds[i], len(rt.Registry.Defs()), len(base.Registry.Defs()))
		}
		if rt.Model != base.Model {
			t.Fatalf("%s Model=%q, want %q", kinds[i], rt.Model, base.Model)
		}
		if rt.LSP != nil {
			t.Fatalf("%s expected nil LSP when unconfigured", kinds[i])
		}
		if rt.OnFileWrite == nil {
			t.Fatalf("%s expected non-nil OnFileWrite hook", kinds[i])
		}
	}
}

func TestNilLSPOnFileWriteDoesNotPanic(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	target := filepath.Join(root, "sample.txt")
	if err := os.WriteFile(target, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Direct nil-LSP helper must return a safe no-op function.
	LSPOnWriteFn(nil)(target)

	for _, kind := range []string{"run", "serve", "tui"} {
		t.Run(kind, func(t *testing.T) {
			cfg := config.NewDefault()
			cfg.Data.Directory = dataDir
			cfg.Offline = true
			rt, err := Assemble(context.Background(), Options{
				Config:      cfg,
				DataDir:     dataDir,
				ProjectDir:  root,
				SessionKind: kind,
			})
			if err != nil {
				t.Fatalf("Assemble(%s): %v", kind, err)
			}
			defer rt.Close()
			if rt.LSP != nil {
				t.Fatalf("expected nil LSP manager")
			}
			// Must not panic when no LSP manager exists.
			rt.OnFileWrite("sess-test-"+kind, target)
		})
	}
}

func TestOfflineBlocksInitialModelResolution(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AFFER_DATA_DIR", dataDir)
	t.Setenv("OPENAI_API_KEY", "sk-test-openai-key")
	t.Setenv("GEMINI_API_KEY", "sk-test-gemini-key")

	cfg := config.NewDefault()
	cfg.Offline = true
	cfg.Model = config.ModelRef{Provider: "openai", ID: "gpt-4o"}
	cfg.Providers = map[string]*config.ProviderConfig{}
	cfg.Providers["remote-custom"] = &config.ProviderConfig{
		Type:    "openai-compatible",
		BaseURL: "https://api.example.com/v1",
		APIKey:  "sk-custom",
		Models:  []string{"custom-model"},
	}
	// Disable local presets to prove ResolveInitial returns "" instead of a cloud model.
	cfg.Providers["ollama"] = &config.ProviderConfig{Disabled: true}
	cfg.Providers["llamacpp"] = &config.ProviderConfig{Disabled: true}
	cfg.Providers["vllm"] = &config.ProviderConfig{Disabled: true}

	got := modelselect.ResolveInitial(modelselect.ResolveOptions{
		Cfg:     cfg,
		DataDir: dataDir,
	})
	if got != "" {
		t.Fatalf("expected offline mode to block cloud initial model resolution, got %q", got)
	}

	// When a local preset is enabled, offline mode resolves to the local preset instead of cloud.
	cfg.Providers["ollama"] = &config.ProviderConfig{Disabled: false}
	gotLocal := modelselect.ResolveInitial(modelselect.ResolveOptions{
		Cfg:     cfg,
		DataDir: dataDir,
	})
	if gotLocal == "" || gotLocal[:len("ollama/")] != "ollama/" {
		t.Fatalf("expected offline mode to fall back to local ollama model, got %q", gotLocal)
	}

	// Verify Assemble honors the same offline model resolution.
	rt, err := Assemble(context.Background(), Options{
		Config:      cfg,
		DataDir:     dataDir,
		ProjectDir:  t.TempDir(),
		SessionKind: "run",
	})
	if err != nil {
		t.Fatalf("Assemble offline: %v", err)
	}
	defer rt.Close()
	if rt.Model != gotLocal {
		t.Fatalf("Assemble offline model=%q, want %q", rt.Model, gotLocal)
	}
	_ = schema.ModelPrice{}
}
