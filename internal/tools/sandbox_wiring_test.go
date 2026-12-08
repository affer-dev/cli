package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/sandbox"
)

type fakeSandbox struct {
	mu       sync.Mutex
	specs    []sandbox.Spec
	cleanups int
	fn       func(ctx context.Context, spec sandbox.Spec) (sandbox.ExecSpec, func(), error)
}

func (f *fakeSandbox) Prepare(ctx context.Context, spec sandbox.Spec) (sandbox.ExecSpec, func(), error) {
	f.mu.Lock()
	f.specs = append(f.specs, spec)
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(ctx, spec)
	}
	return sandbox.ExecSpec{
		Program: spec.Command,
		Args:    spec.Args,
		Backend: "bwrap",
	}, func() {
		f.mu.Lock()
		f.cleanups++
		f.mu.Unlock()
	}, nil
}

func TestShellCommandWiresSandboxSpecAndEvents(t *testing.T) {
	root := t.TempDir()
	extra := t.TempDir()

	t.Run("prepares with workspace, mode, net, extra dirs, and cleans up", func(t *testing.T) {
		fs := &fakeSandbox{}
		var errBuf bytes.Buffer
		var events []string
		ctx := &Context{
			Root:             root,
			SandboxMode:      "workspace-write",
			SandboxAllowNet:  false,
			SandboxExtraDirs: []string{extra},
			AdditionalDirs:   []string{filepath.Join(root, "extra2")},
			Sandbox:          fs,
			Stderr:           &errBuf,
			OnSandboxEvent: func(level, source, msg string) {
				events = append(events, level+":"+source+":"+msg)
			},
		}
		res := NewRegistry().Run(ctx, "bash", `{"command":"echo sandbox-ok"}`)
		if res.IsErr || !strings.Contains(res.Output, "sandbox-ok") {
			t.Fatalf("unexpected result: %+v", res)
		}
		if len(fs.specs) != 1 {
			t.Fatalf("expected 1 Prepare call, got %d", len(fs.specs))
		}
		sp := fs.specs[0]
		if sp.WorkspaceRoot != root || sp.Mode != sandbox.ModeWorkspaceWrite || sp.AllowNetwork {
			t.Fatalf("unexpected spec: %+v", sp)
		}
		if len(sp.ExtraWritable) != 2 {
			t.Fatalf("expected 2 ExtraWritable dirs, got %+v", sp.ExtraWritable)
		}
		if fs.cleanups != 1 {
			t.Fatalf("expected 1 cleanup call, got %d", fs.cleanups)
		}
		if len(events) != 0 || errBuf.Len() != 0 {
			t.Fatalf("unexpected events=%v stderr=%q", events, errBuf.String())
		}
	})

	t.Run("fails closed when Prepare returns error", func(t *testing.T) {
		fs := &fakeSandbox{
			fn: func(context.Context, sandbox.Spec) (sandbox.ExecSpec, func(), error) {
				return sandbox.ExecSpec{}, func() {}, errors.New("sandbox refused to run unsandboxed: no bwrap or landlock")
			},
		}
		var events []string
		ctx := &Context{
			Root:        root,
			SandboxMode: "workspace-write",
			Sandbox:     fs,
			OnSandboxEvent: func(level, source, msg string) {
				events = append(events, level+":"+source+":"+msg)
			},
		}
		res := NewRegistry().Run(ctx, "bash", `{"command":"echo MUST_NOT_RUN"}`)
		if !res.IsErr || strings.Contains(res.Output, "MUST_NOT_RUN") {
			t.Fatalf("expected fail closed error, got %+v", res)
		}
		if len(events) != 1 || !strings.HasPrefix(events[0], "error:sandbox:") {
			t.Fatalf("expected error event on bus, got %v", events)
		}
	})

	t.Run("warning printed and emitted once per context", func(t *testing.T) {
		fs := &fakeSandbox{
			fn: func(_ context.Context, spec sandbox.Spec) (sandbox.ExecSpec, func(), error) {
				return sandbox.ExecSpec{
					Program: spec.Command,
					Args:    spec.Args,
					Backend: "none",
					Warning: "sandbox: OS command sandbox unavailable on Windows",
				}, func() {}, nil
			},
		}
		var errBuf bytes.Buffer
		var events []string
		ctx := &Context{
			Root:        root,
			SandboxMode: "workspace-write",
			Sandbox:     fs,
			Stderr:      &errBuf,
			OnSandboxEvent: func(level, source, msg string) {
				events = append(events, level+":"+source+":"+msg)
			},
		}
		for i := 0; i < 2; i++ {
			res := NewRegistry().Run(ctx, "bash", `{"command":"echo ok"}`)
			if res.IsErr {
				t.Fatalf("call %d failed: %+v", i, res)
			}
		}
		if len(events) != 1 || strings.Count(errBuf.String(), "unavailable on Windows") != 1 {
			t.Fatalf("expected 1 warning event & 1 stderr line, got events=%v stderr=%q", events, errBuf.String())
		}
	})

	t.Run("warning suppresses os.Stderr when OnSandboxEvent is wired and Stderr is nil", func(t *testing.T) {
		fs := &fakeSandbox{
			fn: func(_ context.Context, spec sandbox.Spec) (sandbox.ExecSpec, func(), error) {
				return sandbox.ExecSpec{
					Program: spec.Command,
					Args:    spec.Args,
					Backend: "none",
					Warning: "sandbox: OS command sandbox unavailable on Windows; running unsandboxed",
				}, func() {}, nil
			},
		}
		origStderr := os.Stderr
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = pw
		t.Cleanup(func() { os.Stderr = origStderr })

		var events []string
		ctx := &Context{
			Root:        root,
			SandboxMode: "workspace-write",
			Sandbox:     fs,
			OnSandboxEvent: func(level, source, msg string) {
				events = append(events, level+":"+source+":"+msg)
			},
		}
		res := NewRegistry().Run(ctx, "bash", `{"command":"echo ok"}`)
		_ = pw.Close()
		os.Stderr = origStderr
		leaked, _ := io.ReadAll(pr)
		_ = pr.Close()
		if res.IsErr {
			t.Fatalf("call failed: %+v", res)
		}
		if len(events) != 1 {
			t.Fatalf("expected 1 warning event, got %v", events)
		}
		if len(leaked) != 0 {
			t.Fatalf("warning leaked to os.Stderr: %q", string(leaked))
		}
	})

	t.Run("logs sandbox denial to event callback on failure", func(t *testing.T) {
		fs := &fakeSandbox{
			fn: func(_ context.Context, spec sandbox.Spec) (sandbox.ExecSpec, func(), error) {
				return sandbox.ExecSpec{
					Program: spec.Command,
					Args:    spec.Args,
					Backend: "bwrap",
				}, func() {}, nil
			},
		}
		var mu sync.Mutex
		var events []string
		ctx := &Context{
			Root:        root,
			SandboxMode: "read-only",
			Sandbox:     fs,
			OnSandboxEvent: func(level, source, msg string) {
				mu.Lock()
				events = append(events, level+":"+source+":"+msg)
				mu.Unlock()
			},
		}
		res := NewRegistry().Run(ctx, "bash", `{"command":"echo 'Permission denied' >&2; exit 1"}`)
		if !res.IsErr {
			t.Fatalf("expected error result")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(events) != 1 || !strings.HasPrefix(events[0], "warn:sandbox.denial:") {
			t.Fatalf("expected sandbox.denial event, got %v", events)
		}
	})

	t.Run("background shell invokes cleanup and logs denial", func(t *testing.T) {
		fs := &fakeSandbox{
			fn: func(_ context.Context, spec sandbox.Spec) (sandbox.ExecSpec, func(), error) {
				return sandbox.ExecSpec{
					Program: spec.Command,
					Args:    spec.Args,
					Backend: "bwrap",
				}, nil, nil
			},
		}
		cleanCh := make(chan struct{}, 1)
		fs.fn = func(_ context.Context, spec sandbox.Spec) (sandbox.ExecSpec, func(), error) {
			return sandbox.ExecSpec{
				Program: spec.Command,
				Args:    spec.Args,
				Backend: "bwrap",
			}, func() {
				select {
				case cleanCh <- struct{}{}:
				default:
				}
			}, nil
		}
		var mu sync.Mutex
		var events []string
		ctx := &Context{
			Root:        root,
			SandboxMode: "workspace-write",
			Sandbox:     fs,
			OnSandboxEvent: func(level, source, msg string) {
				mu.Lock()
				events = append(events, level+":"+source+":"+msg)
				mu.Unlock()
			},
		}
		args, _ := json.Marshal(map[string]any{"command": "echo 'Read-only file system' >&2; exit 1", "run_in_background": true})
		res := NewRegistry().Run(ctx, "bash", string(args))
		if res.IsErr {
			t.Fatalf("unexpected start failure: %+v", res)
		}
		select {
		case <-cleanCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for background sandbox cleanup")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(events) != 1 || !strings.HasPrefix(events[0], "warn:sandbox.denial:") {
			t.Fatalf("expected background sandbox.denial event, got %v", events)
		}
	})
}
