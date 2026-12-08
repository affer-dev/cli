//go:build windows

package procenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func isWindowsAppsStub(p string) bool {
	sl := strings.ToLower(filepath.ToSlash(p))
	return strings.Contains(sl, "/windowsapps/bash.exe") || strings.HasSuffix(sl, "/system32/bash.exe")
}

// FindBash locates Git Bash or MSYS64 bash.exe on Windows, avoiding the
// WindowsApps/System32 WSL stub.
func FindBash() string {
	if gitPath, err := exec.LookPath("git"); err == nil {
		root := filepath.Dir(filepath.Dir(gitPath))
		for _, sub := range []string{filepath.Join("bin", "bash.exe"), filepath.Join("usr", "bin", "bash.exe")} {
			cand := filepath.Join(root, sub)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand
			}
		}
	}
	var cands []string
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		cands = append(cands, filepath.Join(pf, "Git", "bin", "bash.exe"), filepath.Join(pf, "Git", "usr", "bin", "bash.exe"))
	}
	if pf86 := os.Getenv("ProgramFiles(x86)"); pf86 != "" {
		cands = append(cands, filepath.Join(pf86, "Git", "bin", "bash.exe"), filepath.Join(pf86, "Git", "usr", "bash.exe"))
	}
	if la := os.Getenv("LocalAppData"); la != "" {
		cands = append(cands, filepath.Join(la, "Programs", "Git", "bin", "bash.exe"))
	}
	if up := os.Getenv("UserProfile"); up != "" {
		cands = append(cands, filepath.Join(up, "scoop", "apps", "git", "current", "bin", "bash.exe"))
	}
	if pd := os.Getenv("ProgramData"); pd != "" {
		cands = append(cands, filepath.Join(pd, "chocolatey", "lib", "git", "tools", "bin", "bash.exe"))
	}
	cands = append(cands,
		`C:\Program Files\Git\bin\bash.exe`,
		`C:\Program Files\Git\usr\bin\bash.exe`,
		`C:\Program Files (x86)\Git\bin\bash.exe`,
		`C:\msys64\usr\bin\bash.exe`,
	)
	for _, cand := range cands {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	if p, err := exec.LookPath("bash.exe"); err == nil && !isWindowsAppsStub(p) {
		return p
	}
	return "bash.exe"
}

// FindShell returns $SHELL if set and not a WindowsApps stub, else FindBash().
func FindShell() string {
	if v := os.Getenv("SHELL"); v != "" && !isWindowsAppsStub(v) {
		return v
	}
	return FindBash()
}

// ProcAttrGroup configures CREATE_NEW_PROCESS_GROUP on Windows; full process
// tree lifecycle is managed by a Job Object in AssignProcessGroup.
func ProcAttrGroup() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

// PrepareTree places cmd in a new Windows process group.
func PrepareTree(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = ProcAttrGroup()
}

// ProcessGroup manages a Windows Job Object with KILL_ON_JOB_CLOSE.
type ProcessGroup struct {
	mu  sync.Mutex
	job windows.Handle
}

// AssignProcessGroup attaches a started Windows process to a Job Object.
func AssignProcessGroup(cmd *exec.Cmd) *ProcessGroup {
	pg := &ProcessGroup{}
	if cmd == nil || cmd.Process == nil {
		return pg
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return pg
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return pg
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return pg
	}
	defer windows.CloseHandle(proc)
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		_ = windows.CloseHandle(job)
		return pg
	}
	pg.job = job
	return pg
}

// Kill terminates the Job Object (or falls back to taskkill /F /T).
func (pg *ProcessGroup) Kill(cmd *exec.Cmd) {
	if pg != nil {
		pg.mu.Lock()
		job := pg.job
		pg.job = 0
		pg.mu.Unlock()
		if job != 0 {
			_ = windows.TerminateJobObject(job, 1)
			_ = windows.CloseHandle(job)
			return
		}
	}
	KillTree(cmd)
}

// Release closes the Job Object handle without terminating.
func (pg *ProcessGroup) Release() {
	if pg == nil {
		return
	}
	pg.mu.Lock()
	job := pg.job
	pg.job = 0
	pg.mu.Unlock()
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}

// KillTree terminates cmd and its descendant processes via taskkill /F /T.
func KillTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	_ = cmd.Process.Kill()
}
