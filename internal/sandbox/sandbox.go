// Package sandbox provides OS-level command execution confinement across
// Linux (bubblewrap with Landlock fallback), macOS (sandbox-exec SBPL), and
// Windows (explicit unsandboxed fallback with warning).
package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Mode selects the OS confinement policy for spawned commands.
type Mode string

const (
	ModeReadOnly         Mode = "read-only"
	ModeWorkspaceWrite   Mode = "workspace-write"
	ModeDangerFullAccess Mode = "danger-full-access"
)

// LandlockHelperArg and LandlockEnvVar coordinate the Linux Landlock child
// re-exec trampoline so parent processes never restrict their own ambient rights.
const (
	LandlockHelperArg = "__sandbox-landlock"
	LandlockEnvVar    = "AFFER_SANDBOX_SPEC"
)

// ValidModes enumerates all supported sandbox mode strings.
var ValidModes = []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeDangerFullAccess}

// ParseMode validates and normalizes a sandbox mode string.
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case string(ModeReadOnly):
		return ModeReadOnly, nil
	case string(ModeWorkspaceWrite):
		return ModeWorkspaceWrite, nil
	case string(ModeDangerFullAccess):
		return ModeDangerFullAccess, nil
	default:
		return "", fmt.Errorf("invalid sandbox mode %q (want one of: read-only, workspace-write, danger-full-access)", s)
	}
}

// Spec describes what command to confine and which OS resources it may reach.
type Spec struct {
	WorkspaceRoot string
	Mode          Mode
	AllowNetwork  bool
	ExtraWritable []string
	Command       string
	Args          []string
}

// ExecSpec holds the rewritten process invocation ready for os/exec.
type ExecSpec struct {
	Program string
	Args    []string
	Env     []string // optional KEY=VALUE additions/overrides
	Backend string   // "bwrap" | "landlock" | "sandbox-exec" | "none"
	Warning string   // one-line advisory when confinement is partial or unavailable
}

// Sandbox transforms a command Spec into a platform-confined ExecSpec.
type Sandbox interface {
	Prepare(ctx context.Context, spec Spec) (execSpec ExecSpec, cleanup func(), err error)
}

type landlockConfig struct {
	WorkspaceRoot string   `json:"workspaceRoot"`
	Mode          Mode     `json:"mode"`
	AllowNetwork  bool     `json:"allowNetwork"`
	ExtraWritable []string `json:"extraWritable,omitempty"`
	ScratchDir    string   `json:"scratchDir,omitempty"`
	Command       string   `json:"command"`
	Args          []string `json:"args,omitempty"`
	ABI           int      `json:"abi"`
}

// OS implements Sandbox for the host operating system with injectable probes
// for deterministic cross-platform testing.
type OS struct {
	GOOS          string
	LookPath      func(string) (string, error)
	ProbeBwrap    func(context.Context, string) error
	ProbeLandlock func() (int, error)
	Executable    func() (string, error)
	TempDir       string
	CacheDirs     func() []string

	bwrapProbeMu  sync.Mutex
	bwrapProbed   bool
	bwrapProbeErr error

	landlockProbeMu  sync.Mutex
	landlockProbed   bool
	landlockABI      int
	landlockProbeErr error
}

var defaultSandbox Sandbox = &OS{}

// Default returns the shared host OS sandbox implementation so bwrap probing
// is cached across calls instead of re-probed on every command.
func Default() Sandbox {
	return defaultSandbox
}

// IsLandlockHelper reports whether argv requests the internal Landlock helper.
func IsLandlockHelper(args []string) bool {
	return len(args) > 0 && args[0] == LandlockHelperArg
}

func noop() {}

