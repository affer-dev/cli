package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func noteTestFileRead(t *testing.T, ctx *Context, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	ctx.noteRead(path, info.ModTime().UnixNano())
}

func TestPatchSingleBlankLineOperationsAndAmbiguity(t *testing.T) {
	t.Run("delete single blank line", func(t *testing.T) {
		root := t.TempDir()
		p := filepath.Join(root, "doc.txt")
		if err := os.WriteFile(p, []byte("a\n\nb\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := &Context{Root: root}
		noteTestFileRead(t, ctx, p)
		patch := "*** Begin Patch\n*** Update File: doc.txt\n@@\n-\n*** End Patch\n"
		if _, err := ApplyPatch(ctx, patch); err != nil {
			t.Fatalf("ApplyPatch delete blank: %v", err)
		}
		got, _ := os.ReadFile(p)
		if string(got) != "a\nb\n" {
			t.Fatalf("got %q, want %q", string(got), "a\nb\n")
		}
	})

	t.Run("replace single blank line", func(t *testing.T) {
		root := t.TempDir()
		p := filepath.Join(root, "doc.txt")
		if err := os.WriteFile(p, []byte("a\n\nb\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := &Context{Root: root}
		noteTestFileRead(t, ctx, p)
		patch := "*** Begin Patch\n*** Update File: doc.txt\n@@\n-\n+hello\n*** End Patch\n"
		if _, err := ApplyPatch(ctx, patch); err != nil {
			t.Fatalf("ApplyPatch replace blank: %v", err)
		}
		got, _ := os.ReadFile(p)
		if string(got) != "a\nhello\nb\n" {
			t.Fatalf("got %q, want %q", string(got), "a\nhello\nb\n")
		}
	})

	t.Run("insert single blank line", func(t *testing.T) {
		root := t.TempDir()
		p := filepath.Join(root, "doc.txt")
		if err := os.WriteFile(p, []byte("a\nb\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := &Context{Root: root}
		noteTestFileRead(t, ctx, p)
		patch := "*** Begin Patch\n*** Update File: doc.txt\n@@ a\n+\n*** End Patch\n"
		if _, err := ApplyPatch(ctx, patch); err != nil {
			t.Fatalf("ApplyPatch insert blank: %v", err)
		}
		got, _ := os.ReadFile(p)
		if string(got) != "a\n\nb\n" {
			t.Fatalf("got %q, want %q", string(got), "a\n\nb\n")
		}
	})

	t.Run("ambiguous multiple blank lines rejected", func(t *testing.T) {
		root := t.TempDir()
		p := filepath.Join(root, "doc.txt")
		if err := os.WriteFile(p, []byte("a\n\nb\n\nc\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := &Context{Root: root}
		noteTestFileRead(t, ctx, p)
		patch := "*** Begin Patch\n*** Update File: doc.txt\n@@\n-\n*** End Patch\n"
		if _, err := ApplyPatch(ctx, patch); err == nil || !strings.Contains(err.Error(), "matches 2 times") {
			t.Fatalf("expected ambiguity error for 2 blank lines, got %v", err)
		}
	})
}

func TestPatchRefusesOverwritingDanglingSymlink(t *testing.T) {
	root := t.TempDir()
	danglingAdd := filepath.Join(root, "dangling-add.txt")
	if err := os.Symlink(filepath.Join(root, "nonexistent-target"), danglingAdd); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	ctx := &Context{Root: root}
	addPatch := "*** Begin Patch\n*** Add File: dangling-add.txt\n+hello\n*** End Patch\n"
	if _, err := ApplyPatch(ctx, addPatch); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("Add File over dangling symlink err = %v, want already exists", err)
	}

	src := filepath.Join(root, "src.txt")
	if err := os.WriteFile(src, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noteTestFileRead(t, ctx, src)
	danglingMove := filepath.Join(root, "dangling-move.txt")
	if err := os.Symlink(filepath.Join(root, "nonexistent-target-2"), danglingMove); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	movePatch := "*** Begin Patch\n*** Update File: src.txt\n*** Move to: dangling-move.txt\n@@\n-hello\n+world\n*** End Patch\n"
	if _, err := ApplyPatch(ctx, movePatch); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("Move to over dangling symlink err = %v, want already exists", err)
	}
}

func TestParsePatchRejectsDuplicateMoveTo(t *testing.T) {
	patch := "*** Begin Patch\n*** Update File: a.txt\n*** Move to: b.txt\n*** Move to: c.txt\n@@\n-old\n+new\n*** End Patch\n"
	if _, err := ParsePatchText(patch); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate Move to error, got %v", err)
	}
}

func TestPatchPreservesUnifiedDiffTrailingAnchor(t *testing.T) {
	dir := t.TempDir()
	src := strings.Join([]string{
		"package demo",
		"",
		"func First() int {",
		"\treturn 1",
		"}",
		"",
		"func Second() int {",
		"\treturn 1",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "demo.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	// Both functions have identical body "return 1"; the unified-diff trailing
	// anchor "func Second() int {" must disambiguate the second hunk.
	patch := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: demo.go",
		"@@ -7,3 +7,3 @@ func Second() int {",
		"-\treturn 1",
		"+\treturn 2",
		"*** End Patch",
	}, "\n")

	ctx := &Context{Root: dir}
	noteTestFileRead(t, ctx, filepath.Join(dir, "demo.go"))
	if _, err := ApplyPatch(ctx, patch); err != nil {
		t.Fatalf("ApplyPatch failed: %v", err)
	}
	gotBytes, err := os.ReadFile(filepath.Join(dir, "demo.go"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, "func First() int {\n\treturn 1\n}") {
		t.Fatalf("First() should be unchanged:\n%s", got)
	}
	if !strings.Contains(got, "func Second() int {\n\treturn 2\n}") {
		t.Fatalf("Second() was not updated:\n%s", got)
	}
}

func TestPatchAnchorWhitespaceFuzzMatching(t *testing.T) {
	dir := t.TempDir()
	src := "package demo\n\n\tfunc IndentedTarget() int {   \n\t\treturn 10\n\t}\n"
	if err := os.WriteFile(filepath.Join(dir, "fuzz.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	// Anchor has trimmed leading/trailing whitespace relative to the file line.
	patch := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: fuzz.go",
		"@@ func IndentedTarget() int {",
		"-\t\treturn 10",
		"+\t\treturn 20",
		"*** End Patch",
	}, "\n")

	ctx := &Context{Root: dir}
	noteTestFileRead(t, ctx, filepath.Join(dir, "fuzz.go"))
	if _, err := ApplyPatch(ctx, patch); err != nil {
		t.Fatalf("ApplyPatch with whitespace-fuzzed anchor failed: %v", err)
	}
	gotBytes, err := os.ReadFile(filepath.Join(dir, "fuzz.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotBytes), "return 20") {
		t.Fatalf("expected updated return value, got:\n%s", string(gotBytes))
	}
}

func TestPatchMissingAnchorIncludesWiderNearestRegionDiagnostics(t *testing.T) {
	dir := t.TempDir()
	var lines []string
	for i := 1; i <= 15; i++ {
		if i == 8 {
			lines = append(lines, "func ComputeTotalAmount(items []int) int {")
		} else {
			lines = append(lines, fmt.Sprintf("// line %02d context", i))
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "calc.go"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: calc.go",
		"@@ -8,2 +8,2 @@ func ComputeTotalAmount(items []string) int {",
		"-// line 09 context",
		"+// updated",
		"*** End Patch",
	}, "\n")

	ctx := &Context{Root: dir}
	noteTestFileRead(t, ctx, filepath.Join(dir, "calc.go"))
	_, err := ApplyPatch(ctx, patch)
	if err == nil {
		t.Fatal("expected error for missing anchor")
	}
	msg := err.Error()
	if !strings.Contains(msg, "patch anchor") || !strings.Contains(msg, "nearest region in calc.go:") {
		t.Fatalf("expected nearest region diagnostics in missing anchor error, got:\n%s", msg)
	}
	// Verify ±4 window around line 8 includes lines 4..12.
	for _, want := range []string{"4: // line 04 context", "8: func ComputeTotalAmount(items []int) int {", "12: // line 12 context"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("missing widened ±4 line %q in diagnostic:\n%s", want, msg)
		}
	}
}

func TestApplyPatchFuzzLevel2PreservesIndentationAndCRLF(t *testing.T) {
	t.Run("tab_and_nested_indentation_preserved", func(t *testing.T) {
		ctx, dir := newTestCtx(t)
		p := filepath.Join(dir, "calc.go")
		orig := "package calc\n\nfunc Eval(ok bool) int {\n\tif ok {\n\t\treturn 1\n\t}\n\treturn 0\n}\n"
		if err := os.WriteFile(p, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = run(t, ctx, "read", `{"path":"calc.go"}`)

		// Space-indented hunk against a tab-indented Go file.
		patchText := strings.Join([]string{
			"*** Begin Patch",
			"*** Update File: calc.go",
			"@@",
			"     if ok {",
			"-        return 1",
			"+        return 42",
			"     }",
			"*** End Patch",
		}, "\n")
		out, err := ApplyPatch(ctx, patchText)
		if err != nil {
			t.Fatalf("ApplyPatch failed: %v\n%s", err, out)
		}
		gotBytes, _ := os.ReadFile(p)
		got := string(gotBytes)
		want := "package calc\n\nfunc Eval(ok bool) int {\n\tif ok {\n\t\treturn 42\n\t}\n\treturn 0\n}\n"
		if got != want {
			t.Fatalf("indentation not preserved:\ngot:  %q\nwant: %q", got, want)
		}
	})

	t.Run("crlf_and_tab_preserved_on_fuzz_level_2", func(t *testing.T) {
		ctx, dir := newTestCtx(t)
		p := filepath.Join(dir, "win.go")
		orig := "package win\r\n\r\nfunc Run(x int) int {\r\n\tv := x + 1\r\n\treturn v\r\n}\r\n"
		if err := os.WriteFile(p, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = run(t, ctx, "read", `{"path":"win.go"}`)

		patchText := strings.Join([]string{
			"*** Begin Patch",
			"*** Update File: win.go",
			"@@",
			"-    v := x + 1",
			"+    v := x * 3",
			"     return v",
			"*** End Patch",
		}, "\n")
		if _, err := ApplyPatch(ctx, patchText); err != nil {
			t.Fatalf("ApplyPatch CRLF failed: %v", err)
		}
		gotBytes, _ := os.ReadFile(p)
		got := string(gotBytes)
		want := "package win\r\n\r\nfunc Run(x int) int {\r\n\tv := x * 3\r\n\treturn v\r\n}\r\n"
		if got != want {
			t.Fatalf("CRLF/tab not preserved:\ngot:  %q\nwant: %q", got, want)
		}
	})

	t.Run("ambiguous_fuzz_level_2_still_errors_with_lines", func(t *testing.T) {
		ctx, dir := newTestCtx(t)
		p := filepath.Join(dir, "dup.go")
		orig := "package dup\n\nfunc A() int {\n\treturn 1\n}\n\nfunc B() int {\n\treturn 1\n}\n"
		if err := os.WriteFile(p, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = run(t, ctx, "read", `{"path":"dup.go"}`)

		patchText := strings.Join([]string{
			"*** Begin Patch",
			"*** Update File: dup.go",
			"@@",
			"-    return 1",
			"+    return 2",
			"*** End Patch",
		}, "\n")
		_, err := ApplyPatch(ctx, patchText)
		if err == nil {
			t.Fatalf("expected ambiguity error on duplicate fuzz-level-2 match")
		}
		if !strings.Contains(err.Error(), "matches 2 times") || !strings.Contains(err.Error(), "lines 4, 8") {
			t.Fatalf("unexpected ambiguity error: %v", err)
		}
		got, _ := os.ReadFile(p)
		if string(got) != orig {
			t.Fatalf("file modified despite ambiguity error")
		}
	})
}

func TestApplyPatchRejectsOversizedFilesOnUpdateMoveDeleteAndMultiFile(t *testing.T) {
	oldMax := maxEditFileBytes
	maxEditFileBytes = 64
	t.Cleanup(func() { maxEditFileBytes = oldMax })

	bigContent := strings.Repeat("a", 128) + "\n"
	smallContent := "hello\nworld\n"

	t.Run("update rejects oversized file", func(t *testing.T) {
		root := t.TempDir()
		p := filepath.Join(root, "big.txt")
		if err := os.WriteFile(p, []byte(bigContent), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := &Context{Root: root}
		noteTestFileRead(t, ctx, p)
		patch := "*** Begin Patch\n*** Update File: big.txt\n@@\n-" + strings.Repeat("a", 128) + "\n+short\n*** End Patch\n"
		if _, err := ApplyPatch(ctx, patch); err == nil || !strings.Contains(err.Error(), "safety limit") {
			t.Fatalf("expected safety limit error on update, got %v", err)
		}
		got, _ := os.ReadFile(p)
		if string(got) != bigContent {
			t.Fatalf("oversized file was modified on disk")
		}
	})

	t.Run("move rejects oversized file", func(t *testing.T) {
		root := t.TempDir()
		p := filepath.Join(root, "big.txt")
		dst := filepath.Join(root, "moved.txt")
		if err := os.WriteFile(p, []byte(bigContent), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := &Context{Root: root}
		noteTestFileRead(t, ctx, p)
		patch := "*** Begin Patch\n*** Update File: big.txt\n*** Move to: moved.txt\n*** End Patch\n"
		if _, err := ApplyPatch(ctx, patch); err == nil || !strings.Contains(err.Error(), "safety limit") {
			t.Fatalf("expected safety limit error on move, got %v", err)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("source file should remain on disk: %v", err)
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatalf("destination file should not exist: %v", err)
		}
	})

	t.Run("delete rejects oversized file", func(t *testing.T) {
		root := t.TempDir()
		p := filepath.Join(root, "big.txt")
		if err := os.WriteFile(p, []byte(bigContent), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := &Context{Root: root}
		noteTestFileRead(t, ctx, p)
		patch := "*** Begin Patch\n*** Delete File: big.txt\n*** End Patch\n"
		if _, err := ApplyPatch(ctx, patch); err == nil || !strings.Contains(err.Error(), "safety limit") {
			t.Fatalf("expected safety limit error on delete, got %v", err)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("oversized file should remain on disk after rejected delete: %v", err)
		}
	})

	t.Run("multi-file patch leaves earlier valid file untouched when later file is oversized", func(t *testing.T) {
		root := t.TempDir()
		smallPath := filepath.Join(root, "small.txt")
		bigPath := filepath.Join(root, "big.txt")
		if err := os.WriteFile(smallPath, []byte(smallContent), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bigPath, []byte(bigContent), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := &Context{Root: root}
		noteTestFileRead(t, ctx, smallPath)
		noteTestFileRead(t, ctx, bigPath)
		patch := strings.Join([]string{
			"*** Begin Patch",
			"*** Update File: small.txt",
			"@@",
			"-hello",
			"+HELLO",
			"*** Delete File: big.txt",
			"*** End Patch",
			"",
		}, "\n")
		if _, err := ApplyPatch(ctx, patch); err == nil || !strings.Contains(err.Error(), "safety limit") {
			t.Fatalf("expected safety limit error on multi-file patch, got %v", err)
		}
		gotSmall, _ := os.ReadFile(smallPath)
		if string(gotSmall) != smallContent {
			t.Fatalf("small.txt was modified despite rejected multi-file patch: got %q", string(gotSmall))
		}
		if _, err := os.Stat(bigPath); err != nil {
			t.Fatalf("big.txt was deleted despite rejected multi-file patch: %v", err)
		}
	})
}
