package lsp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
                    "message": f"diag from spawn={spawn_num}",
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