// Prepare prepares spec for confined execution under the host OS driver.
func (s *OS) Prepare(ctx context.Context, spec Spec) (ExecSpec, func(), error) {
	if strings.TrimSpace(spec.Command) == "" {
		return ExecSpec{}, noop, errors.New("sandbox: command is required")
	}
	mode := spec.Mode
	if mode == "" {
		mode = ModeWorkspaceWrite
	}
	parsed, err := ParseMode(string(mode))
	if err != nil {
		return ExecSpec{}, noop, err
	}
	spec.Mode = parsed

	if spec.Mode == ModeDangerFullAccess {
		return ExecSpec{
			Program: spec.Command,
			Args:    append([]string(nil), spec.Args...),
			Backend: "none",
		}, noop, nil
	}

	goos := s.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}

	switch goos {
	case "linux":
		return s.prepareLinux(ctx, spec)
	case "darwin":
		return s.prepareDarwin(spec)
	case "windows":
		return ExecSpec{
			Program: spec.Command,
			Args:    append([]string(nil), spec.Args...),
			Backend: "none",
			Warning: "sandbox: OS command sandbox unavailable on Windows; running unsandboxed",
		}, noop, nil
	default:
		return ExecSpec{}, noop, fmt.Errorf("sandbox: refused to run unsandboxed on unsupported OS %q", goos)
	}
}

func (s *OS) lookPathFn() func(string) (string, error) {
	if s.LookPath != nil {
		return s.LookPath
	}
	return exec.LookPath
}

const bwrapProbeTimeout = 5 * time.Second

