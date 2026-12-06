package context

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestImportCycleIsNotReexpanded(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.md"), []byte("A\n@b.md\n@b.md"), 0o644)
	os.WriteFile(filepath.Join(dir, "b.md"), []byte("B\n@a.md\n@a.md"), 0o644)
	out, _ := ExpandImports("@a.md", dir, 10)
	if n := strings.Count(out, "A"); n > 1 {
		t.Fatalf("a.md expanded %d times (cycle not detected), %d bytes", n, len(out))
	}
	if !strings.Contains(out, "circular import") {
		t.Fatalf("expected circular import note: %q", out)
	}
}

func TestImportAllowsDotDotPrefixedNames(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "..notes.md"), []byte("dotted"), 0o644)
	out, _ := ExpandImports("@..notes.md", dir, 2)
	if !strings.Contains(out, "dotted") {
		t.Fatalf("..notes.md is inside the boundary: %q", out)
	}
}
