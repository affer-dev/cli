package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAuthFileModeEnforced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	write(t, path, `{"anthropic": "sk-1"}`)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := LoadAuth(path)
	if err != nil {
		t.Fatalf("LoadAuth: %v", err)
	}
	if store["anthropic"] != "sk-1" {
		t.Errorf("store = %v", store)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode after load = %o, want 600", info.Mode().Perm())
	}
}

func TestAuthSaveMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	if err := SaveAuth(path, AuthStore{"groq": "gk-1", "openrouter": "or-1"}); err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", info.Mode().Perm())
	}
	store, err := LoadAuth(path)
	if err != nil {
		t.Fatalf("LoadAuth: %v", err)
	}
	if store["groq"] != "gk-1" || store["openrouter"] != "or-1" {
		t.Errorf("store = %v", store)
	}
}

func testConfig() *Config {
	cfg := NewDefault()
	cfg.Providers = map[string]*ProviderConfig{
		"anthropic":  {Type: ProviderAnthropic, APIKey: "literal-anthropic"},
		"corp-relay": {Type: ProviderOpenAICompatible, APIKey: "literal-relay"},
		"gemini":     {Type: ProviderGemini},
		"groq":       {Type: ProviderOpenAICompatible},
	}
	return cfg
}

func TestResolveKeyPriority(t *testing.T) {
	cfg := testConfig()
	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")

	// 1. AFFER_<PROVIDER>_API_KEY wins over everything.
	t.Setenv("AFFER_ANTHROPIC_API_KEY", "affer-env")
	t.Setenv("ANTHROPIC_API_KEY", "preset-env")
	if err := SaveAuth(authPath, AuthStore{"anthropic": "auth-key"}); err != nil {
		t.Fatal(err)
	}
	auth, _ := LoadAuth(authPath)
	r := ResolveKey("anthropic", cfg, auth, authPath)
	if r.Key != "affer-env" || r.Literal {
		t.Errorf("got %+v, want affer-env", r)
	}

	// 2. preset env beats auth.json and literal.
	t.Setenv("AFFER_ANTHROPIC_API_KEY", "")
	r = ResolveKey("anthropic", cfg, auth, authPath)
	if r.Key != "preset-env" || r.Literal {
		t.Errorf("got %+v, want preset-env", r)
	}

	// 3. auth.json beats literal config apiKey.
	t.Setenv("ANTHROPIC_API_KEY", "")
	r = ResolveKey("anthropic", cfg, auth, authPath)
	if r.Key != "auth-key" || r.Literal {
		t.Errorf("got %+v, want auth-key", r)
	}

	// 4. literal config apiKey last, flagged.
	r = ResolveKey("corp-relay", cfg, auth, authPath)
	if r.Key != "literal-relay" || !r.Literal {
		t.Errorf("got %+v, want literal-relay with Literal=true", r)
	}

	// 5. gemini checks GEMINI_API_KEY then GOOGLE_API_KEY.
	t.Setenv("GEMINI_API_KEY", "g1")
	if r := ResolveKey("gemini", cfg, nil, authPath); r.Key != "g1" {
		t.Errorf("got %+v", r)
	}
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "g2")
	if r := ResolveKey("gemini", cfg, nil, authPath); r.Key != "g2" {
		t.Errorf("got %+v", r)
	}
	t.Setenv("GOOGLE_API_KEY", "")

	// 6. provider type fallback: a provider named "relay" typed
	// openai-compatible resolves via OPENAI_API_KEY.
	cfg.Providers["relay-typed"] = &ProviderConfig{Type: ProviderOpenAICompatible}
	t.Setenv("OPENAI_API_KEY", "openai-env")
	if r := ResolveKey("relay-typed", cfg, nil, authPath); r.Key != "openai-env" {
		t.Errorf("got %+v", r)
	}
	t.Setenv("OPENAI_API_KEY", "")

	// 7. nothing available: empty result.
	if r := ResolveKey("groq", cfg, nil, authPath); r.Key != "" || r.Literal {
		t.Errorf("got %+v", r)
	}
}

