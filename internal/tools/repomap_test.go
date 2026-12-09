package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepoMapToolIsReadOnlyAndRefreshes(t *testing.T) {

	root := t.TempDir()
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/t\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package main\nfunc BootServer() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "helper.go"), []byte("package sub\nfunc SubHelper() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := &Context{
		Root:      root,
		DataDir:   dataDir,
		MapBudget: 1000,
	}
	reg := NewRegistry()

	res := reg.Run(ctx, "repomap", `{}`)
	if res.IsErr {
		t.Fatalf("repomap failed: %s", res.Output)
	}
	if !strings.Contains(res.Output, "BootServer") || !strings.Contains(res.Output, "SubHelper") {
		t.Fatalf("expected both symbols in repomap output:\n%s", res.Output)
	}

	resScoped := reg.Run(ctx, "repomap", `{"path":"sub","budget":600}`)
	if resScoped.IsErr {
		t.Fatalf("scoped repomap failed: %s", resScoped.Output)
	}
	if !strings.Contains(resScoped.Output, "SubHelper") || strings.Contains(resScoped.Output, "BootServer") {
		t.Fatalf("expected only scoped subdir symbols:\n%s", resScoped.Output)
	}
}

func TestRepoMapEnforcesCanReadPath(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "public.go"), []byte("package main\nfunc PublicAPI() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secrets", "vault.go"), []byte("package secrets\nfunc SecretKey() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := &Context{
		Root:      root,
		DataDir:   dataDir,
		MapBudget: 1000,
		CanReadPath: func(p string) bool {
			return !strings.Contains(filepath.ToSlash(p), "/secrets")
		},
	}
	res := NewRegistry().Run(ctx, "repomap", `{}`)
	if res.IsErr {
		t.Fatalf("repomap failed: %s", res.Output)
	}
	if !strings.Contains(res.Output, "PublicAPI") {
		t.Fatalf("expected PublicAPI in repomap output:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "SecretKey") || strings.Contains(res.Output, "secrets/vault.go") {
		t.Fatalf("repomap leaked denied path:\n%s", res.Output)
	}
}

func TestRepoMapDefaultDataDirFallbackPopulatesCache(t *testing.T) {
	xdgData := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdgData)

	if got := defaultDataDirFallback(); got == "" {
		t.Fatal("defaultDataDirFallback() returned empty string")
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc MainEntry() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := &Context{
		Root:      root,
		MapBudget: 1000,
	}
	res := NewRegistry().Run(ctx, "repomap", `{}`)
	if res.IsErr {
		t.Fatalf("repomap failed: %s", res.Output)
	}
	if !strings.Contains(res.Output, "MainEntry") {
		t.Fatalf("expected MainEntry in output:\n%s", res.Output)
	}

	cacheDir := filepath.Join(defaultDataDirFallback(), "index")
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("expected repomap cache dir at %s: %v", cacheDir, err)
	}
	if len(entries) == 0 {
		t.Fatalf("expected at least one cache file in %s", cacheDir)
	}
}

func TestRepoMapSymbolTool(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/symtool\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "engine.go"), []byte("package main\ntype Engine struct{}\nfunc StartEngine() *Engine { return &Engine{} }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "caller.go"), []byte("package main\nfunc Run() { _ = StartEngine() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := &Context{
		Root:      root,
		DataDir:   dataDir,
		MapBudget: 1000,
	}
	reg := NewRegistry()

	// Exact symbol lookup.
	res := reg.Run(ctx, "repomap", `{"symbol":"StartEngine"}`)
	if res.IsErr {
		t.Fatalf("repomap symbol lookup failed: %s", res.Output)
	}
	if !strings.Contains(res.Output, "StartEngine") || !strings.Contains(res.Output, "engine.go") {
		t.Fatalf("expected StartEngine definition in output:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "[repomap symbol:") {
		t.Fatalf("expected symbol lookup footer in output:\n%s", res.Output)
	}

	// Missing symbol returns clean non-error message.
	miss := reg.Run(ctx, "repomap", `{"symbol":"DoesNotExistSymbolXYZ"}`)
	if miss.IsErr {
		t.Fatalf("missing symbol should not error: %s", miss.Output)
	}
	if !strings.Contains(miss.Output, "no symbols matching") {
		t.Fatalf("expected clean no-match message, got:\n%s", miss.Output)
	}
}