func (s *OS) probeBwrapFn(ctx context.Context, bwrapPath string) error {
	s.bwrapProbeMu.Lock()
	defer s.bwrapProbeMu.Unlock()
	if s.bwrapProbed {
		return s.bwrapProbeErr
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	var err error
	if s.ProbeBwrap != nil {
		err = s.ProbeBwrap(ctx, bwrapPath)
	} else {
		err = runBwrapProbe(ctx, bwrapPath)
	}
	// Do not permanently latch a probe failure caused by caller cancellation.
	if err != nil && (errors.Is(err, context.Canceled) || (ctx != nil && ctx.Err() != nil)) {
		return err
	}
	s.bwrapProbed = true
	s.bwrapProbeErr = err
	return s.bwrapProbeErr
}

func (s *OS) probeLandlockFn() (int, error) {
	s.landlockProbeMu.Lock()
	defer s.landlockProbeMu.Unlock()
	if s.landlockProbed {
		return s.landlockABI, s.landlockProbeErr
	}
	probe := s.ProbeLandlock
	if probe == nil {
		probe = defaultProbeLandlock
	}
	abi, err := probe()
	s.landlockProbed = true
	s.landlockABI = abi
	s.landlockProbeErr = err
	return s.landlockABI, s.landlockProbeErr
}

func runBwrapProbe(ctx context.Context, bwrapPath string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, bwrapProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, bwrapPath,
		"--ro-bind", "/", "/",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
		"--new-session",
		"--", "true",
	)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func (s *OS) prepareLinux(ctx context.Context, spec Spec) (ExecSpec, func(), error) {
	if err := validateSpecPathsNoNUL(spec); err != nil {
		return ExecSpec{}, noop, err
	}
	lookPath := s.lookPathFn()
	var bwrapReason string
	if bwrapPath, err := lookPath("bwrap"); err == nil {
		if probeErr := s.probeBwrapFn(ctx, bwrapPath); probeErr == nil {
			args, err := BuildBwrapArgs(spec)
			if err != nil {
				return ExecSpec{}, noop, err
			}
			return ExecSpec{
				Program: bwrapPath,
				Args:    args,
				Backend: "bwrap",
			}, noop, nil
		} else {
			bwrapReason = fmt.Sprintf("bwrap unavailable (%v)", probeErr)
		}
	} else {
		bwrapReason = fmt.Sprintf("bwrap not found in PATH (%v)", err)
	}

	abi, llErr := s.probeLandlockFn()
	if llErr != nil || abi < 1 {
		if llErr == nil {
			llErr = fmt.Errorf("unsupported Landlock ABI %d", abi)
		}
		return ExecSpec{}, noop, fmt.Errorf("sandbox refused to run unsandboxed (%s): %s; kernel Landlock unavailable (%w)", spec.Mode, bwrapReason, llErr)
	}

	exeFn := s.Executable
	if exeFn == nil {
		exeFn = os.Executable
	}
	exePath, err := exeFn()
	if err != nil {
		return ExecSpec{}, noop, fmt.Errorf("sandbox: locate executable for Landlock trampoline: %w", err)
	}

	var scratchDir string
	if spec.Mode == ModeWorkspaceWrite {
		dir, mkErr := os.MkdirTemp(s.TempDir, "affer-ll-tmp-*")
		if mkErr != nil {
			return ExecSpec{}, noop, fmt.Errorf("sandbox: create Landlock scratch tmpdir: %w", mkErr)
		}
		scratchDir = dir
	}

	cfg := landlockConfig{
		WorkspaceRoot: resolveHostPath(spec.WorkspaceRoot),
		Mode:          spec.Mode,
		AllowNetwork:  spec.AllowNetwork,
		ExtraWritable: resolveHostPaths(spec.ExtraWritable),
		ScratchDir:    scratchDir,
		Command:       spec.Command,
		Args:          append([]string(nil), spec.Args...),
		ABI:           abi,
	}
	payload, err := json.Marshal(cfg)
	if err != nil {
		if scratchDir != "" {
			_ = os.RemoveAll(scratchDir)
		}
		return ExecSpec{}, noop, fmt.Errorf("sandbox: marshal Landlock spec: %w", err)
	}

	cleanup := noop
	if scratchDir != "" {
		cleanup = func() { _ = os.RemoveAll(scratchDir) }
	}

	var warning string
	if !spec.AllowNetwork && abi < 4 {
		warning = fmt.Sprintf("sandbox: %s; fell back to Landlock ABI v%d (filesystem writes confined, network isolation requires bwrap or Landlock ABI v4+)", bwrapReason, abi)
	}

	env := []string{LandlockEnvVar + "=" + string(payload)}
	if scratchDir != "" {
		env = append(env, "TMPDIR="+scratchDir)
	}
	return ExecSpec{
		Program: exePath,
		Args:    []string{LandlockHelperArg},
		Env:     env,
		Backend: "landlock",
		Warning: warning,
	}, cleanup, nil
}

func (s *OS) prepareDarwin(spec Spec) (ExecSpec, func(), error) {
	sbPath, err := s.lookPathFn()("sandbox-exec")
	if err != nil {
		cand := "/usr/bin/sandbox-exec"
		if _, statErr := os.Stat(cand); statErr == nil {
			sbPath = cand
		} else {
			return ExecSpec{}, noop, fmt.Errorf("sandbox refused to run unsandboxed (%s): sandbox-exec not found (%w)", spec.Mode, err)
		}
	}

	cacheFn := s.CacheDirs
	if cacheFn == nil {
		cacheFn = defaultDarwinCacheDirs
	}
	profileSpec := spec
	if profileSpec.Mode == ModeWorkspaceWrite {
		profileSpec.ExtraWritable = append(append([]string(nil), spec.ExtraWritable...), cacheFn()...)
	}
	profile, err := BuildSBPLProfile(profileSpec)
	if err != nil {
		return ExecSpec{}, noop, err
	}

	f, err := os.CreateTemp(s.TempDir, "affer-sandbox-*.sb")
	if err != nil {
		return ExecSpec{}, noop, fmt.Errorf("sandbox: create SBPL profile file: %w", err)
	}
	profPath := f.Name()
	if _, werr := f.WriteString(profile); werr != nil {
		_ = f.Close()
		_ = os.Remove(profPath)
		return ExecSpec{}, noop, fmt.Errorf("sandbox: write SBPL profile: %w", werr)
	}
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(profPath)
		return ExecSpec{}, noop, fmt.Errorf("sandbox: close SBPL profile: %w", cerr)
	}

	args := make([]string, 0, 3+len(spec.Args))
	args = append(args, "-f", profPath, spec.Command)
	args = append(args, spec.Args...)

	var env []string
	if spec.Mode == ModeWorkspaceWrite {
		// Isolate temp files to /tmp so /var/folders (including test TempDirs)
		// outside WorkspaceRoot stays non-writable under the SBPL policy.
		env = []string{"TMPDIR=/tmp"}
	}
	return ExecSpec{
		Program: sbPath,
		Args:    args,
		Env:     env,
		Backend: "sandbox-exec",
	}, func() { _ = os.Remove(profPath) }, nil
}

