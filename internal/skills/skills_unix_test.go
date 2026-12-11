//go:build !windows

package skills

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestParseSkillFileSkipsFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "SKILL.md")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	done := make(chan bool, 1)
	go func() {
		_, ok := parseSkillFile(dir, fifo, "project")
		done <- ok
	}()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("expected parseSkillFile to skip FIFO")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parseSkillFile blocked on FIFO")
	}
}
