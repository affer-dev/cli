package tools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadDirectoryHintAndPreview(t *testing.T) {
	ctx, dir := newTestCtx(t)
	sub := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(filepath.Join(sub, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "alpha.go"), []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "beta.go"), []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := run(t, ctx, "read", `{"path":"pkg"}`)
	if !res.IsErr {
		t.Fatalf("expected error reading directory, got %+v", res)
	}
	if !strings.Contains(res.Output, "ls") || !strings.Contains(res.Output, "nested/") || !strings.Contains(res.Output, "alpha.go") {
		t.Fatalf("expected ls hint and entry preview, got %q", res.Output)
	}

	emptyDir := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	emptyRes := run(t, ctx, "read", `{"path":"empty"}`)
	if !emptyRes.IsErr || !strings.Contains(emptyRes.Output, "ls") || !strings.Contains(emptyRes.Output, "empty") {
		t.Fatalf("expected empty directory ls hint, got %+v", emptyRes)
	}
}

func TestReadPaginationMetadata(t *testing.T) {
	ctx, dir := newTestCtx(t)
	var b strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&b, "line-%d\n", i)
	}
	if err := os.WriteFile(filepath.Join(dir, "paginated.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	res := run(t, ctx, "read", `{"path":"paginated.txt","offset":2,"limit":3}`)
	if res.IsErr {
		t.Fatal(res.Output)
	}
	if !strings.Contains(res.Output, "[showing lines 2-4 of 11; use offset=5 limit=3") {
		t.Fatalf("missing or malformed pagination metadata: %q", res.Output)
	}
	if !strings.Contains(res.Output, "Continue with read offset=5") {
		t.Fatalf("missing continuation offset hint: %q", res.Output)
	}
}

func TestEditMultipleMatchLineNumbersAndNearMatchDiagnostic(t *testing.T) {
	ctx, dir := newTestCtx(t)

	// 1. Multiple matches report 1-based line numbers up to 8.
	multiPath := filepath.Join(dir, "multi.txt")
	var multi strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&multi, "target()\nother-%d\n", i)
	}
	if err := os.WriteFile(multiPath, []byte(multi.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, ctx, "read", `{"path":"multi.txt"}`)
	res := run(t, ctx, "edit", `{"path":"multi.txt","oldText":"target()","newText":"updated()"}`)
	if !res.IsErr {
		t.Fatalf("expected ambiguous edit to fail, got %+v", res)
	}
	for _, want := range []string{"10 times", "at lines 1, 3, 5, 7, 9, 11, 13, 15, ...", "replaceAll"} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("expected %q in multi-match error, got %q", want, res.Output)
		}
	}

	// 2. Near-match recovery reports line number, snippet, indentation/CRLF drift, and never mutates.
	driftPath := filepath.Join(dir, "drift.txt")
	orig := "header\r\n    func computeValue() int {\r\n        return 42\r\n    }\r\n"
	if err := os.WriteFile(driftPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, ctx, "read", `{"path":"drift.txt"}`)
	driftRes := run(t, ctx, "edit", `{"path":"drift.txt","oldText":"func computeValue() int {\n    return 43\n}","newText":"func computeValue() int {\n    return 99\n}"}`)
	if !driftRes.IsErr {
		t.Fatalf("expected failed match on indentation drift, got %+v", driftRes)
	}
	if !strings.Contains(driftRes.Output, "line 2") || !strings.Contains(driftRes.Output, "indentation/whitespace drift") || !strings.Contains(driftRes.Output, "CRLF") {
		t.Fatalf("expected near-match line, indentation drift, and CRLF note, got %q", driftRes.Output)
	}
	after, _ := os.ReadFile(driftPath)
	if string(after) != orig {
		t.Fatalf("failed edit mutated file on disk: %q", string(after))
	}
}

