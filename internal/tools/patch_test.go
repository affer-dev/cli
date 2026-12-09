package tools

import (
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
