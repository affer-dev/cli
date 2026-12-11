//go:build !windows

package tui

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBackupProjectInstructions_RejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "AFFER.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := backupProjectInstructions(fifo)
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("backupProjectInstructions on FIFO err = %v, want not a regular file", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("backupProjectInstructions blocked on FIFO")
	}
}
