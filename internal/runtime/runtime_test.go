package runtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/lsp"
	"github.com/affer-dev/affer/internal/modelselect"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/tools"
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

func TestModelPriceUncatalogedFallback128K(t *testing.T) {
	cfg := config.NewDefault()
	got := ModelPrice(cfg, t.TempDir(), ai.ProviderConfig{Name: "custom"}, "custom", "unknown-model-v1")
	if got.DefaultMaxTokens != 131072 {
		t.Fatalf("uncataloged DefaultMaxTokens = %d, want 131072", got.DefaultMaxTokens)
	}
	if got.ContextWindow != 200000 {
		t.Fatalf("uncataloged ContextWindow = %d, want 200000", got.ContextWindow)
	}
}

func TestModelPriceCustomProviderImageSupport(t *testing.T) {
	for _, proto := range []string{"openai-compatible", "openai-responses", "anthropic", "gemini"} {
		cfg := config.NewDefault()
		cfg.Providers = map[string]*config.ProviderConfig{
			"coarena": {
				Type:    config.ProviderType(proto),
				BaseURL: "https://coarena.example/v1",
				Models:  []string{"deepseek-v4-1-flash-1017"},
			},
		}
		aiCfg := AIProviderConfig("coarena", cfg.Providers["coarena"], t.TempDir(), nil)
		price := ModelPrice(cfg, t.TempDir(), aiCfg, "coarena", "deepseek-v4-1-flash-1017")
		if !price.SupportsAttachments {
			t.Fatalf("proto=%s: expected unknown custom model to default SupportsAttachments=true", proto)
		}

		// Explicit supportsImages: false override must disable image attachments.
		disable := false
		cfg.Providers["coarena"].SupportsImages = &disable
		priceOff := ModelPrice(cfg, t.TempDir(), aiCfg, "coarena", "deepseek-v4-1-flash-1017")
		if priceOff.SupportsAttachments {
			t.Fatalf("proto=%s: expected explicit supportsImages=false to disable SupportsAttachments", proto)
		}
	}

	// Non-multimodal protocol does not default SupportsAttachments to true.
	cfg := config.NewDefault()
	priceOther := ModelPrice(cfg, t.TempDir(), ai.ProviderConfig{Name: "custom", Type: "text-only"}, "custom", "m1")
	if priceOther.SupportsAttachments {
		t.Fatal("expected non-multimodal protocol to leave SupportsAttachments=false")
	}

	// Explicit supportsImages: true enables vision even on a non-multimodal protocol.
	enable := true
	cfg.Providers = map[string]*config.ProviderConfig{
		"custom": {SupportsImages: &enable},
	}
	priceOn := ModelPrice(cfg, t.TempDir(), ai.ProviderConfig{Name: "custom", Type: "text-only"}, "custom", "m1")
	if !priceOn.SupportsAttachments {
		t.Fatal("expected explicit supportsImages=true to enable SupportsAttachments")
	}
}

