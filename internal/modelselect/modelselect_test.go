package modelselect

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
)

func isolateModelEnv(t *testing.T) (cfg *config.Config, dataDir string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
		"OPENAI_API_KEY", "OPENROUTER_API_KEY", "GROQ_API_KEY", "DEEPSEEK_API_KEY",
		"AFFER_MODEL", "AFFER_SMALL_MODEL", "AFFER_LOCAL_ENDPOINT",
	} {
		t.Setenv(k, "")
	}
	cfg, err := config.Load(config.Options{Dir: tmp})
	if err != nil {
		t.Fatal(err)
	}
	return cfg, filepath.Join(tmp, "data")
}

func TestNoDefaultModelWhenDisconnected(t *testing.T) {
	cfg, dataDir := isolateModelEnv(t)
	if !cfg.Model.IsZero() {
		t.Fatalf("expected zero cfg.Model when unset, got %+v", cfg.Model)
	}
	got := ResolveInitial(ResolveOptions{Cfg: cfg, DataDir: dataDir})
	if got != "" {
		t.Fatalf("expected empty resolved model with no connected providers, got %q", got)
	}
}

func TestPrefersRecentConnectedModelAcrossProviders(t *testing.T) {
	cfg, dataDir := isolateModelEnv(t)
	t.Setenv("GEMINI_API_KEY", "gem-key")
	t.Setenv("OPENROUTER_API_KEY", "or-key")
	t.Setenv("ANTHROPIC_API_KEY", "ant-key")

	// Recent state lists a disconnected provider first, then an openrouter model.
	SaveState(dataDir, State{
		LastModel: "openai/gpt-4o",
		Recent:    []string{"openai/gpt-4o", "openrouter/recursive/flint-v1.0:free", "gemini/gemini-2.5-flash"},
	})

	got := ResolveInitial(ResolveOptions{Cfg: cfg, DataDir: dataDir})
	if got != "openrouter/recursive/flint-v1.0:free" {
		t.Fatalf("expected recent connected model openrouter/recursive/flint-v1.0:free, got %q", got)
	}
}

func TestPickModelForProviderUsesRecentBeforeStarter(t *testing.T) {
	cfg, dataDir := isolateModelEnv(t)
	RecordRecentModel(dataDir, "gemini/gemini-2.5-flash")
	RecordRecentModel(dataDir, "openrouter/recursive/flint-v1.0:free")

	// Connecting gemini again should pick its recent model, not overwrite with starter.
	got := PickModelForProvider(cfg, dataDir, "gemini", nil)
	if got != "gemini/gemini-2.5-flash" {
		t.Fatalf("expected provider recent model gemini/gemini-2.5-flash, got %q", got)
	}

	// Connecting a provider with no recent model falls back to its starter model.
	gotOpenAI := PickModelForProvider(cfg, dataDir, "openai", nil)
	if want := ai.DefaultModelForProvider("openai"); gotOpenAI != want {
		t.Fatalf("expected openai starter %q, got %q", want, gotOpenAI)
	}
}

func TestFallsBackToSessionModelsAndConnectedProvider(t *testing.T) {
	cfg, dataDir := isolateModelEnv(t)
	t.Setenv("OPENROUTER_API_KEY", "or-key")

	// No tui-state.json; uses connected session model first.
	gotSess := ResolveInitial(ResolveOptions{
		Cfg:           cfg,
		DataDir:       dataDir,
		SessionModels: []string{"anthropic/claude-sonnet-5-5", "openrouter/qwen/qwen3-coder:free"},
	})
	if gotSess != "openrouter/qwen/qwen3-coder:free" {
		t.Fatalf("expected connected session model openrouter/qwen/qwen3-coder:free, got %q", gotSess)
	}

	// With neither tui-state nor sessions, picks connected provider's starter model.
	gotStarter := ResolveInitial(ResolveOptions{Cfg: cfg, DataDir: dataDir})
	if want := ai.DefaultModelForProvider("openrouter"); gotStarter != want {
		t.Fatalf("expected connected openrouter starter model %q, got %q", want, gotStarter)
	}
}

func TestRecordRecentModelConcurrentAndMode(t *testing.T) {
	_, dataDir := isolateModelEnv(t)

	const workers = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			RecordRecentModel(dataDir, fmt.Sprintf("openai/model-%02d", idx))
		}(i)
	}
	close(start)
	wg.Wait()

	st := LoadState(dataDir)
	if st.LastModel == "" || len(st.Recent) == 0 || len(st.Recent) > maxRecentModels {
		t.Fatalf("unexpected state after concurrent RecordRecentModel: %+v", st)
	}
	raw, err := os.ReadFile(StatePath(dataDir))
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		t.Fatalf("expected trailing newline in state file")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(StatePath(dataDir))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("state file perm = %o, want 0600", info.Mode().Perm())
		}
	}
}

func TestLoadStateRejectsOversizedFile(t *testing.T) {
	_, dataDir := isolateModelEnv(t)
	p := StatePath(dataDir)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	oversized := `{"lastModel":"openai/gpt-4o","recent":["` + strings.Repeat("x", maxStateBytes+1024) + `"]}`
	if err := os.WriteFile(p, []byte(oversized), 0o600); err != nil {
		t.Fatal(err)
	}
	st := LoadState(dataDir)
	if st.LastModel != "" || len(st.Recent) != 0 {
		t.Fatalf("expected empty State for oversized file, got %+v", st)
	}
}

