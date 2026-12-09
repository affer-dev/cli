package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLsShallowEmptyDirsGitIgnoreAndCap(t *testing.T) {
	dir := t.TempDir()
	// Minimal .git directory activates .gitignore filtering without spawning git.
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*.log\n!keep.log\nbuild/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"empty_dir", "build", "src"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"drop.log":      "ignored",
		"keep.log":      "kept",
		"build/out.bin": "ignored dir",
		"src/main.go":   "package main\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx := &Context{Root: dir}
	reg := NewRegistry()
	res := reg.Run(ctx, "ls", `{"depth":2}`)
	if res.IsErr {
		t.Fatalf("ls failed: %s", res.Output)
	}
	for _, want := range []string{"empty_dir/", "keep.log", "src/", "main.go"} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("ls missing %q:\n%s", want, res.Output)
		}
	}
	for _, forbidden := range []string{"drop.log", "build/", "out.bin"} {
		if strings.Contains(res.Output, forbidden) {
			t.Fatalf("ls leaked ignored entry %q:\n%s", forbidden, res.Output)
		}
	}

	// Verify 1,000-entry cap stops early cleanly.
	bigDir := t.TempDir()
	for i := 0; i < 1050; i++ {
		if err := os.WriteFile(filepath.Join(bigDir, fmt.Sprintf("f_%04d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	resCap := reg.Run(&Context{Root: bigDir}, "ls", `{"depth":1}`)
	if resCap.IsErr {
		t.Fatalf("ls cap failed: %s", resCap.Output)
	}
	if !strings.Contains(resCap.Output, "[1000-entry cap]") {
		t.Fatalf("expected 1000-entry cap marker in ls output")
	}
}

func TestGrepEarlyStopAndDeterministicOrder(t *testing.T) {
	dir := t.TempDir()
	for d := 0; d < 12; d++ {
		sub := filepath.Join(dir, fmt.Sprintf("pkg_%02d", d))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < 50; f++ {
			var sb strings.Builder
			fmt.Fprintf(&sb, "package pkg_%02d\n", d)
			for l := 0; l < 5; l++ {
				fmt.Fprintf(&sb, "// COMMON_MARKER line %d\n", l)
			}
			if d < 5 && f == 0 {
				sb.WriteString("const RARE_MARKER = 42\n")
			}
			if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f_%02d.go", f)), []byte(sb.String()), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	ctx := &Context{Root: dir}
	reg := NewRegistry()

	// Rare pattern should match all 5 files accurately.
	rare := reg.Run(ctx, "grep", `{"pattern":"RARE_MARKER","output_mode":"files"}`)
	if rare.IsErr || len(strings.Split(strings.TrimSpace(rare.Output), "\n")) != 5 {
		t.Fatalf("expected 5 files for RARE_MARKER, got:\n%s", rare.Output)
	}

	// Common pattern in content mode with head_limit=20 should be deterministic across runs and stop early.
	c1 := reg.Run(ctx, "grep", `{"pattern":"COMMON_MARKER","head_limit":20}`)
	c2 := reg.Run(ctx, "grep", `{"pattern":"COMMON_MARKER","head_limit":20}`)
	if c1.IsErr || c2.IsErr {
		t.Fatalf("grep content failed: %s / %s", c1.Output, c2.Output)
	}
	if c1.Output != c2.Output {
		t.Fatalf("parallel grep content output not deterministic")
	}
	if !strings.Contains(c1.Output, "showing first 20 of ") {
		t.Fatalf("expected truncation footer in grep content:\n%s", c1.Output)
	}

	// Common pattern in files mode with head_limit=10 should stop early at 500+ files.
	f1 := reg.Run(ctx, "grep", `{"pattern":"COMMON_MARKER","output_mode":"files","head_limit":10}`)
	if f1.IsErr || !strings.Contains(f1.Output, "showing first 10 of ") {
		t.Fatalf("expected truncation footer in grep files:\n%s", f1.Output)
	}
}

func buildSyntheticWalkRepo(b *testing.B, dirs, filesPerDir int) string {
	b.Helper()
	root := b.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.tmp\nignored_out/\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "empty_sub"), 0o755); err != nil {
		b.Fatal(err)
	}
	body := strings.Repeat("func processItem(id int) int { return id * 2 }\n", 80)
	for d := 0; d < dirs; d++ {
		sub := filepath.Join(root, fmt.Sprintf("mod_%02d", d))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			b.Fatal(err)
		}
		for f := 0; f < filesPerDir; f++ {
			content := body
			if d == dirs/2 && f == 0 {
				content += "const UNIQUE_BENCH_NEEDLE = true\n"
			}
			if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("file_%02d.go", f)), []byte(content), 0o644); err != nil {
				b.Fatal(err)
			}
		}
	}
	return root
}

func BenchmarkGrepRarePattern(b *testing.B) {
	root := buildSyntheticWalkRepo(b, 20, 10)
	ctx := &Context{Root: root}
	reg := NewRegistry()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := reg.Run(ctx, "grep", `{"pattern":"UNIQUE_BENCH_NEEDLE"}`)
		if res.IsErr || !strings.Contains(res.Output, "UNIQUE_BENCH_NEEDLE") {
			b.Fatalf("grep failed: %s", res.Output)
		}
	}
}

func BenchmarkLsShallowGitRepo(b *testing.B) {
	root := buildSyntheticWalkRepo(b, 20, 10)
	ctx := &Context{Root: root}
	reg := NewRegistry()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := reg.Run(ctx, "ls", `{"depth":2}`)
		if res.IsErr || !strings.Contains(res.Output, "empty_sub/") {
			b.Fatalf("ls failed: %s", res.Output)
		}
	}
}