func TestResolveProviderExpandsConfigAPIKeyEnvVar(t *testing.T) {
	t.Setenv("AFFER_CUSTOMENV_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	cfg := config.NewDefault()
	cfg.Providers = map[string]*config.ProviderConfig{
		"customenv": {
			Type:    config.ProviderOpenAICompatible,
			BaseURL: srv.URL,
			APIKey:  "${TEST_CUSTOM_KEY}",
		},
	}

	// 1. Unset ${TEST_CUSTOM_KEY} must fail cleanly (never send literal "${TEST_CUSTOM_KEY}").
	t.Setenv("TEST_CUSTOM_KEY", "")
	if _, _, err := ResolveProvider(cfg, t.TempDir(), "customenv/test-model", nil); err == nil || !strings.Contains(err.Error(), "no API key") {
		t.Fatalf("ResolveProvider with unset ${TEST_CUSTOM_KEY}: err = %v, want no API key error", err)
	}

	// 2. Set ${TEST_CUSTOM_KEY} must expand and send Bearer <expanded> on the wire.
	t.Setenv("TEST_CUSTOM_KEY", "sk-expanded-live-key")
	prov, _, err := ResolveProvider(cfg, t.TempDir(), "customenv/test-model", nil)
	if err != nil {
		t.Fatalf("ResolveProvider with set ${TEST_CUSTOM_KEY}: %v", err)
	}
	defer prov.Close()

	ch, err := prov.Chat(context.Background(), ai.ChatRequest{
		Model:    "test-model",
		Messages: []schema.Message{{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	for range ch {
	}
	if gotAuth != "Bearer sk-expanded-live-key" {
		t.Fatalf("Authorization header = %q, want %q", gotAuth, "Bearer sk-expanded-live-key")
	}
}

func TestAssembleRunsIndependentStagesConcurrentlyAndClosesCleanly(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AFFER_DATA_DIR", dataDir)

	mcpEntered := make(chan struct{})
	harnessEntered := make(chan struct{})
	var mcpOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mcpOnce.Do(func() { close(mcpEntered) })
		// Wait for HarnessLoader to run concurrently; if Assemble ran sequentially,
		// this would time out instead of overlapping.
		select {
		case <-harnessEntered:
		case <-time.After(time.Second):
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := config.NewDefault()
	cfg.Data.Directory = dataDir
	cfg.Offline = true

	var overlapped bool
	rt, err := Assemble(context.Background(), Options{
		Config:         cfg,
		DataDir:        dataDir,
		ProjectDir:     root,
		SessionKind:    "run",
		MCPTimeout:     2 * time.Second,
		ExtraMCPConfig: `{"mcpServers":{"barrier":{"type":"http","url":"` + srv.URL + `"}}}`,
		HarnessLoader: func() *harness.Spec {
			close(harnessEntered)
			select {
			case <-mcpEntered:
				overlapped = true
			case <-time.After(time.Second):
			}
			return harness.LoadForProject(root)
		},
	})
	if err != nil {
		t.Fatalf("Assemble failed: %v", err)
	}
	if !overlapped {
		t.Fatal("expected StartMCPServers and HarnessLoader to overlap concurrently in Assemble")
	}

	// Wire an LSP manager too so Runtime.Close exercises concurrent MCP + LSP + Telemetry teardown.
	rt.LSP = lsp.NewManager(root)
	rt.Close()
	// Second Close on nil/already-closed Runtime must be safe.
	var nilRT *Runtime
	nilRT.Close()
}

func TestLSPOnWriteFnSkipsOversizedAndNonRegularFiles(t *testing.T) {
	dir := t.TempDir()
	mgr := lsp.NewManager(dir)
	defer mgr.Close()

	onWrite := LSPOnWriteFn(mgr)

	// Directory (non-regular) must be skipped cleanly without panicking.
	subDir := filepath.Join(dir, "subdir.go")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	onWrite(subDir)

	// Oversized file (> maxLSPNotifyBytes) must be skipped cleanly without panicking.
	bigFile := filepath.Join(dir, "generated.go")
	f, err := os.Create(bigFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxLSPNotifyBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	onWrite(bigFile)
}

func TestStartMCPServersAndStartLSPServersNilCtxAndBoundedConfig(t *testing.T) {
	dir := t.TempDir()
	reg := tools.NewRegistry()

	// Oversized extraMCPConfig file must be ignored cleanly with nil ctx.
	bigCfg := filepath.Join(dir, "mcp.json")
	f, err := os.Create(bigCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxMCPConfigBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	if client := StartMCPServers(nil, nil, bigCfg, reg); client != nil {
		client.Close()
		t.Fatalf("expected nil client for oversized extraMCPConfig")
	}

	// Directory extraMCPConfig path must be ignored cleanly with nil ctx.
	if client := StartMCPServers(nil, nil, dir, reg); client != nil {
		client.Close()
		t.Fatalf("expected nil client for directory extraMCPConfig")
	}

	// StartLSPServers with nil ctx must not panic.
	if mgr := StartLSPServers(nil, dir, &config.Config{}); mgr != nil {
		mgr.Close()
		t.Fatalf("expected nil manager for empty LSP config")
	}
}
