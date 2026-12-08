//go:build !windows

package procenv

import (
	"os"
	"os/exec"
	"syscall"
)

// FindBash returns the POSIX bash binary name.
func FindBash() string { return "bash" }

// FindShell returns $SHELL if set, falling back to FindBash().
func FindShell() string {
	if v := os.Getenv("SHELL"); v != "" {
		return v
	}
	return FindBash()
}

// ProcAttrGroup returns a SysProcAttr placing the child in its own process group.
func ProcAttrGroup() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// PrepareTree places cmd in its own process group so KillTree can terminate
// the entire descendant tree on timeout or cancellation.
func PrepareTree(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = ProcAttrGroup()
}

// ProcessGroup manages a child process tree's lifecycle on POSIX.
type ProcessGroup struct{}

// AssignProcessGroup returns a ProcessGroup handle for a started POSIX command.
func AssignProcessGroup(*exec.Cmd) *ProcessGroup { return &ProcessGroup{} }

// Kill terminates the process group and process.
func (pg *ProcessGroup) Kill(cmd *exec.Cmd) { KillTree(cmd) }

// Release is a no-op on POSIX.
func (pg *ProcessGroup) Release() {}

// KillTree terminates cmd and all processes in its process group.
func KillTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}
