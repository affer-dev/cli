package tools

import (
	"bytes"
	"context"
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

func TestGrepValidationAndContextWindows(t *testing.T) {
	dir := t.TempDir()
	sample := strings.Join([]string{
		"line 1 alpha",
		"line 2 MATCH_A",
		"line 3 beta",
		"line 4 MATCH_B",
		"line 5 gamma",
		"line 6 delta",
		"line 7 MATCH_C",
		"line 8 epsilon",
	}, "\n") + "\n"
	samplePath := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(samplePath, []byte(sample), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	ctx := &Context{Root: dir}

	// 1. Invalid include glob fails fast with IsErr.
	resBadInc := reg.Run(ctx, "grep", `{"pattern":"MATCH","include":"["}`)
	if !resBadInc.IsErr || !strings.Contains(resBadInc.Output, "invalid include glob") {
		t.Fatalf("expected invalid include glob error, got IsErr=%v Output=%q", resBadInc.IsErr, resBadInc.Output)
	}

	// 2. Invalid output_mode fails fast with IsErr.
	for _, badMode := range []string{"file", "counts", "json"} {
		resBadMode := reg.Run(ctx, "grep", fmt.Sprintf(`{"pattern":"MATCH","output_mode":%q}`, badMode))
		if !resBadMode.IsErr || !strings.Contains(resBadMode.Output, "invalid output_mode") {
			t.Fatalf("mode %q: expected invalid output_mode error, got IsErr=%v Output=%q", badMode, resBadMode.IsErr, resBadMode.Output)
		}
	}

	// 3. Overlapping -B/-A context windows with head_limit preserve exact : / - delimiters.
	resCtx := reg.Run(ctx, "grep", `{"pattern":"MATCH_","before_context":1,"after_context":1,"head_limit":2}`)
	if resCtx.IsErr {
		t.Fatalf("grep with context failed: %s", resCtx.Output)
	}
	wantLines := []string{
		samplePath + "-1-line 1 alpha",
		samplePath + ":2:line 2 MATCH_A",
		samplePath + "-3-line 3 beta",
		samplePath + ":4:line 4 MATCH_B",
		samplePath + "-5-line 5 gamma",
		"[showing first 2 of 3 matching lines across 1 files; narrow path/include or increase head_limit]",
	}
	gotLines := strings.Split(strings.TrimSuffix(resCtx.Output, "\n"), "\n")
	if len(gotLines) != len(wantLines) {
		t.Fatalf("context output lines mismatch:\ngot (%d):\n%s\nwant (%d):\n%s",
			len(gotLines), resCtx.Output, len(wantLines), strings.Join(wantLines, "\n"))
	}
	for i := range wantLines {
		if gotLines[i] != wantLines[i] {
			t.Errorf("line %d = %q, want %q", i, gotLines[i], wantLines[i])
		}
	}
}

func TestReadSearchFileEmptyNormalOversized(t *testing.T) {
	dir := t.TempDir()

	// Empty file.
	emptyPath := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	gotEmpty, err := readSearchFile(context.Background(), emptyPath)
	if err != nil || len(gotEmpty) != 0 {
		t.Fatalf("empty file: len=%d err=%v", len(gotEmpty), err)
	}

	// Normal multi-chunk file (> 64 KiB) reads identically and preallocates.
	payload := bytes.Repeat([]byte("hello search buffer line\n"), 4000) // ~100 KiB
	normalPath := filepath.Join(dir, "normal.txt")
	if err := os.WriteFile(normalPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	gotNormal, err := readSearchFile(context.Background(), normalPath)
	if err != nil {
		t.Fatalf("normal file err: %v", err)
	}
	if !bytes.Equal(gotNormal, payload) {
		t.Fatalf("normal file mismatch: len=%d want=%d", len(gotNormal), len(payload))
	}

	// Oversized file (> maxToolFileBytes) returns safety error.
	overPath := filepath.Join(dir, "oversized.bin")
	f, err := os.Create(overPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxToolFileBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	if _, err := readSearchFile(context.Background(), overPath); err == nil || !strings.Contains(err.Error(), "safety limit") {
		t.Fatalf("expected safety limit error, got %v", err)
	}
}

func TestGrepDirectorySkipsOversizedFileWhileSingleFileErrors(t *testing.T) {
	dir := t.TempDir()

	// Sibling file with matches.
	sibling := filepath.Join(dir, "match.go")
	if err := os.WriteFile(sibling, []byte("package demo\nconst NeedleToken = 42\nconst NeedleToken2 = 99\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Sparse oversized file (> maxToolFileBytes).
	overPath := filepath.Join(dir, "huge.dat")
	f, err := os.Create(overPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxToolFileBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	reg := NewRegistry()
	ctx := &Context{Root: dir}

	// 1. Directory grep in content, files, and count modes skips oversized file cleanly.
	for _, mode := range []string{"content", "files", "count"} {
		res := reg.Run(ctx, "grep", fmt.Sprintf(`{"pattern":"NeedleToken","output_mode":%q}`, mode))
		if res.IsErr {
			t.Fatalf("mode=%s: unexpected IsErr=true: %s", mode, res.Output)
		}
		if !strings.Contains(res.Output, "[skipped 1 oversized file(s) exceeding") {
			t.Fatalf("mode=%s: expected skipped oversized file note, got:\n%s", mode, res.Output)
		}
		switch mode {
		case "content":
			if !strings.Contains(res.Output, "NeedleToken = 42") {
				t.Fatalf("mode=content: missing match from sibling file:\n%s", res.Output)
			}
		case "files":
			if !strings.Contains(res.Output, "match.go") {
				t.Fatalf("mode=files: missing match.go:\n%s", res.Output)
			}
		case "count":
			if !strings.Contains(res.Output, "2 matches") {
				t.Fatalf("mode=count: expected 2 matches, got:\n%s", res.Output)
			}
		}
	}

	// 2. Single-file grep targeting the oversized file directly still errors with safety limit message.
	singleRes := reg.Run(ctx, "grep", `{"pattern":"NeedleToken","path":"huge.dat"}`)
	if !singleRes.IsErr {
		t.Fatalf("single-file grep on oversized file: expected IsErr=true, got output:\n%s", singleRes.Output)
	}
	if !strings.Contains(singleRes.Output, "safety limit") {
		t.Fatalf("single-file grep on oversized file: expected safety limit message, got:\n%s", singleRes.Output)
	}
}
