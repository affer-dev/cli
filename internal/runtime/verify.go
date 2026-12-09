package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/procenv"
)

const defaultVerifyMaxOutputBytes = 8192

// VerifyOptions configures a single project verification command execution.
type VerifyOptions struct {
	Root           string
	Command        string
	ShellPath      string
	ShellArgs      []string
	Timeout        time.Duration
	MaxOutputBytes int
}

// VerifyResult captures the outcome of a verification command run.
type VerifyResult struct {
	Command      string
	Passed       bool
	ExitCode     int
	Output       string
	Truncated    bool
	TimedOut     bool
	Duration     time.Duration
	AutoDetected bool
}

// EffectiveVerifyTimeout converts timeoutMs into a bounded duration
// (default 60s, capped at 300s).
func EffectiveVerifyTimeout(timeoutMs int) time.Duration {
	if timeoutMs <= 0 {
		timeoutMs = config.DefaultVerifyTimeoutMs
	}
	if timeoutMs > config.MaxVerifyTimeoutMs {
		timeoutMs = config.MaxVerifyTimeoutMs
	}
	return time.Duration(timeoutMs) * time.Millisecond
}

// DetectVerifyCommand inspects root for common project markers and returns
// a sensible default verification command, or "" if none is detected.
func DetectVerifyCommand(root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	exists := func(name string) bool {
		info, err := os.Stat(filepath.Join(root, name))
		return err == nil && !info.IsDir()
	}
	switch {
	case exists("go.mod"):
		return "go test ./..."
	case exists("Cargo.toml"):
		return "cargo test"
	case exists("package.json"):
		return "npm test"
	case exists("pyproject.toml"), exists("pytest.ini"), exists("setup.py"):
		return "pytest"
	default:
		return ""
	}
}

type boundedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return b.buf.Write(p)
	}
	rem := b.max - b.buf.Len()
	if rem <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > rem {
		b.truncated = true
		_, _ = b.buf.Write(p[:rem])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) String() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw := b.buf.Bytes()
	for len(raw) > 0 && !utf8.Valid(raw) {
		raw = raw[:len(raw)-1]
	}
	return string(raw), b.truncated
}

// RunVerify executes a verification command in opts.Root with scrubbed env,
// bounded output, and clean process-group cancellation on timeout or cancel.
func RunVerify(ctx context.Context, opts VerifyOptions) (VerifyResult, error) {
	cmdText := strings.TrimSpace(opts.Command)
	autoDetected := false
	if cmdText == "" {
		cmdText = DetectVerifyCommand(opts.Root)
		if cmdText == "" {
			return VerifyResult{}, errors.New("no verify command configured and none auto-detected; pass `/verify <cmd>` or set verify.command in affer.json")
		}
		autoDetected = true
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = EffectiveVerifyTimeout(0)
	}
	maxCap := time.Duration(config.MaxVerifyTimeoutMs) * time.Millisecond
	if timeout > maxCap {
		timeout = maxCap
	}
	maxOut := opts.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = defaultVerifyMaxOutputBytes
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	shellPath := strings.TrimSpace(opts.ShellPath)
	shellArgs := opts.ShellArgs
	if shellPath == "" {
		shellPath = procenv.FindBash()
		if shellPath == "" {
			shellPath = procenv.FindShell()
		}
		shellArgs = []string{"-c"}
	} else if len(shellArgs) == 0 {
		shellArgs = []string{"-c"}
	}
	argv := append(append([]string(nil), shellArgs...), cmdText)

	cmd := exec.Command(shellPath, argv...)
	if strings.TrimSpace(opts.Root) != "" {
		cmd.Dir = opts.Root
	}
	cmd.Env = procenv.Filtered(os.Environ())
	procenv.PrepareTree(cmd)

	outBuf := &boundedBuffer{max: maxOut}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return VerifyResult{
			Command:      cmdText,
			AutoDetected: autoDetected,
			Duration:     time.Since(start),
		}, fmt.Errorf("start verify command: %w", err)
	}
	pg := procenv.AssignProcessGroup(cmd)
	defer pg.Release()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var waitErr error
	timedOut := false
	select {
	case waitErr = <-waitCh:
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		pg.Kill(cmd)
		waitErr = <-waitCh
	}

	dur := time.Since(start)
	output, truncated := outBuf.String()
	if truncated {
		output = strings.TrimRight(output, "\n") + "\n[... verify output truncated ...]"
	}

	res := VerifyResult{
		Command:      cmdText,
		Passed:       waitErr == nil && runCtx.Err() == nil,
		Output:       strings.TrimSpace(output),
		Truncated:    truncated,
		TimedOut:     timedOut,
		Duration:     dur,
		AutoDetected: autoDetected,
	}
	if !res.Passed {
		if timedOut {
			res.ExitCode = -1
		} else if ee, ok := waitErr.(*exec.ExitError); ok {
			res.ExitCode = ee.ExitCode()
		} else {
			res.ExitCode = 1
		}
	}
	return res, nil
}