func TestLsDepthSortingSizesAndGitIgnore(t *testing.T) {
	ctx, dir := newTestCtx(t)
	if err := os.MkdirAll(filepath.Join(dir, "zdir", "sub", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "afile.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "zdir", "mid.txt"), []byte("mid"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "zdir", "sub", "deep", "leaf.txt"), []byte("leaf"), 0o644); err != nil {
		t.Fatal(err)
	}

	// depth=2 includes zdir/sub/ and zdir/mid.txt, omits deep/leaf.txt, sorts dirs before files, shows sizes.
	res := run(t, ctx, "ls", `{"depth":2}`)
	if res.IsErr {
		t.Fatal(res.Output)
	}
	zIdx := strings.Index(res.Output, "zdir/")
	aIdx := strings.Index(res.Output, "afile.txt (5 B)")
	if zIdx < 0 || aIdx < 0 || zIdx > aIdx {
		t.Fatalf("expected zdir/ sorted before afile.txt (5 B), got:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "sub/") || !strings.Contains(res.Output, "mid.txt (3 B)") {
		t.Fatalf("expected depth=2 entries, got:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "leaf.txt") {
		t.Fatalf("depth=2 should not include depth=4 leaf.txt:\n%s", res.Output)
	}

	// depth=1 omits depth=2 children.
	res1 := run(t, ctx, "ls", `{"depth":1}`)
	if res1.IsErr || strings.Contains(res1.Output, "mid.txt") || !strings.Contains(res1.Output, "zdir/") {
		t.Fatalf("depth=1 output wrong:\n%s", res1.Output)
	}

	// Respects .gitignore via pruneWalk when in a git repo.
	if _, err := exec.LookPath("git"); err == nil {
		if out, err := exec.Command("git", "init", "--quiet", dir).CombinedOutput(); err == nil {
			_ = os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.txt\n"), 0o644)
			_ = os.WriteFile(filepath.Join(dir, "ignored.txt"), []byte("secret"), 0o644)
			lsGit := run(t, ctx, "ls", `{"depth":1}`)
			if lsGit.IsErr || strings.Contains(lsGit.Output, "ignored.txt") {
				t.Fatalf("ls did not respect .gitignore: %q", lsGit.Output)
			}
		} else {
			t.Logf("git init skipped: %s", out)
		}
	}
}

func TestGrepCompactEmptyOutputAndGlobSortedCap(t *testing.T) {
	ctx, dir := newTestCtx(t)
	if err := os.WriteFile(filepath.Join(dir, "sample.txt"), []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resContent := run(t, ctx, "grep", `{"pattern":"nope_xyz"}`)
	if resContent.IsErr || resContent.Output != `[0 matches for "nope_xyz"]` {
		t.Fatalf("expected compact empty grep output, got %+v", resContent)
	}
	resFiles := run(t, ctx, "grep", `{"pattern":"nope_xyz","output_mode":"files"}`)
	if resFiles.IsErr || resFiles.Output != `[0 matches for "nope_xyz"]` {
		t.Fatalf("expected compact empty grep files output, got %+v", resFiles)
	}

	// Verify glob stable sorted output and total count note when >100 matches.
	for i := 0; i < 105; i++ {
		name := fmt.Sprintf("f-%03d.dat", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	globRes := run(t, ctx, "glob", `{"pattern":"*.dat"}`)
	if globRes.IsErr || !strings.Contains(globRes.Output, "[showing first 100 of 105 matches") {
		t.Fatalf("expected glob truncation note for 105 matches, got %q", globRes.Output)
	}
	lines := strings.Split(globRes.Output, "\n")
	if len(lines) != 101 || !strings.HasSuffix(lines[0], "f-000.dat") || !strings.HasSuffix(lines[99], "f-099.dat") {
		t.Fatalf("glob output not stably sorted or capped at 100: len=%d first=%q", len(lines), lines[0])
	}
}

func TestFilesystemToolSchemasPopulated(t *testing.T) {
	reg := NewRegistry()
	for _, name := range []string{"read", "write", "edit", "patch", "glob", "grep", "ls"} {
		def, ok := reg.Get(name)
		if !ok {
			t.Fatalf("missing tool %q", name)
		}
		if strings.TrimSpace(def.Description) == "" {
			t.Errorf("tool %q has empty description", name)
		}
		props, _ := def.Params["properties"].(map[string]any)
		if len(props) == 0 {
			t.Errorf("tool %q has no parameter properties", name)
		}
		for k, raw := range props {
			m, _ := raw.(map[string]any)
			if strings.TrimSpace(fmt.Sprint(m["description"])) == "" {
				t.Errorf("tool %q param %q missing description", name, k)
			}
		}
	}
}
