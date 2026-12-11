//go:build !windows

package paths

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestLoadGitIgnoreFileSkipsFIFOWithoutBlocking(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), ".gitignore")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	done := make(chan []gitIgnoreRule, 1)
	go func() {
		done <- loadGitIgnoreFile(fifo)
	}()
	select {
	case rules := <-done:
		if rules != nil {
			t.Fatalf("expected nil rules for FIFO, got %+v", rules)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("loadGitIgnoreFile blocked on FIFO")
	}
}
