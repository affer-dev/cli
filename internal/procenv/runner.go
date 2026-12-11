package procenv

import (
	"context"
	"os"
	"os/exec"
	"strings"

	"github.com/affer-dev/affer/internal/sandbox"
)

// Spec describes a shell command or interactive shell process to prepare.
type Spec struct {
	// ShellPath overrides the shell binary. Empty defaults to FindBash()
	// (or FindShell() when UseLoginShell is true).
	ShellPath     string
	UseLoginShell bool
	// ShellArgs are inserted before "-c" (or passed directly when Command == "").
	ShellArgs []string
	// Command is passed as "-c <Command>". When empty, launches the bare shell
	// (used by persistentShell).
	Command string
	// Dir sets cmd.Dir when non-empty.
	Dir string
	// BaseEnv overrides os.Environ() as the starting environment.
	BaseEnv []string
	// Env holds explicit KEY=VALUE overrides applied AFTER credential scrubbing.
	Env map[string]string
	// PreserveEnv disables SensitivePatterns scrubbing when true. Default false.
	PreserveEnv bool

	// Sandbox configuration. Empty SandboxMode skips OS sandboxing.
	Sandbox          sandbox.Sandbox
	SandboxMode      string
	SandboxAllowNet  bool
	SandboxRoot      string
	SandboxExtraDirs []string
}

// Prepared holds an exec.Cmd ready to start along with sandbox metadata and a
// deterministic Cleanup function.
type Prepared struct {
	Cmd     *exec.Cmd
	Backend string
	Mode    sandbox.Mode
	Warning string
	Cleanup func()
}

// Runner prepares shell subprocesses with consistent env scrubbing, cwd,
// process-group attributes, and cached sandbox selection.
type Runner struct {
	// Sandbox overrides the default shared sandbox instance (for tests).
	Sandbox sandbox.Sandbox
}

var (
	sharedSandbox sandbox.Sandbox = sandbox.Default()
	defaultRunner                 = &Runner{Sandbox: sharedSandbox}
)

// DefaultSandbox returns the process-wide cached sandbox.Sandbox instance so
// bwrap availability probing runs once per process rather than on every call.
func DefaultSandbox() sandbox.Sandbox { return sharedSandbox }

// DefaultRunner returns the shared process-wide Runner.
func DefaultRunner() *Runner { return defaultRunner }

// Prepare constructs a scrubbed, optionally sandboxed exec.Cmd from spec.
// Callers must invoke Prepared.Cleanup() when the command finishes.
func (r *Runner) Prepare(ctx context.Context, spec Spec) (*Prepared, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	bin := strings.TrimSpace(spec.ShellPath)
	if bin == "" {
		if spec.UseLoginShell {
			bin = FindShell()
		} else {
			bin = FindBash()
		}
	}

	args := append([]string(nil), spec.ShellArgs...)
	if spec.Command != "" {
		args = append(args, commandFlagForShell(bin), spec.Command)
	}

	base := spec.BaseEnv
	if base == nil {
		base = os.Environ()
	}
	var env []string
	if spec.PreserveEnv {
		env = overlayEnv(append([]string(nil), base...), spec.Env)
	} else {
		env = Merge(base, spec.Env)
	}
	if spec.Dir != "" {
		env = stripInheritedPWD(env, spec.Env)
	}

	if strings.TrimSpace(spec.SandboxMode) == "" {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		if spec.Dir != "" {
			cmd.Dir = spec.Dir
		}
		PrepareTree(cmd)
		return &Prepared{
			Cmd:     cmd,
			Backend: "none",
			Cleanup: func() {},
		}, nil
	}

	mode, err := sandbox.ParseMode(spec.SandboxMode)
	if err != nil {
		return nil, err
	}
	sb := spec.Sandbox
	if sb == nil && r != nil {
		sb = r.Sandbox
	}
	if sb == nil {
		sb = sharedSandbox
	}
	execSpec, cleanup, err := sb.Prepare(ctx, sandbox.Spec{
		WorkspaceRoot: spec.SandboxRoot,
		Mode:          mode,
		AllowNetwork:  spec.SandboxAllowNet,
		ExtraWritable: spec.SandboxExtraDirs,
		Command:       bin,
		Args:          args,
	})
	if cleanup == nil {
		cleanup = func() {}
	}
	if err != nil {
		cleanup()
		return nil, err
	}
	cmd := exec.Command(execSpec.Program, execSpec.Args...)
	cmd.Env = MergePairs(env, execSpec.Env)
	if spec.Dir != "" {
		cmd.Dir = spec.Dir
	}
	PrepareTree(cmd)
	return &Prepared{
		Cmd:     cmd,
		Backend: execSpec.Backend,
		Mode:    mode,
		Warning: execSpec.Warning,
		Cleanup: cleanup,
	}, nil
}

// commandFlagForShell returns "/c" for Windows cmd.exe and "-c" for POSIX/pwsh shells.
func commandFlagForShell(bin string) string {
	base := strings.TrimSpace(bin)
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	base = strings.TrimSuffix(strings.ToLower(base), ".exe")
	if base == "cmd" {
		return "/c"
	}
	return "-c"
}

// stripInheritedPWD removes stale inherited PWD and OLDPWD entries when a
// command runs in an explicit working directory (spec.Dir), unless the caller
// explicitly supplied them via spec.Env. Without this, shells can observe a
// parent process's stale $PWD instead of cmd.Dir.
func stripInheritedPWD(env []string, explicit map[string]string) []string {
	hasExplicit := func(key string) bool {
		for k := range explicit {
			if strings.EqualFold(k, key) {
				return true
			}
		}
		return false
	}
	dropPWD := !hasExplicit("PWD")
	dropOLDPWD := !hasExplicit("OLDPWD")
	if !dropPWD && !dropOLDPWD {
		return env
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if dropPWD && strings.EqualFold(k, "PWD") {
				continue
			}
			if dropOLDPWD && strings.EqualFold(k, "OLDPWD") {
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}
