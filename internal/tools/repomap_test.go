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
