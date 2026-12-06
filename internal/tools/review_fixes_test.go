//go:build !windows

package tools

import (
	"os"
	"path/filepath"
	"testing"
)

// When removing a move's source fails, the rollback must also remove the
// already-written destination instead of leaving a duplicate file behind.
func TestPatchMoveRollbackRemovesDestination(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can remove files from read-only dirs")
	}
	ctx, dir := newTestCtx(t)
	ro := filepath.Join(dir, "ro")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(ro, "src.txt")
	os.WriteFile(src, []byte("s\n"), 0o644)
	markFileRead(t, ctx, src)
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(ro, 0o755)
	res := run(t, ctx, "patch", `{"patch_text":"*** Begin Patch\n*** Update File: ro/src.txt\n*** Move to: dst.txt\n*** End Patch"}`)
	if !res.IsErr {
		t.Fatalf("expected failure, got %s", res.Output)
	}
	if _, err := os.Stat(filepath.Join(dir, "dst.txt")); !os.IsNotExist(err) {
		t.Fatalf("destination left behind after rollback (err=%v)", err)
	}
	if b, _ := os.ReadFile(src); string(b) != "s\n" {
		t.Fatalf("source changed: %q", b)
	}
}
