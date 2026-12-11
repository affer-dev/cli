//go:build !windows

package cli

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/config"
)

func TestConfigEditHelpers_RejectFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "affer.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	c := New(IO{}, nil)
	done1 := make(chan error, 1)
	go func() {
		done1 <- c.writeConfigKeys(fifo, configKeyUpdate{Key: "default_model", Value: "gpt-5"})
	}()
	select {
	case err := <-done1:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("writeConfigKeys on FIFO err = %v, want not a regular file", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("writeConfigKeys blocked on FIFO")
	}

	done2 := make(chan error, 1)
	go func() {
		done2 <- config.RemoveKey(fifo, []string{"mcpServers", "demo"})
	}()
	select {
	case err := <-done2:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("removeKeyInFile on FIFO err = %v, want not a regular file", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("removeKeyInFile blocked on FIFO")
	}
}