func TestResolveKeyEnvNameNormalization(t *testing.T) {
	cfg := testConfig()
	t.Setenv("AFFER_CORP_RELAY_API_KEY", "normalized")
	r := ResolveKey("corp-relay", cfg, nil, "")
	if r.Key != "normalized" {
		t.Errorf("got %+v, want AFFER_CORP_RELAY_API_KEY", r)
	}
}

func TestResolveKeyReportsMalformedAuthStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(`{"broken":`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := ResolveKey("anthropic", NewDefault(), nil, path)
	if r.Err == nil || r.Key != "" {
		t.Fatalf("malformed auth store was silently ignored: %+v", r)
	}
}

func TestLoadAuthRejectsOversizedAndHandlesMissing(t *testing.T) {
	dir := t.TempDir()

	// Missing file returns empty store without error.
	empty, err := LoadAuth(filepath.Join(dir, "missing.json"))
	if err != nil || len(empty) != 0 {
		t.Fatalf("missing auth file = (%v, %v), want empty store and nil err", empty, err)
	}

	// Oversized (>1 MiB) auth.json must be rejected cleanly.
	hugePath := filepath.Join(dir, "huge-auth.json")
	payload := `{"openai":"` + strings.Repeat("a", maxAuthFileBytes+16) + `"}`
	if err := os.WriteFile(hugePath, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAuth(hugePath); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("expected size-limit error for oversized auth.json, got %v", err)
	}
}

func TestLoadAuthRejectsSymlinkWithoutChmod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink mode test skipped on windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(target, []byte(`{"anthropic":"sk-1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "auth.json")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Skipf("os.Symlink unavailable: %v", err)
	}

	if _, err := LoadAuth(linkPath); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("LoadAuth(symlink) err = %v, want not a regular file error", err)
	}

	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o644 {
		t.Fatalf("symlink target mode mutated to %o, want 644", perm)
	}
}

func TestResolveKeyConfigAPIKeyEnvExpansion(t *testing.T) {
	cfg := NewDefault()
	cfg.Providers = map[string]*ProviderConfig{
		"freepi": {
			Type:   ProviderOpenAICompatible,
			APIKey: "${FREEPI_API_KEY}",
		},
		"literal-prov": {
			Type:   ProviderOpenAICompatible,
			APIKey: "sk-literal-value",
		},
	}

	// Ensure preset/provider env vars don't shadow config.apiKey.
	t.Setenv("AFFER_FREEPI_API_KEY", "")
	t.Setenv("AFFER_LITERAL_PROV_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")

	// 1. Unset ${VAR} returns empty result (not the literal "${FREEPI_API_KEY}").
	t.Setenv("FREEPI_API_KEY", "")
	r := ResolveKey("freepi", cfg, nil, "")
	if r.Key != "" || r.Literal || r.Err != nil {
		t.Fatalf("unset ${FREEPI_API_KEY}: got %+v, want empty ResolveResult", r)
	}

	// 2. Set ${VAR} expands to env value with Literal == false.
	t.Setenv("FREEPI_API_KEY", "sk-freepi-secret")
	r = ResolveKey("freepi", cfg, nil, "")
	if r.Key != "sk-freepi-secret" || r.Literal || r.Err != nil {
		t.Fatalf("set ${FREEPI_API_KEY}: got %+v, want Key=sk-freepi-secret Literal=false", r)
	}

	// 3. Literal key without ${VAR} still sets Literal == true.
	r = ResolveKey("literal-prov", cfg, nil, "")
	if r.Key != "sk-literal-value" || !r.Literal || r.Err != nil {
		t.Fatalf("literal apiKey: got %+v, want Key=sk-literal-value Literal=true", r)
	}
}
