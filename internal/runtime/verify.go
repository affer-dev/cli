package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	if b.truncated {
		raw = trimIncompleteTrailingUTF8(raw)
	}
	return string(raw), b.truncated
}

// trimIncompleteTrailingUTF8 trims only an incomplete trailing UTF-8 rune
// (at most 3 bytes) split by a hard byte-length cap, leaving earlier bytes intact.
func trimIncompleteTrailingUTF8(raw []byte) []byte {
	n := len(raw)
	if n == 0 || raw[n-1] < 0x80 {
		return raw
	}
	start := n - 1
	for steps := 0; steps < 3 && start > 0 && (raw[start]&0xc0) == 0x80; steps++ {
		start--
	}
	if !utf8.FullRune(raw[start:]) {
		return raw[:start]
	}
	return raw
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

	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := runCtx.Err(); err != nil {
		timedOut := errors.Is(err, context.DeadlineExceeded)
		exitCode := 1
		if timedOut {
			exitCode = -1
		}
		return VerifyResult{
			Command:      cmdText,
			AutoDetected: autoDetected,
			Passed:       false,
			ExitCode:     exitCode,
			TimedOut:     timedOut,
		}, nil
	}

	spec := procenv.Spec{
		ShellPath: strings.TrimSpace(opts.ShellPath),
		Dir:       strings.TrimSpace(opts.Root),
	}
	if len(opts.ShellArgs) > 0 {
		spec.ShellArgs = append(append([]string(nil), opts.ShellArgs...), cmdText)
	} else {
		spec.Command = cmdText
	}
	prep, err := procenv.DefaultRunner().Prepare(runCtx, spec)
	if err != nil {
		return VerifyResult{
			Command:      cmdText,
			AutoDetected: autoDetected,
		}, fmt.Errorf("prepare verify command: %w", err)
	}
	defer prep.Cleanup()
	cmd := prep.Cmd

	pr, pw, err := os.Pipe()
	if err != nil {
		return VerifyResult{
			Command:      cmdText,
			AutoDetected: autoDetected,
		}, fmt.Errorf("create verify pipe: %w", err)
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	start := time.Now()
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return VerifyResult{
			Command:      cmdText,
			AutoDetected: autoDetected,
			Duration:     time.Since(start),
		}, fmt.Errorf("start verify command: %w", err)
	}
	_ = pw.Close()

	outBuf := &boundedBuffer{max: maxOut}
	copyDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(outBuf, pr)
		close(copyDone)
	}()
	finishPipe := func() {
		select {
		case <-copyDone:
		case <-time.After(300 * time.Millisecond):
		}
		_ = pr.Close()
		<-copyDone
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
		select {
		case waitErr = <-waitCh:
		case <-time.After(2 * time.Second):
			waitErr = runCtx.Err()
		}
	}
	finishPipe()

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
