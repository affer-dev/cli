package hooks

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/procenv"
)

func TestHookOutputBoundedAndTruncated(t *testing.T) {
	dir := t.TempDir()
	// Emit ~350 KiB to stdout and ~350 KiB to stderr; hook exits 2 so both are returned on Decision.
	cmd := `python3 -c 'import sys; sys.stdout.write("A" * 360000); sys.stderr.write("B" * 360000); sys.exit(2)' 2>&2 || { dd if=/dev/zero bs=1024 count=360 2>/dev/null | tr '\0' 'A'; dd if=/dev/zero bs=1024 count=360 2>/dev/null | tr '\0' 'B' >&2; exit 2; }`
	dec := Dispatch(context.Background(), []Hook{{
		Event:   PreToolUse,
		Command: cmd,
		Timeout: 10000,
	}}, PreToolUse, Payload{ToolName: "bash"}, dir)
	if dec == nil || !dec.Blocked {
		t.Fatalf("expected blocked decision, got %+v", dec)
	}
	maxAllowed := maxHookOutputBytes + len(hookTruncatedSuffix)
	if len(dec.Stdout) != maxAllowed {
		t.Fatalf("stdout len = %d, want %d", len(dec.Stdout), maxAllowed)
	}
	if !strings.HasSuffix(dec.Stdout, hookTruncatedSuffix) {
		t.Fatalf("stdout missing truncation marker")
	}
	if len(dec.Stderr) != maxAllowed {
		t.Fatalf("stderr len = %d, want %d", len(dec.Stderr), maxAllowed)
	}
	if !strings.HasSuffix(dec.Stderr, hookTruncatedSuffix) {
		t.Fatalf("stderr missing truncation marker")
	}
}

func TestHookCleanupRunsOnNormalExitAndTimeoutAndError(t *testing.T) {
	origPrepare := prepareHook
	t.Cleanup(func() { prepareHook = origPrepare })

	var cleanups atomic.Int32
	var forceErr atomic.Bool
	prepareHook = func(ctx context.Context, spec procenv.Spec) (*procenv.Prepared, error) {
		if forceErr.Load() {
			return &procenv.Prepared{
				Cleanup: func() { cleanups.Add(1) },
			}, errors.New("prepare failed")
		}
		p, err := origPrepare(ctx, spec)
		if p != nil {
			origClean := p.Cleanup
			p.Cleanup = func() {
				cleanups.Add(1)
				if origClean != nil {
					origClean()
				}
			}
		}
		return p, err
	}

	dir := t.TempDir()

	// 1. Normal exit
	Dispatch(context.Background(), []Hook{{Event: PreToolUse, Command: "echo ok"}}, PreToolUse, Payload{ToolName: "read"}, dir)
	if got := cleanups.Load(); got != 1 {
		t.Fatalf("cleanup count after normal exit = %d, want 1", got)
	}

	// 2. Timeout path
	dec := Dispatch(context.Background(), []Hook{{Event: PreToolUse, Command: "sleep 10", Timeout: 120}}, PreToolUse, Payload{ToolName: "read"}, dir)
	if dec == nil || !dec.Blocked {
		t.Fatalf("expected timeout block, got %+v", dec)
	}
	if got := cleanups.Load(); got != 2 {
		t.Fatalf("cleanup count after timeout = %d, want 2", got)
	}

	// 3. Prepare error path
	forceErr.Store(true)
	dec = Dispatch(context.Background(), []Hook{{Event: PreToolUse, Command: "echo never"}}, PreToolUse, Payload{ToolName: "read"}, dir)
	if dec == nil || !dec.Blocked {
		t.Fatalf("expected prepare error block, got %+v", dec)
	}
	if got := cleanups.Load(); got != 3 {
		t.Fatalf("cleanup count after prepare error = %d, want 3", got)
	}
}

func TestHookTimeoutKillsProcessTree(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	dec := Dispatch(context.Background(), []Hook{{
		Event:   PreToolUse,
		Command: "sleep 30 & sleep 30 & wait",
		Timeout: 150,
	}}, PreToolUse, Payload{ToolName: "bash"}, dir)
	elapsed := time.Since(start)
	if elapsed > 4*time.Second {
		t.Fatalf("timed-out hook hung for %v (child tree not killed promptly)", elapsed)
	}
	if dec == nil || !dec.Blocked {
		t.Fatalf("timed-out hook should block: %+v", dec)
	}
}

func TestHookRegexCacheConcurrentAndInvalidRegex(t *testing.T) {
	origWarn := warnInvalidRegex
	t.Cleanup(func() { warnInvalidRegex = origWarn })

	var warned atomic.Int32
	warnInvalidRegex = func(pattern string, err error) {
		if pattern == "[invalid(" && err != nil {
			warned.Add(1)
		}
	}

	dir := t.TempDir()
	hs := []Hook{
		{Event: PreToolUse, ToolName: "[invalid(", Command: "exit 2"},
		{Event: PreToolUse, ToolName: "^(read|grep)$", Command: "exit 0"},
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				dec := Dispatch(context.Background(), hs, PreToolUse, Payload{ToolName: "read"}, dir)
				if dec != nil && dec.Blocked {
					t.Errorf("unexpected block: %+v", dec)
				}
			}
		}()
	}
	wg.Wait()

	if warned.Load() == 0 {
		t.Fatalf("expected invalid regex warning to be emitted")
	}
}

func TestHookTimeoutClamping(t *testing.T) {
	cases := []struct {
		ms   int
		want time.Duration
	}{
		{-5000, defaultHookTimeout},
		{-1, defaultHookTimeout},
		{0, defaultHookTimeout},
		{1500, 1500 * time.Millisecond},
		{300000, maxHookTimeout},
		{999999999, maxHookTimeout},
		{math.MaxInt, maxHookTimeout},
	}
	for _, tc := range cases {
		if got := clampHookTimeout(tc.ms); got != tc.want {
			t.Errorf("clampHookTimeout(%d) = %v, want %v", tc.ms, got, tc.want)
		}
	}
}

func TestHookMarshalErrorBlocks(t *testing.T) {
	dec := Dispatch(context.Background(), []Hook{{
		Event:   PreToolUse,
		Command: "echo ok",
	}}, PreToolUse, Payload{
		ToolName: "bash",
		Output:   make(chan int), // json.Marshal fails on channels
	}, t.TempDir())
	if dec == nil || !dec.Blocked || !strings.Contains(dec.Reason, "marshal payload") {
		t.Fatalf("expected marshal error block, got %+v", dec)
	}
}
