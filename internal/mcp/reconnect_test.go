package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// crashableMCPFixture writes a Python stdio MCP server whose behavior is
// controlled via environment variables:
//   - SPAWN_LOG: appends one line per server process startup.
//   - CALL_LOG:  appends one line per tools/call invocation.
//   - MODE:
//   - "exit_after_first": answers 1st call then exits cleanly (EOF before 2nd call).
//   - "crash_mid_first":  on 1st process's 1st call, logs to CALL_LOG, writes stderr, and exits(42) without replying; subsequent processes answer normally.
//   - "always_crash":     answers initialize/tools/list, then crashes on every tools/call.
func crashableMCPFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "crashable_mcp.py")
	script := `#!/usr/bin/env python3
import json, os, sys

spawn_log = os.environ.get("SPAWN_LOG", "")
call_log = os.environ.get("CALL_LOG", "")
mode = os.environ.get("MODE", "")

spawn_num = 1
if spawn_log:
    with open(spawn_log, "a+", encoding="utf-8") as f:
        f.write("spawn\n")
        f.flush()
    with open(spawn_log, "r", encoding="utf-8") as f:
        spawn_num = len(f.readlines())

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    if "id" not in req or req.get("id") is None:
        continue
    rid, m = req["id"], req.get("method")
    if m == "initialize":
        res = {"protocolVersion": "2024-11-05", "capabilities": {"tools": {}}, "serverInfo": {"name": "crashmock", "version": "1"}}
    elif m == "tools/list":
        res = {"tools": [{"name": "ping", "description": "ping", "inputSchema": {"type": "object"}}]}
    elif m == "tools/call":
        if call_log:
            with open(call_log, "a", encoding="utf-8") as f:
                f.write("call\n")
                f.flush()
        if mode == "always_crash":
            sys.stderr.write("fatal: always_crash_marker\n")
            sys.stderr.flush()
            sys.exit(42)
        if mode == "crash_mid_first" and spawn_num == 1:
            sys.stderr.write("fatal: mid_call_boom_stderr\n")
            sys.stderr.flush()
            sys.exit(42)
        res = {"content": [{"type": "text", "text": f"pong:{spawn_num}"}], "isError": False}
        sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": rid, "result": res}) + "\n")
        sys.stdout.flush()
        if mode == "exit_after_first" and spawn_num == 1:
            sys.exit(0)
        continue
    else:
        sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": rid, "error": {"code": -32601, "message": "not found"}}) + "\n")
        sys.stdout.flush()
        continue
    sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": rid, "result": res}) + "\n")
    sys.stdout.flush()
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func countLines(t *testing.T, p string) int {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

func waitDead(t *testing.T, conn *Conn) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !conn.Alive() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for conn.Alive() to become false")
}

func TestClientAutoReconnectAfterCrashBeforeSend(t *testing.T) {
	script := crashableMCPFixture(t)
	spawnLog := filepath.Join(t.TempDir(), "spawns.log")

	cl := NewClient()
	defer cl.Close()
	errs := cl.ConnectAll(context.Background(), []ServerConfig{{
		Name:    "srv",
		Command: pythonBinary(),
		Args:    []string{script},
		Env:     map[string]string{"SPAWN_LOG": spawnLog, "MODE": "exit_after_first"},
	}}, 5*time.Second)
	if len(errs) != 0 {
		t.Fatalf("ConnectAll errors: %v", errs)
	}

	firstConn := cl.Conn("srv")
	if !firstConn.Alive() {
		t.Fatal("expected initial conn to be alive")
	}
	out1, err := cl.CallTool(context.Background(), "mcp__srv__ping", nil)
	if err != nil || out1 != "pong:1" {
		t.Fatalf("first call = (%q, %v), want (pong:1, nil)", out1, err)
	}

	// Server exited after 1st call; wait for readLoop to mark it dead.
	waitDead(t, firstConn)

	// 2nd call detects !Alive(), reconnects transparently, and succeeds on spawn #2.
	out2, err := cl.CallTool(context.Background(), "mcp__srv__ping", nil)
	if err != nil || out2 != "pong:2" {
		t.Fatalf("second call after reconnect = (%q, %v), want (pong:2, nil)", out2, err)
	}
	if spawns := countLines(t, spawnLog); spawns != 2 {
		t.Fatalf("expected 2 total server spawns, got %d", spawns)
	}
}

func TestClientMidCallCrashRestartsWithoutDoubleExec(t *testing.T) {
	script := crashableMCPFixture(t)
	dir := t.TempDir()
	spawnLog := filepath.Join(dir, "spawns.log")
	callLog := filepath.Join(dir, "calls.log")

	cl := NewClient()
	defer cl.Close()
	errs := cl.ConnectAll(context.Background(), []ServerConfig{{
		Name:    "srv",
		Command: pythonBinary(),
		Args:    []string{script},
		Env:     map[string]string{"SPAWN_LOG": spawnLog, "CALL_LOG": callLog, "MODE": "crash_mid_first"},
	}}, 5*time.Second)
	if len(errs) != 0 {
		t.Fatalf("ConnectAll errors: %v", errs)
	}

	// 1st call crashes mid-call: must NOT double-execute, must include stderr tail, and must restart.
	_, err := cl.CallTool(context.Background(), "mcp__srv__ping", nil)
	if err == nil {
		t.Fatal("expected error on mid-call crash")
	}
	if !strings.Contains(err.Error(), "mid_call_boom_stderr") {
		t.Fatalf("expected stderr tail in error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "crashed mid-call and was restarted") {
		t.Fatalf("expected mid-call restart message, got: %v", err)
	}
	if calls := countLines(t, callLog); calls != 1 {
		t.Fatalf("mid-call crash must not double-execute tool; got %d calls", calls)
	}

	// Subsequent call succeeds on the restarted server.
	out, err := cl.CallTool(context.Background(), "mcp__srv__ping", nil)
	if err != nil || out != "pong:2" {
		t.Fatalf("post-restart call = (%q, %v), want (pong:2, nil)", out, err)
	}
}

func TestClientConcurrentDeadServerSingleReconnect(t *testing.T) {
	script := crashableMCPFixture(t)
	spawnLog := filepath.Join(t.TempDir(), "spawns.log")

	cl := NewClient()
	defer cl.Close()
	errs := cl.ConnectAll(context.Background(), []ServerConfig{{
		Name:    "srv",
		Command: pythonBinary(),
		Args:    []string{script},
		Env:     map[string]string{"SPAWN_LOG": spawnLog, "MODE": "exit_after_first"},
	}}, 5*time.Second)
	if len(errs) != 0 {
		t.Fatalf("ConnectAll errors: %v", errs)
	}

	firstConn := cl.Conn("srv")
	if _, err := cl.CallTool(context.Background(), "mcp__srv__ping", nil); err != nil {
		t.Fatalf("initial call failed: %v", err)
	}
	waitDead(t, firstConn)

	// 8 concurrent callers hit the dead server simultaneously; only 1 reconnect should happen.
	const callers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := cl.CallTool(context.Background(), "mcp__srv__ping", nil)
			if err != nil {
				errCh <- err
				return
			}
			if out != "pong:2" {
				errCh <- fmt.Errorf("unexpected output %q", out)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent caller failed: %v", err)
	}
	if spawns := countLines(t, spawnLog); spawns != 2 {
		t.Fatalf("expected exactly 2 spawns (1 initial + 1 serialized reconnect), got %d", spawns)
	}
}

func TestClientRepeatedCrashThrottled(t *testing.T) {
	script := crashableMCPFixture(t)
	spawnLog := filepath.Join(t.TempDir(), "spawns.log")

	cl := NewClient()
	defer cl.Close()
	errs := cl.ConnectAll(context.Background(), []ServerConfig{{
		Name:    "srv",
		Command: pythonBinary(),
		Args:    []string{script},
		Env:     map[string]string{"SPAWN_LOG": spawnLog, "MODE": "always_crash"},
	}}, 5*time.Second)
	if len(errs) != 0 {
		t.Fatalf("ConnectAll errors: %v", errs)
	}

	var throttledErr error
	for i := 0; i < maxRapidRestarts+2; i++ {
		_, err := cl.CallTool(context.Background(), "mcp__srv__ping", nil)
		if err != nil && strings.Contains(err.Error(), "restart throttled") {
			throttledErr = err
			break
		}
	}
	if throttledErr == nil {
		t.Fatal("expected restart throttled error after repeated crashes")
	}
	// Initial spawn + at most maxRapidRestarts reconnects.
	if spawns := countLines(t, spawnLog); spawns > 1+maxRapidRestarts {
		t.Fatalf("expected <= %d spawns, got %d", 1+maxRapidRestarts, spawns)
	}
}

func TestClientCachedToolIndexInvalidatedOnReconnectAndClose(t *testing.T) {
	script := crashableMCPFixture(t)
	cl := NewClient()
	defer cl.Close()
	errs := cl.ConnectAll(context.Background(), []ServerConfig{{
		Name:    "srv",
		Command: pythonBinary(),
		Args:    []string{script},
		Env:     map[string]string{"MODE": "exit_after_first"},
	}}, 5*time.Second)
	if len(errs) != 0 {
		t.Fatalf("ConnectAll: %v", errs)
	}

	_ = cl.Tools()
	cl.mu.Lock()
	cached1 := cl.cachedIndex
	cl.mu.Unlock()
	if cached1 == nil {
		t.Fatal("expected cachedIndex to be populated after Tools()")
	}

	// Second Tools() call reuses cachedIndex without rebuilding.
	_ = cl.Tools()
	cl.mu.Lock()
	cached2 := cl.cachedIndex
	cl.mu.Unlock()
	if cached1 != cached2 {
		t.Fatal("expected cachedIndex pointer to be reused")
	}

	// Trigger crash + reconnect and verify cache was invalidated and rebuilt with new conn.
	firstConn := cl.Conn("srv")
	_, _ = cl.CallTool(context.Background(), "mcp__srv__ping", nil)
	waitDead(t, firstConn)
	if _, err := cl.CallTool(context.Background(), "mcp__srv__ping", nil); err != nil {
		t.Fatalf("reconnect call failed: %v", err)
	}
	_ = cl.Tools()
	cl.mu.Lock()
	cached3 := cl.cachedIndex
	cl.mu.Unlock()
	if cached3 == nil || cached3 == cached1 {
		t.Fatal("expected cachedIndex to be invalidated and rebuilt after reconnect")
	}

	cl.Close()
	cl.mu.Lock()
	afterClose := cl.cachedIndex
	cl.mu.Unlock()
	if afterClose != nil {
		t.Fatal("expected cachedIndex to be cleared on Close()")
	}
}