func defaultDarwinCacheDirs() []string {
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, "Library", "Caches"))
	}
	if xdg := os.Getenv("XDG_CACHE_HOME"); xdg != "" {
		dirs = append(dirs, xdg)
	}
	if gocache := os.Getenv("GOCACHE"); gocache != "" {
		dirs = append(dirs, gocache)
	}
	return dirs
}

// BuildBwrapArgs produces deterministic bubblewrap CLI flags for Linux
// confinement. Pure builder so table tests work across all host platforms.
func BuildBwrapArgs(spec Spec) ([]string, error) {
	if strings.TrimSpace(spec.Command) == "" {
		return nil, errors.New("sandbox: command is required")
	}
	mode := spec.Mode
	if mode == "" {
		mode = ModeWorkspaceWrite
	}
	parsed, err := ParseMode(string(mode))
	if err != nil {
		return nil, err
	}
	if parsed == ModeDangerFullAccess {
		return nil, errors.New("sandbox: danger-full-access does not use bwrap")
	}
	if err := validateSpecPathsNoNUL(spec); err != nil {
		return nil, err
	}

	ws := resolvePortablePath(spec.WorkspaceRoot)
	if ws == "" {
		ws = resolvePortablePath(".")
	}

	args := []string{
		"--ro-bind", "/", "/",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
		"--die-with-parent",
		"--new-session",
	}
	if !spec.AllowNetwork {
		args = append(args, "--unshare-net")
	}

	switch parsed {
	case ModeWorkspaceWrite:
		seen := map[string]bool{}
		bindRW := func(raw string) {
			p := resolvePortablePath(raw)
			if p == "" || seen[p] {
				return
			}
			// On POSIX, skip missing extra writable paths so bwrap does not fail
			// mount creation for optional cache dirs. Always bind WorkspaceRoot.
			seen[p] = true
			args = append(args, "--bind", p, p)
		}
		bindRW(ws)
		for _, extra := range spec.ExtraWritable {
			p := resolvePortablePath(extra)
			if p == "" || seen[p] {
				continue
			}
			if runtime.GOOS == "linux" {
				if _, statErr := os.Stat(p); statErr != nil {
					continue
				}
			}
			seen[p] = true
			args = append(args, "--bind", p, p)
		}
	case ModeReadOnly:
		// If the workspace lives under /tmp (common in tests), overlay a
		// read-only bind after --tmpfs /tmp so reads inside workspace succeed
		// while host /tmp remains isolated and workspace writes stay blocked.
		if ws == "/tmp" || strings.HasPrefix(ws, "/tmp/") {
			args = append(args, "--ro-bind", ws, ws)
		}
	}

	args = append(args, "--", spec.Command)
	args = append(args, spec.Args...)
	return args, nil
}

