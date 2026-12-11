//go:build !windows

package eval

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

func isProcessAlive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	// On Linux, syscall.Kill(pid, 0) returns nil for zombie (Z) or dead (X)
	// processes awaiting parent/subreaper waitpid. Check /proc/<pid>/stat when
	// available so already-terminated zombies are not mistaken for running orphans.
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		s := string(raw)
		if idx := strings.LastIndexByte(s, ')'); idx >= 0 && idx+2 < len(s) {
			state := s[idx+2]
			if state == 'Z' || state == 'X' || state == 'x' {
				return false
			}
		}
	}
	return true
}

func forceKillProcess(pid int) {
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
