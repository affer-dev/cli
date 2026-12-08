//go:build linux

package sandbox

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	llFSReadRights = uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_DIR)

	llFSWriteBase = uint64(unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR |
		unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
		unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM)

	llFSNonDirRights = uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE |
		unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_TRUNCATE)
)

func defaultProbeLandlock() (int, error) {
	r0, _, errno := unix.Syscall(
		unix.SYS_LANDLOCK_CREATE_RULESET,
		0,
		0,
		uintptr(unix.LANDLOCK_CREATE_RULESET_VERSION),
	)
	if errno != 0 {
		return 0, errno
	}
	return int(r0), nil
}

// RunLandlockHelperFromEnv restricts the current child process using Linux
// Landlock and execs the wrapped shell command. It never returns on success.
func RunLandlockHelperFromEnv() int {
	raw := os.Getenv(LandlockEnvVar)
	_ = os.Unsetenv(LandlockEnvVar)
	if raw == "" {
		fmt.Fprintln(os.Stderr, "sandbox: missing Landlock helper configuration")
		return 126
	}
	var cfg landlockConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: decode Landlock configuration: %v\n", err)
		return 126
	}
	if err := applyLandlockAndExec(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: %v\n", err)
		return 126
	}
	return 0
}

func landlockHandledFSForABI(abi int) uint64 {
	fs := llFSReadRights | llFSWriteBase
	if abi >= 2 {
		fs |= unix.LANDLOCK_ACCESS_FS_REFER
	}
	if abi >= 3 {
		fs |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	return fs
}

func applyLandlockAndExec(cfg landlockConfig) error {
	abi, err := defaultProbeLandlock()
	if err != nil {
		return fmt.Errorf("Landlock unavailable: %w", err)
	}
	if cfg.ABI > 0 && cfg.ABI < abi {
		abi = cfg.ABI
	}

	runtime.LockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("prctl PR_SET_NO_NEW_PRIVS: %w", err)
	}

	fsHandled := landlockHandledFSForABI(abi)
	var netHandled uint64
	attrSize := uintptr(8)
	if abi >= 4 && !cfg.AllowNetwork {
		netHandled = unix.LANDLOCK_ACCESS_NET_BIND_TCP | unix.LANDLOCK_ACCESS_NET_CONNECT_TCP
		attrSize = 16
	}
	attr := unix.LandlockRulesetAttr{
		Handled_access_fs:  fsHandled,
		Handled_access_net: netHandled,
	}
	rfd, _, errno := unix.Syscall(
		unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&attr)),
		attrSize,
		0,
	)
	if errno != 0 {
		return fmt.Errorf("landlock_create_ruleset: %w", errno)
	}
	rulesetFD := int(rfd)
	defer unix.Close(rulesetFD)

	if err := addLandlockRule(rulesetFD, "/", llFSReadRights); err != nil {
		return fmt.Errorf("landlock read rule on /: %w", err)
	}
	// Permit shell redirections to /dev/null even in read-only mode (write-only;
	// read access is already inherited from "/", and truncate is not requested).
	_ = addLandlockRule(rulesetFD, "/dev/null", landlockDevNullRights())

	if cfg.Mode == ModeWorkspaceWrite {
		writable := make([]string, 0, 2+len(cfg.ExtraWritable))
		if cfg.WorkspaceRoot != "" {
			writable = append(writable, cfg.WorkspaceRoot)
		}
		if cfg.ScratchDir != "" {
			writable = append(writable, cfg.ScratchDir)
		}
		writable = append(writable, cfg.ExtraWritable...)
		for _, target := range writable {
			info, statErr := os.Stat(target)
			if statErr != nil {
				continue
			}
			rights := fsHandled
			if !info.IsDir() {
				rights &= llFSNonDirRights
			}
			if err := addLandlockRule(rulesetFD, target, rights); err != nil {
				return fmt.Errorf("landlock write rule on %s: %w", target, err)
			}
		}
	}

	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(rulesetFD), 0, 0); errno != 0 {
		return fmt.Errorf("landlock_restrict_self: %w", errno)
	}

	resolvedCmd, err := exec.LookPath(cfg.Command)
	if err != nil {
		return fmt.Errorf("command %q not found: %w", cfg.Command, err)
	}

	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, LandlockEnvVar+"=") {
			continue
		}
		if cfg.ScratchDir != "" && strings.HasPrefix(entry, "TMPDIR=") {
			continue
		}
		env = append(env, entry)
	}
	if cfg.ScratchDir != "" {
		env = append(env, "TMPDIR="+cfg.ScratchDir)
	}

	argv := append([]string{cfg.Command}, cfg.Args...)
	if err := syscall.Exec(resolvedCmd, argv, env); err != nil {
		return fmt.Errorf("exec %s: %w", resolvedCmd, err)
	}
	return nil
}

func addLandlockRule(rulesetFD int, path string, allowed uint64) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	rule := unix.LandlockPathBeneathAttr{
		Allowed_access: allowed,
		Parent_fd:      int32(fd),
	}
	_, _, errno := unix.Syscall6(
		unix.SYS_LANDLOCK_ADD_RULE,
		uintptr(rulesetFD),
		uintptr(unix.LANDLOCK_RULE_PATH_BENEATH),
		uintptr(unsafe.Pointer(&rule)),
		0, 0, 0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}

// landlockDevNullRights returns the Landlock access mask permitted on /dev/null:
// write-only access (LANDLOCK_ACCESS_FS_WRITE_FILE), without truncate.
func landlockDevNullRights() uint64 {
	return uint64(unix.LANDLOCK_ACCESS_FS_WRITE_FILE)
}
