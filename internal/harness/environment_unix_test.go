//go:build !windows

package harness

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestFindGitDir_SkipsFIFO(t *testing.T) {
	dir := t.TempDir()
	dotGit := filepath.Join(dir, ".git")
	if err := syscall.Mkfifo(dotGit, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	done := make(chan string, 1)
	go func() {
		done <- findGitDir(dir)
	}()

	select {
	case got := <-done:
		if got != "" {
			t.Fatalf("findGitDir on FIFO .git = %q, want empty", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("findGitDir blocked on FIFO .git")
	}
}