func TestResolveInitialWithMissingAuthFile(t *testing.T) {
	cfg, dataDir := isolateModelEnv(t)
	t.Setenv("GEMINI_API_KEY", "gem-key")
	// auth.json does not exist in isolated temp HOME; ResolveInitial must still
	// resolve env-var provider cleanly without failing or looping on missing auth.
	got := ResolveInitial(ResolveOptions{Cfg: cfg, DataDir: dataDir})
	if want := ai.DefaultModelForProvider("gemini"); got != want {
		t.Fatalf("ResolveInitial with missing auth.json = %q, want %q", got, want)
	}
}

func TestLocalNoAuthProviderDisconnectedUnlessConfigured(t *testing.T) {
	cfg, _ := isolateModelEnv(t)
	auth := config.AuthStore{}
	for _, prov := range []string{"ollama", "llamacpp", "vllm"} {
		if IsProviderConnected(cfg, auth, prov) {
			t.Fatalf("IsProviderConnected(%q) = true with unconfigured local preset, want false", prov)
		}
	}
	if cfg.Providers == nil {
		cfg.Providers = map[string]*config.ProviderConfig{}
	}
	cfg.Providers["ollama"] = &config.ProviderConfig{
		Models: []string{"qwen3:8b"},
	}
	if !IsProviderConnected(cfg, auth, "ollama") {
		t.Fatal("IsProviderConnected(ollama) = false when explicit models configured, want true")
	}
	cfg.Providers["ollama"].Disabled = true
	if IsProviderConnected(cfg, auth, "ollama") {
		t.Fatal("IsProviderConnected(ollama) = true when Disabled == true, want false")
	}
}

func TestDeletedCustomProviderRejectedWithStaleAuth(t *testing.T) {
	cfg, dataDir := isolateModelEnv(t)
	// Simulate leftover key in auth.json for a removed custom provider "freepi".
	auth := config.AuthStore{"freepi": "stale-key"}
	if IsProviderKnown(cfg, "freepi") {
		t.Fatal("expected deleted custom provider freepi to be unknown")
	}
	if IsProviderConnected(cfg, auth, "freepi") {
		t.Fatal("expected deleted custom provider freepi with stale auth key to be disconnected")
	}

	// Once re-added to cfg.Providers (enabled), it becomes known and connected.
	cfg.Providers = map[string]*config.ProviderConfig{}
	cfg.Providers["freepi"] = &config.ProviderConfig{BaseURL: "https://freepi.example/v1"}
	if !IsProviderKnown(cfg, "freepi") || !IsProviderConnected(cfg, auth, "freepi") {
		t.Fatal("expected configured custom provider freepi with auth key to be connected")
	}

	// Disabling it makes it unknown and disconnected again.
	cfg.Providers["freepi"].Disabled = true
	if IsProviderKnown(cfg, "freepi") || IsProviderConnected(cfg, auth, "freepi") {
		t.Fatal("expected disabled custom provider freepi to be unknown and disconnected")
	}

	// Disabling a built-in preset also makes it unknown/disconnected.
	cfg.Providers["openai"] = &config.ProviderConfig{Disabled: true}
	if IsProviderKnown(cfg, "openai") || IsProviderConnected(cfg, config.AuthStore{"openai": "sk-test"}, "openai") {
		t.Fatal("expected disabled preset openai to be unknown and disconnected")
	}
	_ = dataDir
}

func TestResolveInitialSkipsDeletedOrDisabledCfgModel(t *testing.T) {
	cfg, dataDir := isolateModelEnv(t)
	// Leftover cfg.Model referencing deleted custom provider freepi.
	cfg.Model = config.ModelRef{Provider: "freepi", ID: "deepseek-v4.1-flash"}

	// With no other connected providers, ResolveInitial returns "" instead of dead freepi model.
	if got := ResolveInitial(ResolveOptions{Cfg: cfg, DataDir: dataDir}); got != "" {
		t.Fatalf("expected empty model when cfg.Model references deleted provider and none connected, got %q", got)
	}

	// With a connected preset provider, ResolveInitial falls through to it.
	t.Setenv("GEMINI_API_KEY", "gem-key")
	if got := ResolveInitial(ResolveOptions{Cfg: cfg, DataDir: dataDir}); got != ai.DefaultModelForProvider("gemini") {
		t.Fatalf("expected fallback to connected gemini starter %q, got %q", ai.DefaultModelForProvider("gemini"), got)
	}

	// Disabled preset in cfg.Model is also skipped in favor of connected gemini.
	cfg.Model = config.ModelRef{Provider: "openai", ID: "gpt-4o"}
	cfg.Providers = map[string]*config.ProviderConfig{}
	cfg.Providers["openai"] = &config.ProviderConfig{Disabled: true}
	if got := ResolveInitial(ResolveOptions{Cfg: cfg, DataDir: dataDir}); got != ai.DefaultModelForProvider("gemini") {
		t.Fatalf("expected disabled preset cfg.Model to fall through to gemini, got %q", got)
	}

	// Explicit CLI override (--model) still takes precedence unchanged.
	if got := ResolveInitial(ResolveOptions{Cfg: cfg, DataDir: dataDir, ExplicitModel: "freepi/deepseek-v4.1-flash"}); got != "freepi/deepseek-v4.1-flash" {
		t.Fatalf("expected ExplicitModel override to remain unchanged, got %q", got)
	}
}
