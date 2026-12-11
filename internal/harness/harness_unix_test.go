//go:build !windows

package harness

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReadHarnessFileSkipsFIFOWithoutBlocking(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "AGENTS.md")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	done := make(chan bool, 1)
	go func() {
		_, ok := readHarnessFile(fifo)
		done <- ok
	}()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("expected readHarnessFile to skip FIFO")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("readHarnessFile blocked on FIFO")
	}
}
