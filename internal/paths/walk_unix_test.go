//go:build !windows

package paths

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestDirWalkersSkipNonRegularFIFO(t *testing.T) {
	root := t.TempDir()
	reg := filepath.Join(root, "normal.txt")
	if err := os.WriteFile(reg, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(root, "pipe.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}

	w := DefaultWalker()

	// parallelDirWalk (MaxDepth == 0 on non-git dir)
	var parSeen []string
	if err := w.Walk(context.Background(), WalkRequest{Root: root}, func(e WalkEntry) error {
		parSeen = append(parSeen, e.Rel)
		return nil
	}); err != nil {
		t.Fatalf("parallelDirWalk: %v", err)
	}
	for _, rel := range parSeen {
		if rel == "pipe.fifo" {
			t.Fatalf("parallelDirWalk emitted non-regular FIFO: %v", parSeen)
		}
	}

	// breadthFirstDirWalk (MaxDepth == 2 -> shallow walk)
	var bfsSeen []string
	if err := w.Walk(context.Background(), WalkRequest{Root: root, MaxDepth: 2}, func(e WalkEntry) error {
		bfsSeen = append(bfsSeen, e.Rel)
		return nil
	}); err != nil {
		t.Fatalf("breadthFirstDirWalk: %v", err)
	}
	for _, rel := range bfsSeen {
		if rel == "pipe.fifo" {
			t.Fatalf("breadthFirstDirWalk emitted non-regular FIFO: %v", bfsSeen)
		}
	}
}
