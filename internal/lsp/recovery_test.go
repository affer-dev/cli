package lsp

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func pythonForLSPTest() string {
	for _, c := range []string{"python3", "python", "py"} {
		if p, err := exec.LookPath(c); err == nil {
			if !strings.Contains(strings.ToLower(filepath.ToSlash(p)), "/microsoft/windowsapps/") {
				return p
			}
		}
	}
	return "python3"
}

func writeCrashableLSPFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mock_lsp.py")
	script := `#!/usr/bin/env python3
import json, os, sys

mode = os.environ.get("LSP_MODE", "")
spawn_log = os.environ.get("SPAWN_LOG", "")

spawn_num = 1
if spawn_log:
    with open(spawn_log, "a", encoding="utf-8") as f:
        f.write("spawn\n")
        f.flush()
    with open(spawn_log, "r", encoding="utf-8") as f:
        spawn_num = len(f.readlines())

def send(obj):
    body = json.dumps(obj).encode("utf-8")
    sys.stdout.buffer.write(f"Content-Length: {len(body)}\r\n\r\n".encode("ascii") + body)
    sys.stdout.buffer.flush()

def read_msg():
    cl = -1
    while True:
        line = sys.stdin.buffer.readline()
        if not line:
            return None
        s = line.decode("ascii", errors="ignore").strip()
        if s == "":
            break
        if s.lower().startswith("content-length:"):
            cl = int(s.split(":", 1)[1].strip())
    if cl < 0:
        return None
    raw = sys.stdin.buffer.read(cl)
    if len(raw) < cl:
        return None
    return json.loads(raw.decode("utf-8"))

if mode == "fail_init":
    sys.stderr.write("fatal: lsp_init_boom_stderr\n")
    sys.stderr.flush()
    sys.exit(2)

while True:
    msg = read_msg()
    if msg is None:
        break
    m = msg.get("method", "")
    rid = msg.get("id")
    if m == "initialize":
        send({"jsonrpc": "2.0", "id": rid, "result": {"capabilities": {}}})
    elif m == "shutdown":
        send({"jsonrpc": "2.0", "id": rid, "result": None})
    elif m == "exit":
        break
    elif m == "textDocument/didOpen":
        td = msg["params"]["textDocument"]
        send({
            "jsonrpc": "2.0",
            "method": "textDocument/publishDiagnostics",
            "params": {
                "uri": td["uri"],
                "version": td.get("version", 1),
                "diagnostics": [{
                    "range": {"start": {"line": 0, "character": 0}, "end": {"line": 0, "character": 4}},
                    "severity": 1,
                    "message": f"diag from spawn={spawn_num} lang={td.get('languageId', '')}",
                }],
            },
        })
    elif m == "textDocument/didSave":
        if mode == "crash_on_save_first" and spawn_num == 1:
            sys.stderr.write("fatal: crashed_on_didSave_stderr\n")
            sys.stderr.flush()
            sys.exit(9)
    elif rid is not None:
        send({"jsonrpc": "2.0", "id": rid, "result": None})
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitLSPDead(t *testing.T, c *Conn) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !c.Alive() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for LSP Conn.Alive() to become false")
}

func TestStartWithRootInitializeErrorIncludesStderrTail(t *testing.T) {
	script := writeCrashableLSPFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := StartWithRoot(ctx, ServerConfig{
		Name:    "broken",
		Command: pythonForLSPTest(),
		Args:    []string{script},
		Env:     map[string]string{"LSP_MODE": "fail_init"},
	}, t.TempDir())
	if err == nil {
		t.Fatal("expected initialize error")
	}
	if !strings.Contains(err.Error(), "lsp_init_boom_stderr") {
		t.Fatalf("expected stderr tail in initialize error, got: %v", err)
	}
}

func TestConnCrashFailsFastAndManagerRestartsWithFreshDiagnostics(t *testing.T) {
	script := writeCrashableLSPFixture(t)
	root := t.TempDir()
	spawnLog := filepath.Join(t.TempDir(), "spawns.log")

	mgr := NewManager(root)
	defer mgr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	errs := mgr.StartAll(ctx, []ServerConfig{{
		Name:    "mock",
		Command: pythonForLSPTest(),
		Args:    []string{script},
		Env:     map[string]string{"LSP_MODE": "crash_on_save_first", "SPAWN_LOG": spawnLog},
	}})
	if len(errs) != 0 {
		t.Fatalf("StartAll errors: %v", errs)
	}

	firstConn := mgr.Conn("mock")
	if !firstConn.Alive() {
		t.Fatal("expected initial LSP conn to be alive")
	}

	filePath := filepath.Join(root, "main.go")
	uri := PathToURI(filePath)
	mgr.DidOpenAll(uri, "go", "package main\n")

	// Trigger crash on didSave of spawn #1.
	mgr.DidSaveAll(uri)
	waitLSPDead(t, firstConn)

	// New RPC on dead conn must fail fast (< 500ms, not wait for 10s ctx) and include stderr tail.
	start := time.Now()
	rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer rpcCancel()
	_, err := firstConn.rpc(rpcCtx, "workspace/symbol", map[string]any{})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected rpc error on dead conn")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected fast failure on dead conn, took %s", elapsed)
	}
	if !strings.Contains(err.Error(), "crashed_on_didSave_stderr") {
		t.Fatalf("expected stderr tail in dead conn rpc error, got: %v", err)
	}

	// Next file change transparently restarts server (spawn #2) and re-opens document.
	mgr.DidChangeAll(uri, "package main\nfunc x() {}\n")

	restarted := mgr.Conn("mock")
	if restarted == nil || restarted == firstConn || !restarted.Alive() {
		t.Fatalf("expected fresh live conn after restart, got %v", restarted)
	}

	// Wait for fresh diagnostics from spawn #2.
	deadline := time.Now().Add(3 * time.Second)
	var xml string
	for time.Now().Before(deadline) {
		xml = mgr.GetDiagnostics(filePath)
		if strings.Contains(xml, "diag from spawn=2") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(xml, "diag from spawn=2") {
		t.Fatalf("expected fresh diagnostics from restarted server (spawn=2), got:\n%s", xml)
	}
}

func TestManagerRepeatedCrashBackoffCap(t *testing.T) {
	script := writeCrashableLSPFixture(t)
	root := t.TempDir()
	spawnLog := filepath.Join(t.TempDir(), "spawns.log")

	mgr := NewManager(root)
	defer mgr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = mgr.StartAll(ctx, []ServerConfig{{
		Name:    "broken",
		Command: pythonForLSPTest(),
		Args:    []string{script},
		Env:     map[string]string{"LSP_MODE": "fail_init", "SPAWN_LOG": spawnLog},
	}})

	// Repeatedly trigger file notifications/diagnostics: must stop after lspMaxRapidRestarts.
	uri := PathToURI(filepath.Join(root, "a.go"))
	for i := 0; i < lspMaxRapidRestarts+4; i++ {
		mgr.DidOpenAll(uri, "go", "package a\n")
		_ = mgr.GetDiagnostics("")
	}

	raw, err := os.ReadFile(spawnLog)
	if err != nil {
		t.Fatalf("read spawn log: %v", err)
	}
	spawns := len(strings.Split(strings.TrimSpace(string(raw)), "\n"))
	// 1 initial StartAll attempt + at most lspMaxRapidRestarts restart attempts.
	if spawns > 1+lspMaxRapidRestarts {
		t.Fatalf("expected <= %d total spawns due to backoff cap, got %d", 1+lspMaxRapidRestarts, spawns)
	}
}

func TestManagerDidChangeReopensWithSavedAndInferredLanguageID(t *testing.T) {
	py := pythonForLSPTest()
	if _, err := exec.LookPath(py); err != nil {
		t.Skip("python not available")
	}
	script := writeCrashableLSPFixture(t)
	spawnLog := filepath.Join(t.TempDir(), "spawns.log")

	m := NewManager(t.TempDir())
	defer m.Close()

	errs := m.StartAll(context.Background(), []ServerConfig{{
		Name:    "mock",
		Command: py,
		Args:    []string{script},
		Env: map[string]string{
			"LSP_MODE":  "crash_on_save_first",
			"SPAWN_LOG": spawnLog,
		},
	}})
	if len(errs) > 0 {
		t.Fatalf("StartAll: %v", errs)
	}

	// 1. Open custom-named file with explicit languageID, crash server, then DidChangeAll.
	root1 := t.TempDir()
	savedPath := filepath.Join(root1, "custom_file_no_ext")
	savedURI := PathToURI(savedPath)
	m.DidOpenAll(savedURI, "customlang", "v1")
	origConn := m.Conn("mock")
	m.DidSaveAll(savedURI)
	waitLSPDead(t, origConn)

	m.DidChangeAll(savedURI, "v2")
	deadline := time.Now().Add(3 * time.Second)
	var gotSaved string
	for time.Now().Before(deadline) {
		xml := m.GetDiagnostics(savedPath)
		if strings.Contains(xml, "spawn=2") {
			gotSaved = xml
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(gotSaved, "lang=customlang") {
		t.Fatalf("reopened document lost saved languageID: got %q", gotSaved)
	}

	// 2. Crash again via a fresh manager where DidChangeAll is called without prior DidOpenAll.
	root2 := t.TempDir()
	m2 := NewManager(root2)
	defer m2.Close()
	spawnLog2 := filepath.Join(t.TempDir(), "spawns2.log")
	errs2 := m2.StartAll(context.Background(), []ServerConfig{{
		Name:    "mock2",
		Command: py,
		Args:    []string{script},
		Env: map[string]string{
			"LSP_MODE":  "crash_on_save_first",
			"SPAWN_LOG": spawnLog2,
		},
	}})
	if len(errs2) > 0 {
		t.Fatalf("StartAll m2: %v", errs2)
	}
	crashURI := PathToURI(filepath.Join(root2, "trigger.go"))
	m2.DidOpenAll(crashURI, "go", "package main\n")
	origConn2 := m2.Conn("mock2")
	m2.DidSaveAll(crashURI)
	waitLSPDead(t, origConn2)

	inferredPath := filepath.Join(root2, "handler.tsx")
	inferredURI := PathToURI(inferredPath)

	m2.DidChangeAll(inferredURI, "export const X = () => <div/>;")
	deadline2 := time.Now().Add(3 * time.Second)
	var gotInferred string
	for time.Now().Before(deadline2) {
		xml := m2.GetDiagnostics(inferredPath)
		if strings.Contains(xml, "spawn=2") {
			gotInferred = xml
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(gotInferred, "lang=typescriptreact") {
		t.Fatalf("inferred languageID mismatch on DidChangeAll without prior DidOpenAll: got %q", gotInferred)
	}
}

func TestManagerLiveConnsRestartsDeadServersConcurrently(t *testing.T) {
	oldStart := startServerWithRoot
	t.Cleanup(func() { startServerWithRoot = oldStart })

	const startDelay = 180 * time.Millisecond
	startServerWithRoot = func(ctx context.Context, cfg ServerConfig, root string) (*Conn, error) {
		select {
		case <-time.After(startDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		// Return a minimal live Conn (closed=false, readErr=nil).
		return &Conn{cfg: cfg}, nil
	}

	m := NewManager(t.TempDir())
	defer m.Close()
	m.mu.Lock()
	m.cfgs["srvA"] = ServerConfig{Name: "srvA"}
	m.cfgs["srvB"] = ServerConfig{Name: "srvB"}
	m.mu.Unlock()

	start := time.Now()
	live, restarted := m.liveConns()
	elapsed := time.Since(start)

	if len(live) != 2 || !restarted["srvA"] || !restarted["srvB"] {
		t.Fatalf("expected both servers restarted, got live=%d restarted=%+v", len(live), restarted)
	}
	if elapsed >= 2*startDelay-30*time.Millisecond {
		t.Fatalf("dead servers restarted sequentially (%v >= ~2*%v)", elapsed, startDelay)
	}
}

func TestManagerCloseCancelsInFlightRestartImmediately(t *testing.T) {
	oldStart := startServerWithRoot
	t.Cleanup(func() { startServerWithRoot = oldStart })

	started := make(chan struct{}, 1)
	observedErr := make(chan error, 1)
	startServerWithRoot = func(ctx context.Context, cfg ServerConfig, root string) (*Conn, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		observedErr <- ctx.Err()
		return nil, ctx.Err()
	}

	m := NewManager(t.TempDir())
	m.mu.Lock()
	m.cfgs["slow"] = ServerConfig{Name: "slow"}
	m.mu.Unlock()

	type res struct {
		conn      *Conn
		restarted bool
	}
	done := make(chan res, 1)
	go func() {
		c, ok := m.ensureAlive("slow", nil)
		done <- res{conn: c, restarted: ok}
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for in-flight restart to enter startServerWithRoot")
	}

	closeStart := time.Now()
	_ = m.Close()

	select {
	case r := <-done:
		elapsed := time.Since(closeStart)
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("ensureAlive took %v after Manager.Close(), want <200ms", elapsed)
		}
		if r.conn != nil || r.restarted {
			t.Fatalf("ensureAlive after Close() = (%v, %v), want (nil, false)", r.conn, r.restarted)
		}
	case <-time.After(time.Second):
		t.Fatal("ensureAlive did not abort after Manager.Close()")
	}

	select {
	case err := <-observedErr:
		if err != context.Canceled {
			t.Fatalf("restart context error = %v, want context.Canceled", err)
		}
	default:
		t.Fatal("expected startServerWithRoot to observe context cancellation")
	}

	if got := m.Conn("slow"); got != nil {
		t.Fatalf("Manager leaked live Conn after Close(): %v", got)
	}
}

func TestManagerCloseCancelsInFlightStartAll(t *testing.T) {
	oldStart := startServerWithRoot
	t.Cleanup(func() { startServerWithRoot = oldStart })

	entered := make(chan string, 2)
	observed := make(chan error, 2)
	startServerWithRoot = func(ctx context.Context, cfg ServerConfig, root string) (*Conn, error) {
		entered <- cfg.Name
		<-ctx.Done()
		observed <- ctx.Err()
		return nil, ctx.Err()
	}

	m := NewManager(t.TempDir())
	callerCtx, callerCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer callerCancel()

	done := make(chan map[string]error, 1)
	go func() {
		done <- m.StartAll(callerCtx, []ServerConfig{
			{Name: "gopls"},
			{Name: "rust-analyzer"},
		})
	}()

	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for StartAll to enter startServerWithRoot")
		}
	}

	closeStart := time.Now()
	_ = m.Close()

	select {
	case errs := <-done:
		elapsed := time.Since(closeStart)
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("StartAll took %v after Manager.Close(), want <500ms", elapsed)
		}
		if len(errs) != 2 {
			t.Fatalf("expected 2 canceled errors from StartAll, got %v", errs)
		}
		for name, err := range errs {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("StartAll[%q] error = %v, want context.Canceled", name, err)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StartAll did not abort after Manager.Close()")
	}

	for i := 0; i < 2; i++ {
		select {
		case err := <-observed:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("observed context error = %v, want context.Canceled", err)
			}
		default:
			t.Fatal("expected startServerWithRoot to observe context cancellation")
		}
	}
}

func TestManagerCloseClosesConnectionsConcurrently(t *testing.T) {
	oldClose := closeServerConn
	t.Cleanup(func() { closeServerConn = oldClose })

	const numConns = 3
	var active atomic.Int32
	allEntered := make(chan struct{})
	wantErr := errors.New("shutdown failed")

	closeServerConn = func(c *Conn) error {
		if active.Add(1) == numConns {
			close(allEntered)
		}
		select {
		case <-allEntered:
		case <-time.After(time.Second):
			return errors.New("timed out waiting for concurrent close (closes ran sequentially)")
		}
		if c.cfg.Name == "srv2" {
			return wantErr
		}
		return nil
	}

	m := NewManager(t.TempDir())
	m.mu.Lock()
	m.conns["srv1"] = &Conn{cfg: ServerConfig{Name: "srv1"}}
	m.conns["srv2"] = &Conn{cfg: ServerConfig{Name: "srv2"}}
	m.conns["srv3"] = &Conn{cfg: ServerConfig{Name: "srv3"}}
	m.mu.Unlock()

	errs := m.Close()
	if len(errs) != 1 || !errors.Is(errs["srv2"], wantErr) {
		t.Fatalf("Close() errors = %v, want only srv2=%v", errs, wantErr)
	}
}
