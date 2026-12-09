package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func buildSimulatedHome(tb testing.TB) string {
	tb.Helper()
	home := tb.TempDir()
	mkFile := func(rel string) {
		tb.Helper()
		full := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("package main\n"), 0o644); err != nil {
			tb.Fatal(err)
		}
	}

	// Heavy Windows / POSIX profile debris.
	for i := 0; i < 40; i++ {
		mkFile(fmt.Sprintf("AppData/Local/Temp/pkg%d/noise.go", i))
		mkFile(fmt.Sprintf("OneDrive/Docs/f%d.go", i))
		mkFile(fmt.Sprintf("OneDrive - Acme/Sync/f%d.go", i))
		mkFile(fmt.Sprintf("scoop/apps/tool%d/current/main.go", i))
		mkFile(fmt.Sprintf(".android/cache/d%d/file.go", i))
		mkFile(fmt.Sprintf("go/pkg/mod/lib%d/lib.go", i))
	}

	// Deep subtree exceeding depth 5.
	mkFile("Work/a/b/c/d/e/f/too_deep.go")

	// Shallow project files at depth 2-3.
	mkFile("Documents/app/main.go")
	mkFile("src/util.go")
	return home
}

func TestGlobSimulatedHomeSkipsDebrisAndEmitsNarrowingNote(t *testing.T) {
	home := buildSimulatedHome(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	ctx := &Context{Root: home}
	reg := NewRegistry()

	start := time.Now()
	res := reg.Run(ctx, "glob", `{"pattern":"**/*.go"}`)
	elapsed := time.Since(start)

	if res.IsErr {
		t.Fatalf("glob failed: %s", res.Output)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("simulated $HOME glob too slow: %s", elapsed)
	}
	if !strings.Contains(res.Output, "Documents/app/main.go") || !strings.Contains(res.Output, "src/util.go") {
		t.Fatalf("expected shallow project files in output:\n%s", res.Output)
	}
	for _, banned := range []string{"AppData", "OneDrive", "scoop", ".android", "go/pkg", "too_deep.go"} {
		if strings.Contains(res.Output, banned) {
			t.Errorf("glob leaked skipped/deep entry %q:\n%s", banned, res.Output)
		}
	}
	if !strings.Contains(res.Output, "$HOME/broad-root safety caps applied") {
		t.Fatalf("expected broad-root narrowing note in output:\n%s", res.Output)
	}
}

func BenchmarkGlobSimulatedHome(b *testing.B) {
	home := buildSimulatedHome(b)
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)

	ctx := &Context{Root: home}
	reg := NewRegistry()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := reg.Run(ctx, "glob", `{"pattern":"**/*.go"}`)
		if res.IsErr || !strings.Contains(res.Output, "Documents/app/main.go") {
			b.Fatalf("unexpected glob result: err=%v out=%s", res.IsErr, res.Output)
		}
	}
}
