//go:build !windows

package index

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestGraphReadersSkipFIFOWithoutBlocking(t *testing.T) {
	repo := t.TempDir()
	gitDir := filepath.Join(repo, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	headFIFO := filepath.Join(gitDir, "HEAD")
	if err := syscall.Mkfifo(headFIFO, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	goModFIFO := filepath.Join(repo, "go.mod")
	if err := syscall.Mkfifo(goModFIFO, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = readGitHead(context.Background(), repo)
		_ = readGoModulePath(repo)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("graph readers blocked on FIFO")
	}
}