// BuildSBPLProfile renders an Apple Seatbelt (sandbox-exec) SBPL profile.
// Marked deprecated-but-working: Apple deprecated sandbox-exec upstream, yet
// SBPL remains functional on macOS and is still what OpenAI Codex CLI ships.
func BuildSBPLProfile(spec Spec) (string, error) {
	if strings.TrimSpace(spec.Command) == "" {
		return "", errors.New("sandbox: command is required")
	}
	mode := spec.Mode
	if mode == "" {
		mode = ModeWorkspaceWrite
	}
	parsed, err := ParseMode(string(mode))
	if err != nil {
		return "", err
	}
	if parsed == ModeDangerFullAccess {
		return "", errors.New("sandbox: danger-full-access does not use SBPL")
	}

	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString(";; deprecated-but-working: Apple deprecated sandbox-exec upstream, yet SBPL remains functional on macOS and is what Codex CLI ships.\n")
	b.WriteString("(deny default)\n")
	b.WriteString("(allow process-fork)\n")
	b.WriteString("(allow process-exec)\n")
	b.WriteString("(allow signal (target self))\n")
	b.WriteString("(allow sysctl-read)\n")
	b.WriteString("(allow mach-lookup)\n")
	b.WriteString("(allow file-read*)\n")
	b.WriteString("(allow file-write*\n")
	b.WriteString("  (literal \"/dev/null\")\n")
	b.WriteString("  (literal \"/dev/zero\")\n")
	b.WriteString("  (literal \"/dev/dtracehelper\"))\n")

	if parsed == ModeWorkspaceWrite {
		var writable []string
		seen := map[string]bool{}
		add := func(p string) {
			p = resolvePortablePath(p)
			if p == "" || seen[p] {
				return
			}
			if strings.ContainsAny(p, "\x00\n\r") {
				return
			}
			seen[p] = true
			writable = append(writable, p)
		}
		if ws := spec.WorkspaceRoot; ws != "" {
			if err := validateSBPLPath("workspace", ws); err != nil {
				return "", err
			}
			if strings.TrimSpace(ws) != "" {
				add(ws)
			}
		}
		add("/tmp")
		add("/private/tmp")
		for _, extra := range spec.ExtraWritable {
			if err := validateSBPLPath("extra writable", extra); err != nil {
				return "", err
			}
			add(extra)
		}
		if len(writable) > 0 {
			b.WriteString("(allow file-write*\n")
			for i, w := range writable {
				if i == len(writable)-1 {
					fmt.Fprintf(&b, "  (subpath \"%s\"))\n", escapeSBPLString(w))
				} else {
					fmt.Fprintf(&b, "  (subpath \"%s\")\n", escapeSBPLString(w))
				}
			}
		}
	}

	if spec.AllowNetwork {
		b.WriteString("(allow network*)\n")
	} else {
		b.WriteString("(deny network*)\n")
	}
	return b.String(), nil
}

func validateSpecPathsNoNUL(spec Spec) error {
	if strings.ContainsRune(spec.WorkspaceRoot, '\x00') {
		return errors.New("sandbox: workspace path contains NUL byte")
	}
	for _, extra := range spec.ExtraWritable {
		if strings.ContainsRune(extra, '\x00') {
			return errors.New("sandbox: extra writable path contains NUL byte")
		}
	}
	return nil
}

func validateSBPLPath(label, p string) error {
	if strings.ContainsRune(p, '\x00') {
		return fmt.Errorf("sandbox: %s path contains NUL byte", label)
	}
	if strings.ContainsAny(p, "\n\r") {
		return fmt.Errorf("sandbox: %s path contains newline character", label)
	}
	return nil
}

func escapeSBPLString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, "\r", `\r`)
	s = strings.ReplaceAll(s, "\t", `\t`)
	return s
}

func resolvePortablePath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	// Preserve synthetic POSIX paths when running cross-platform table tests on Windows.
	if runtime.GOOS == "windows" && strings.HasPrefix(trimmed, "/") {
		return path.Clean(trimmed)
	}
	return resolveHostPath(trimmed)
}

func resolveHostPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	return evalSymlinksOrClean(abs)
}

func resolveHostPaths(paths []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range paths {
		rp := resolveHostPath(p)
		if rp != "" && !seen[rp] {
			seen[rp] = true
			out = append(out, rp)
		}
	}
	return out
}

func evalSymlinksOrClean(abs string) string {
	cur := filepath.Clean(abs)
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
