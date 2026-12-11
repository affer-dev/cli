package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func execLookPath(name string) (string, error) {
	if name == "python3" {
		for _, candidate := range []string{"python", "python3", "py"} {
			if p, err := exec.LookPath(candidate); err == nil {
				if !strings.Contains(strings.ToLower(filepath.ToSlash(p)), "/microsoft/windowsapps/") {
					return p, nil
				}
			}
		}
	}
	return exec.LookPath(name)
}

func fakeServerCmd(t *testing.T, logFile string) ServerConfig {
	t.Helper()
	py, err := execLookPath("python3")
	if err != nil {
		t.Skipf("python3 not available: %v", err)
	}
	abs, err := filepath.Abs("testdata/fake_lsp.py")
	if err != nil {
		t.Fatal(err)
	}
	return ServerConfig{
		Name:    "fake",
		Command: py,
		Args:    []string{abs},
		Env:     map[string]string{"AFFER_LSP_LOG": logFile},
	}
}

func startFake(t *testing.T, logFile string) *Conn {
	t.Helper()
	cfg := fakeServerCmd(t, logFile)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Start(ctx, cfg)
	if err != nil {
		t.Fatalf("start fake lsp: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// readLog polls the fake server's log file until pred is true or timeout.
func readLog(t *testing.T, logFile string, pred func([]map[string]any) bool) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(logFile)
		if err == nil && len(data) > 0 {
			var entries []map[string]any
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var m map[string]any
				if json.Unmarshal([]byte(line), &m) == nil {
					entries = append(entries, m)
				}
			}
			if pred(entries) {
				return entries
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	data, _ := os.ReadFile(logFile)
	t.Fatalf("log condition not met within timeout; log so far: %s", data)
	return nil
}

func TestFramingRoundTripLargeBody(t *testing.T) {
	c := startFake(t, "")
	// Body well over 4096 bytes proves byte-exact Content-Length reads.
	big := strings.Repeat("affer-lsp-framing-", 500) // 9000 bytes
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := c.rpc(ctx, "test/echo", map[string]any{"text": big})
	if err != nil {
		t.Fatalf("echo rpc: %v", err)
	}
	var out struct {
		Echo struct {
			Text string `json:"text"`
		} `json:"echo"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		t.Fatal(err)
	}
	if out.Echo.Text != big {
		t.Fatalf("echoed body mismatch: got %d bytes want %d bytes", len(out.Echo.Text), len(big))
	}
}

func TestDidOpenOnceAndDidChangeVersions(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "log.jsonl")
	c := startFake(t, logFile)
	root := t.TempDir()
	c.SetRoot(root)
	uri := PathToURI(filepath.Join(root, "main.go"))

	if err := c.DidOpen(uri, "", "package main"); err != nil {
		t.Fatal(err)
	}
	if err := c.DidOpen(uri, "", "package main again"); err != nil {
		t.Fatal(err)
	}
	if err := c.DidChange(uri, "package main v2"); err != nil {
		t.Fatal(err)
	}
	if err := c.DidChange(uri, "package main v3"); err != nil {
		t.Fatal(err)
	}
	if err := c.DidSave(uri); err != nil {
		t.Fatal(err)
	}

	entries := readLog(t, logFile, func(es []map[string]any) bool {
		opens := 0
		for _, e := range es {
			if e["method"] == "textDocument/didOpen" {
				opens++
			}
		}
		return opens == 1 && hasEvent(es, "textDocument/didSave")
	})

	var opens, changes, saves int
	for _, e := range entries {
		switch e["method"] {
		case "textDocument/didOpen":
			opens++
			if e["languageId"] != "go" {
				t.Errorf("languageId = %v, want go", e["languageId"])
			}
			if v, _ := e["version"].(float64); v != 1 {
				t.Errorf("didOpen version = %v, want 1", e["version"])
			}
		case "textDocument/didChange":
			changes++
			v, _ := e["version"].(float64)
			if changes == 1 && v != 2 {
				t.Errorf("first didChange version = %v, want 2", v)
			}
			if changes == 2 && v != 3 {
				t.Errorf("second didChange version = %v, want 3", v)
			}
		case "textDocument/didSave":
			saves++
		}
	}
	if opens != 1 {
		t.Errorf("didOpen sent %d times, want 1 (second DidOpen must be ignored)", opens)
	}
	if changes != 2 {
		t.Errorf("didChange count = %d, want 2", changes)
	}
	if saves != 1 {
		t.Errorf("didSave count = %d, want 1", saves)
	}

	// didChange before any open must not be sent.
	logFile2 := filepath.Join(t.TempDir(), "log2.jsonl")
	c2 := startFake(t, logFile2)
	if err := c2.DidChange(uri, "never opened"); err != nil {
		t.Fatal(err)
	}
	if err := c2.DidSave(uri); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if data, err := os.ReadFile(logFile2); err == nil && len(strings.TrimSpace(string(data))) > 0 {
		t.Errorf("expected empty log for unopened doc, got: %s", data)
	}
}

func hasEvent(entries []map[string]any, method string) bool {
	for _, e := range entries {
		if e["method"] == method {
			return true
		}
	}
	return false
}

func TestMultiServerDiagnosticsMerge(t *testing.T) {
	root := t.TempDir()
	logA := filepath.Join(t.TempDir(), "a.jsonl")
	logB := filepath.Join(t.TempDir(), "b.jsonl")
	cfgA := fakeServerCmd(t, logA)
	cfgA.Name = "server-a"
	cfgB := fakeServerCmd(t, logB)
	cfgB.Name = "server-b"

	m := NewManager(root)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if errs := m.StartAll(ctx, []ServerConfig{cfgA, cfgB}); len(errs) > 0 {
		t.Fatalf("StartAll errors: %v", errs)
	}
	t.Cleanup(func() { _ = m.Close() })

	target := filepath.Join(root, "trigger.go")
	uri := PathToURI(target)
	// Both servers open the SAME file; each publishes its own diagnostics.
	m.DidOpenAll(uri, "", "package main")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(m.Conn("server-a").GetDiagnostics(target)) >= 2 &&
			len(m.Conn("server-b").GetDiagnostics(target)) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Merged across servers: 2 from A + 2 from B = 4, not overwritten to 2.
	merged := m.GetDiagnostics(target)
	if got := strings.Count(merged, "<file_diagnostics>"); got != 4 {
		t.Errorf("merged file_diagnostics count = %d, want 4 (merge, not overwrite)\nblob:\n%s", got, merged)
	}
	if !strings.Contains(merged, "<diagnostic_summary>4 diagnostic(s)</diagnostic_summary>") {
		t.Errorf("missing/incorrect diagnostic_summary:\n%s", merged)
	}
	if !strings.Contains(merged, "<project_diagnostics>") {
		t.Errorf("missing project_diagnostics section:\n%s", merged)
	}
	if !strings.Contains(merged, `path="`+"trigger.go"+`"`) {
		t.Errorf("project_diagnostics should list trigger.go:\n%s", merged)
	}
}

func TestCloseRejectsPendingRequest(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "log.jsonl")
	cfg := fakeServerCmd(t, logFile)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer rcancel()
		_, err := c.rpc(rctx, "test/never", map[string]any{})
		errCh <- err
	}()
	// Give the request time to be sent and become pending.
	time.Sleep(200 * time.Millisecond)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("pending request must be rejected with an error on Close")
		}
		if !strings.Contains(err.Error(), "closed") {
			t.Errorf("reject error = %v, want something mentioning closed", err)
		}
	default:
		t.Fatal("no error delivered to pending request")
	}
	// Open-document state must be cleared.
	c.docMu.Lock()
	if len(c.openedUris) != 0 || len(c.docVersions) != 0 {
		t.Errorf("open-document state not cleared on Close")
	}
	c.docMu.Unlock()
}

func TestURIToPathRoundTrip(t *testing.T) {
	cases := []string{
		"/tmp/x/y.go",
		"/home/user/my project/file with space.ts",
		"/root/pl+us,comma#.json",
	}
	for _, p := range cases {
		uri := PathToURI(p)
		if !strings.HasPrefix(uri, "file://") {
			t.Errorf("PathToURI(%q) = %q, not a file URI", p, uri)
		}
		back := URIToPath(uri)
		if back != p {
			t.Errorf("round trip failed: %q -> %q -> %q", p, uri, back)
		}
	}
	if URIToPath("file:///a/b%20c/d.txt") != "/a/b c/d.txt" {
		t.Errorf("URIToPath percent decoding failed")
	}
	if URIToPath("not-a-uri") != "not-a-uri" {
		t.Errorf("URIToPath should pass through non-file URIs")
	}
}

func TestNormalizeToRel(t *testing.T) {
	root := "/proj"
	if got := NormalizeToRel(root, PathToURI("/proj/src/a.go")); got != "src/a.go" {
		t.Errorf("NormalizeToRel = %q, want src/a.go", got)
	}
	if got := NormalizeToRel(root, PathToURI("/other/b.go")); got != PathToURI("/other/b.go") {
		t.Errorf("out-of-root path should stay a URI, got %q", got)
	}
}

func TestLanguageIDMapping(t *testing.T) {
	cases := map[string]string{
		"a.ts": "typescript", "a.tsx": "typescriptreact", "a.js": "javascript",
		"a.jsx": "javascriptreact", "a.go": "go", "a.py": "python",
		"a.rs": "rust", "a.json": "json", "a.md": "markdown",
		"a.sh": "shellscript", "a.c": "c", "a.cpp": "cpp", "a.java": "java",
		"a.yaml": "yaml",
	}
	for name, want := range cases {
		if got := LanguageID(name); got != want {
			t.Errorf("LanguageID(%q) = %q, want %q", name, got, want)
		}
	}
	if got := LanguageID("a.unknown"); got != "plaintext" {
		t.Errorf("LanguageID(unknown) = %q, want plaintext", got)
	}
}

func TestConcurrentRPCs(t *testing.T) {
	c := startFake(t, "")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			want := fmt.Sprintf("payload-%d", i)
			res, err := c.rpc(ctx, "test/echo", map[string]any{"text": want})
			if err != nil {
				t.Errorf("rpc %d: %v", i, err)
				return
			}
			var out struct {
				Echo struct {
					Text string `json:"text"`
				} `json:"echo"`
			}
			if json.Unmarshal(res, &out) != nil || out.Echo.Text != want {
				t.Errorf("rpc %d: mismatched response", i)
			}
		}(i)
	}
	wg.Wait()
}

func TestReadFrameHeaderBounds(t *testing.T) {
	// >64 headers without blank terminator must fail even if Content-Length came first.
	var sb strings.Builder
	sb.WriteString("Content-Length: 2\r\n")
	for i := 0; i < 65; i++ {
		fmt.Fprintf(&sb, "X-Extra-%d: val\r\n", i)
	}
	sb.WriteString("\r\n{}")
	if _, err := readFrame(bufio.NewReader(strings.NewReader(sb.String()))); err == nil || !strings.Contains(err.Error(), "too many headers") {
		t.Fatalf("readFrame >64 headers error = %v, want too many headers", err)
	}

	// Oversized single header line (>8 KiB) must fail cleanly.
	longLine := "X-Big: " + strings.Repeat("a", lspMaxHeaderLineBytes+10) + "\r\n\r\n"
	if _, err := readFrame(bufio.NewReaderSize(strings.NewReader(longLine), 64)); err == nil || !strings.Contains(err.Error(), "header line exceeds") {
		t.Fatalf("readFrame oversized header line error = %v, want header line exceeds", err)
	}
}

func TestDispatchStringIDServerRequestAndNumericRPC(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	pendCh := make(chan rpcResult, 1)
	c := &Conn{
		stdin:    pw,
		pending:  map[int64]chan rpcResult{1: pendCh},
		closedCh: make(chan struct{}),
	}

	// Server-to-client request with string ID must receive verbatim string ID reply off readLoop.
	c.dispatch([]byte(`{"jsonrpc":"2.0","id":"req-1","method":"client/registerCapability","params":{}}`))

	replyBody, err := readFrame(bufio.NewReader(pr))
	if err != nil {
		t.Fatalf("readFrame server reply: %v", err)
	}
	var got struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Result  any    `json:"result"`
	}
	if err := json.Unmarshal(replyBody, &got); err != nil {
		t.Fatalf("unmarshal server reply %s: %v", replyBody, err)
	}
	if got.JSONRPC != "2.0" || got.ID != "req-1" || got.Result != nil {
		t.Fatalf("unexpected server reply: %s", replyBody)
	}

	// Pending numeric client RPC must not have been disturbed and still resolves cleanly.
	select {
	case res := <-pendCh:
		t.Fatalf("pending numeric RPC unexpectedly received %+v", res)
	default:
	}
	c.dispatch([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	res := <-pendCh
	if string(res.result) != `{"ok":true}` {
		t.Fatalf("numeric RPC result = %s, want {\"ok\":true}", res.result)
	}
}

type failingWriteCloser struct{ err error }

func (f failingWriteCloser) Write(p []byte) (int, error) { return 0, f.err }
func (f failingWriteCloser) Close() error                { return nil }

func TestDidOpenAndDidChangeRollbackOnNotifyFailure(t *testing.T) {
	boom := errors.New("broken pipe")
	c := &Conn{
		stdin:       failingWriteCloser{err: boom},
		openedUris:  map[string]bool{},
		docVersions: map[string]int{},
		diagByID:    map[string]map[string][]Diagnostic{},
		closedCh:    make(chan struct{}),
	}
	uri := PathToURI(filepath.Join(t.TempDir(), "a.go"))

	// DidOpen failure rolls back openedUris and docVersions.
	if err := c.DidOpen(uri, "go", "package main"); err == nil {
		t.Fatal("DidOpen with failing stdin succeeded, want error")
	}
	c.docMu.Lock()
	opened := c.openedUris[uri]
	ver := c.docVersions[uri]
	c.docMu.Unlock()
	if opened || ver != 0 {
		t.Fatalf("DidOpen failed to roll back: opened=%v version=%d", opened, ver)
	}

	// Seed an opened document at version 1 and verify DidChange failure rolls back version to 1.
	c.docMu.Lock()
	c.openedUris[uri] = true
	c.docVersions[uri] = 1
	c.docMu.Unlock()

	if err := c.DidChange(uri, "package main // edit"); err == nil {
		t.Fatal("DidChange with failing stdin succeeded, want error")
	}
	c.docMu.Lock()
	ver = c.docVersions[uri]
	c.docMu.Unlock()
	if ver != 1 {
		t.Fatalf("DidChange failed to roll back version: got %d, want 1", ver)
	}
}

func TestNormalizeToRelAndRelPathDotDotDirName(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	inside := filepath.Join(root, "..config", "a.go")
	outside := filepath.Join(base, "outside.go")

	insideURI := PathToURI(inside)
	if got := NormalizeToRel(root, insideURI); got != "..config/a.go" {
		t.Fatalf("NormalizeToRel(%q) = %q, want %q", insideURI, got, "..config/a.go")
	}
	outsideURI := PathToURI(outside)
	if got := NormalizeToRel(root, outsideURI); got != outsideURI {
		t.Fatalf("NormalizeToRel(%q) = %q, want original outside URI %q", outsideURI, got, outsideURI)
	}

	c := &Conn{root: root}
	if got := c.relPath(inside); got != "..config/a.go" {
		t.Fatalf("relPath(%q) = %q, want %q", inside, got, "..config/a.go")
	}
	if got := c.relPath(outside); got != filepath.ToSlash(outside) {
		t.Fatalf("relPath(%q) = %q, want %q", outside, got, filepath.ToSlash(outside))
	}
}

type recordingWriteCloser struct {
	mu     sync.Mutex
	closed bool
	writes int
}

func (r *recordingWriteCloser) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, errors.New("write after close")
	}
	r.writes++
	return len(p), nil
}

func (r *recordingWriteCloser) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}

func TestConnCloseConcurrentWriteSafety(t *testing.T) {
	for iter := 0; iter < 20; iter++ {
		rec := &recordingWriteCloser{}
		c := &Conn{
			stdin:       rec,
			pending:     map[int64]chan rpcResult{},
			openedUris:  map[string]bool{},
			docVersions: map[string]int{},
			closedCh:    make(chan struct{}),
		}

		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = c.notify("test/ping", map[string]any{"ok": true})
				c.sendServerReplyAsync([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				_, _ = c.rpc(ctx, "test/echo", map[string]any{"x": 1})
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = c.Close()
		}()
		wg.Wait()

		// Subsequent writeFrame after Close must see nil stdin and return error without panicking.
		if err := c.writeFrame([]byte(`{}`)); err == nil {
			t.Fatal("writeFrame after Close should fail")
		}
	}

	// Minimal Conn with nil closedCh and nil stdin closes cleanly without panicking.
	minimal := &Conn{}
	if err := minimal.Close(); err != nil {
		t.Fatalf("minimal Close: %v", err)
	}
}

func TestRPCCanceledContextDoesNotWrite(t *testing.T) {
	rec := &recordingWriteCloser{}
	c := &Conn{
		stdin:    rec,
		pending:  map[int64]chan rpcResult{},
		closedCh: make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := c.rpc(ctx, "test/echo", map[string]any{"x": 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("rpc(canceled) error = %v, want context.Canceled", err)
	}
	rec.mu.Lock()
	writes := rec.writes
	rec.mu.Unlock()
	if writes != 0 {
		t.Fatalf("rpc(canceled) wrote %d times to stdin, want 0", writes)
	}
}

func TestRPCAndNotifyUnmarshalableParamsRejected(t *testing.T) {
	rec := &recordingWriteCloser{}
	c := &Conn{
		stdin:    rec,
		pending:  map[int64]chan rpcResult{},
		closedCh: make(chan struct{}),
	}
	badParams := map[string]any{"bad": make(chan int)}

	if _, err := c.rpc(context.Background(), "test/bad", badParams); err == nil {
		t.Fatal("rpc with unmarshalable params should fail")
	}
	if err := c.notify("test/bad", badParams); err == nil {
		t.Fatal("notify with unmarshalable params should fail")
	}
	rec.mu.Lock()
	writes := rec.writes
	rec.mu.Unlock()
	if writes != 0 {
		t.Fatalf("unmarshalable rpc/notify wrote %d times to stdin, want 0", writes)
	}
}

func TestNilContextDoesNotPanicInStartWithRootAndRPC(t *testing.T) {
	if _, err := StartWithRoot(nil, ServerConfig{Name: "empty"}, ""); err == nil {
		t.Fatalf("expected error for empty command with nil ctx")
	}
	c := &Conn{
		closed:   true,
		closedCh: make(chan struct{}),
	}
	if _, err := c.rpc(nil, "textDocument/hover", nil); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected connection closed error for rpc(nil, ...), got: %v", err)
	}
}

func TestLanguageIDAndInferLanguageIDUnified(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"a.go", "go"},
		{"a.ts", "typescript"},
		{"a.mts", "typescript"},
		{"a.cts", "typescript"},
		{"a.tsx", "typescriptreact"},
		{"a.js", "javascript"},
		{"a.mjs", "javascript"},
		{"a.cjs", "javascript"},
		{"a.jsx", "javascriptreact"},
		{"a.py", "python"},
		{"a.rs", "rust"},
		{"a.java", "java"},
		{"a.c", "c"},
		{"a.h", "c"},
		{"a.cpp", "cpp"},
		{"a.cc", "cpp"},
		{"a.cxx", "cpp"},
		{"a.hpp", "cpp"},
		{"a.hh", "cpp"},
		{"a.hxx", "cpp"},
		{"a.cs", "csharp"},
		{"a.rb", "ruby"},
		{"a.php", "php"},
		{"a.swift", "swift"},
		{"a.kt", "kotlin"},
		{"a.kts", "kotlin"},
		{"a.sh", "shellscript"},
		{"a.bash", "shellscript"},
		{"a.zsh", "shellscript"},
		{"a.json", "json"},
		{"a.yaml", "yaml"},
		{"a.yml", "yaml"},
		{"a.toml", "toml"},
		{"a.md", "markdown"},
		{"a.sql", "sql"},
		{"a.html", "html"},
		{"a.htm", "html"},
		{"a.css", "css"},
		{"file:///repo/src/app.mts?version=2#L10", "typescript"},
		{`C:\repo\include\header.hpp#top`, "cpp"},
	}
	for _, tc := range cases {
		if got := LanguageID(tc.input); got != tc.want {
			t.Errorf("LanguageID(%q) = %q, want %q", tc.input, got, tc.want)
		}
		if got := inferLanguageID(tc.input); got != tc.want {
			t.Errorf("inferLanguageID(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}

	for _, unk := range []string{"README", "file.unknown", "file:///tmp/data.bin?x=1"} {
		if got := LanguageID(unk); got != "plaintext" {
			t.Errorf("LanguageID(%q) = %q, want plaintext", unk, got)
		}
		if got := inferLanguageID(unk); got != "" {
			t.Errorf("inferLanguageID(%q) = %q, want empty string", unk, got)
		}
	}
}
