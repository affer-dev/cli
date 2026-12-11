//go:build !windows

package agent

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestFileContentHash_SkipsFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	done := make(chan bool, 1)
	go func() {
		_, ok := fileContentHash(dir, "pipe.fifo")
		done <- ok
	}()

	select {
	case ok := <-done:
		if ok {
			t.Fatalf("expected ok=false for FIFO")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("fileContentHash blocked on FIFO")
	}
}
