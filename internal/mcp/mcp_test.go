package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func pythonBinary() string {
	for _, candidate := range []string{"python", "python3", "py"} {
		if p, err := exec.LookPath(candidate); err == nil {
			if !strings.Contains(strings.ToLower(filepath.ToSlash(p)), "/microsoft/windowsapps/") {
				return p
			}
		}
	}
	return "python3"
}

// stdioServerFixture writes a self-contained python stdio MCP fixture.
func stdioServerFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "mockmcp.py")
	script := `#!/usr/bin/env python3
import json, sys
for line in sys.stdin:
    line = line.strip()
    if not line: continue
    req = json.loads(line)
    if "id" not in req or req.get("id") is None: continue
    rid, m = req["id"], req.get("method")
    if m == "initialize":
        res = {"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"mock","version":"1"}}
    elif m == "tools/list":
        res = {"tools":[
            {"name":"echo","description":"echo","inputSchema":{"type":"object","properties":{"text":{"type":"string"}}}},
            {"name":"fail","description":"fail","inputSchema":{"type":"object"}}]}
    elif m == "tools/call":
        p = req.get("params", {})
        if p.get("name") == "echo":
            t = p.get("arguments",{}).get("text","")
            if t == "slow":
                import time as _t; _t.sleep(5)
            res = {"content":[{"type":"text","text":"echo: "+t}],"isError":False}
        else:
            res = {"content":[{"type":"text","text":"boom"}],"isError":True}
    else:
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":rid,"error":{"code":-32601,"message":"nf"}})+"\n"); sys.stdout.flush(); continue
    sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":rid,"result":res})+"\n"); sys.stdout.flush()
`
	os.WriteFile(path, []byte(script), 0o755)
	return path
}

func TestStdioRoundTrip(t *testing.T) {
	py := stdioServerFixture(t)
	conn, err := Connect(context.Background(), ServerConfig{
		Name: "mock", Transport: "stdio",
		Command: pythonBinary(), Args: []string{py},
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close()

	tools := conn.Tools()
	if len(tools) != 2 {
		t.Fatalf("want 2 tools, got %d", len(tools))
	}
	if tools[0].Name != "mcp__mock__echo" {
		t.Errorf("tool name = %q", tools[0].Name)
	}

	out, err := conn.CallTool(context.Background(), "mcp__mock__echo", map[string]any{"text": "hello"})
	if err != nil || out != "echo: hello" {
		t.Errorf("echo failed: %q %v", out, err)
	}
	_, err = conn.CallTool(context.Background(), "mcp__mock__fail", map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("fail tool should error: %v", err)
	}
}

func TestCloseRejectsPending(t *testing.T) {
	py := stdioServerFixture(t)
	conn, err := Connect(context.Background(), ServerConfig{
		Name: "mock", Transport: "stdio", Command: pythonBinary(), Args: []string{py},
	})
	if err != nil {
		t.Fatal(err)
	}
	// start a slow call in a goroutine, close while in flight
	done := make(chan error, 1)
	go func() {
		_, err := conn.CallTool(context.Background(), "mcp__mock__echo", map[string]any{"text": "slow"})
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	conn.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Error("pending call must be rejected on close")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending call not rejected")
	}
}

func TestHTTPTransportJSONResponse(t *testing.T) {
	var mu sync.Mutex
	gotInit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		gotInit = gotInit || req.Method == "initialize"
		mu.Unlock()
		var result any
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-123")
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name": "srv_tool", "description": "d", "inputSchema": map[string]any{"type": "object"}}}}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "http-ok"}}}
		default:
			result = map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()

	conn, err := Connect(context.Background(), ServerConfig{Name: "h", Transport: "http", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mu.Lock()
	if !gotInit {
		t.Error("initialize not sent")
	}
	mu.Unlock()
	out, err := conn.CallTool(context.Background(), "mcp__h__srv_tool", nil)
	if err != nil || out != "http-ok" {
		t.Errorf("http call failed: %q %v", out, err)
	}
}

func TestHTTPTransportSSEResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "text/event-stream")
		var result any
		if req.Method == "initialize" {
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}}
		} else {
			result = map[string]any{"tools": []any{}}
		}
		jsonRes, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		io.WriteString(w, ": keepalive\n")
		io.WriteString(w, "data: "+string(jsonRes)+"\n\n")
	}))
	defer srv.Close()
	conn, err := Connect(context.Background(), ServerConfig{Name: "h", Transport: "http", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
}

func TestConnectAllBudget(t *testing.T) {
	py := stdioServerFixture(t)
	c := NewClient()
	start := time.Now()
	errs := c.ConnectAll(context.Background(), []ServerConfig{
		{Name: "a", Transport: "stdio", Command: pythonBinary(), Args: []string{py}},
		{Name: "b", Transport: "stdio", Command: pythonBinary(), Args: []string{py}},
	}, 5*time.Second)
	elapsed := time.Since(start)
	if len(errs) != 0 {
		t.Errorf("connect errors: %v", errs)
	}
	if elapsed > 4*time.Second {
		t.Errorf("ConnectAll not parallel: %v", elapsed)
	}
	c.mu.Lock()
	if len(c.conns) != 2 {
		t.Errorf("conns = %d", len(c.conns))
	}
	c.mu.Unlock()
}

func TestTruncateLongOutput(t *testing.T) {
	conn := httpFixture(t, "long", func(method string, params map[string]any) any {
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": strings.Repeat("界", maxTruncate/3+100)}}}
	})
	got, err := conn.CallTool(context.Background(), "long", nil)
	if err != nil || !strings.Contains(got, "truncated") || len(got) > maxTruncate || !utf8.ValidString(got) {
		t.Fatalf("invalid bounded result: bytes=%d valid=%v err=%v", len(got), utf8.ValidString(got), err)
	}
}

func httpFixture(t *testing.T, name string, handler func(string, map[string]any) any) *Conn {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     *int64         `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"capabilities": map[string]any{"prompts": map[string]any{}}}
		default:
			result = handler(req.Method, req.Params)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	conn, err := Connect(context.Background(), ServerConfig{Name: name, Transport: "http", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestDiscoveryPaginationStableNamesAndRouting(t *testing.T) {
	long := strings.Repeat("tool", 30)
	conn := httpFixture(t, "odd.server/name", func(method string, params map[string]any) any {
		switch method {
		case "tools/list":
			if params["cursor"] == "tools-next" {
				return map[string]any{"tools": []any{map[string]any{"name": "a_b"}, map[string]any{"name": long}}}
			}
			return map[string]any{"tools": []any{map[string]any{"name": "z"}, map[string]any{"name": "a.b"}}, "nextCursor": "tools-next"}
		case "prompts/list":
			if params["cursor"] == "prompts-next" {
				return map[string]any{"prompts": []any{map[string]any{"name": "a"}}}
			}
			return map[string]any{"prompts": []any{map[string]any{"name": "z"}}, "nextCursor": "prompts-next"}
		default:
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": params["name"]}}}
		}
	})
	client := NewClient()
	client.conns[conn.cfg.Name] = conn
	if len(client.Tools()) != 4 || len(conn.Prompts()) != 2 || conn.Prompts()[0].Name != "a" {
		t.Fatalf("incomplete discovery: %+v / %+v", client.Tools(), conn.Prompts())
	}
	valid := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	names := map[string]bool{}
	for i, tool := range client.Tools() {
		if !valid.MatchString(tool.Name) || names[tool.Name] {
			t.Fatalf("invalid or repeated tool name %q", tool.Name)
		}
		names[tool.Name] = true
		if i > 0 && conn.Tools()[i-1].OriginalName > tool.OriginalName {
			t.Fatal("tool order is not stable")
		}
		out, err := client.CallTool(context.Background(), tool.Name, nil)
		if err != nil || out != tool.OriginalName {
			t.Fatalf("wrong routing for %q: %q %v", tool.Name, out, err)
		}
	}
}

func TestCrossServerToolNameCollision(t *testing.T) {
	client := NewClient()
	for _, pair := range [][2]string{{"a__b", "c"}, {"a", "b__c"}} {
		name, original := pair[0], pair[1]
		client.conns[name] = httpFixture(t, name, func(method string, params map[string]any) any {
			if method == "tools/list" {
				return map[string]any{"tools": []any{map[string]any{"name": original}}}
			}
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": name + "/" + original}}}
		})
	}
	tools := client.Tools()
	if len(tools) != 2 || tools[0].Name == tools[1].Name {
		t.Fatalf("collision unresolved: %+v", tools)
	}
	for _, tool := range tools {
		out, err := client.CallTool(context.Background(), tool.Name, nil)
		if err != nil || out != tool.Server+"/"+tool.OriginalName {
			t.Fatalf("collision routed incorrectly: %q %v", out, err)
		}
	}
}

func TestListCursorCycleFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     *int64 `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{}
		if req.Method == "tools/list" {
			result["nextCursor"] = "same"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	}))
	defer srv.Close()
	_, err := Connect(context.Background(), ServerConfig{Transport: "http", URL: srv.URL})
	if err == nil || !strings.Contains(err.Error(), "repeated cursor") {
		t.Fatalf("cycle not rejected: %v", err)
	}
}

func TestMultimodalToolContent(t *testing.T) {
	conn := httpFixture(t, "content", func(method string, params map[string]any) any {
		if method != "tools/call" {
			return map[string]any{}
		}
		return map[string]any{"isError": true, "content": []any{
			map[string]any{"type": "text", "text": "first"},
			map[string]any{"type": "text", "text": "second"},
			map[string]any{"type": "image", "mimeType": "image/png", "data": "aGVsbG8="},
			map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///notes", "text": "resource text"}},
			map[string]any{"type": "resource_link", "name": "next", "uri": "https://example.invalid/next"},
		}, "structuredContent": map[string]any{"answer": 42}}
	})
	result, err := conn.CallToolResult(context.Background(), "content", nil)
	if err == nil || !result.IsError || len(result.Content) != 5 || result.Content[2].Data != "aGVsbG8=" {
		t.Fatalf("lost multimodal/error content: %+v %v", result, err)
	}
	text := result.Text()
	for _, want := range []string{"first\n\nsecond", "resource text", "image/png", "https://example.invalid/next", `"answer":42`} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %s", want, text)
		}
	}
	if strings.Contains(text, "aGVsbG8=") {
		t.Fatal("base64 injected into text")
	}
}

func TestCancellationNotifiesServerAndClearsPending(t *testing.T) {
	notified := make(chan int64, 1)
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     *int64         `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/cancelled" {
			notified <- int64(req.Params["requestId"].(float64))
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if req.Method == "tools/call" {
			close(started)
			<-r.Context().Done()
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": map[string]any{}})
	}))
	defer srv.Close()
	conn, err := Connect(context.Background(), ServerConfig{Transport: "http", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := conn.CallTool(ctx, "slow", nil); done <- err }()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation lost: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("call did not cancel")
	}
	select {
	case id := <-notified:
		if id <= 0 {
			t.Fatal("missing cancellation request ID")
		}
	case <-time.After(time.Second):
		t.Fatal("server not notified")
	}
	conn.pendMu.Lock()
	n := len(conn.pending)
	conn.pendMu.Unlock()
	if n != 0 {
		t.Fatalf("leaked %d pending calls", n)
	}
}

func TestStdioEOFIncludesStderrAndRejectsFutureCalls(t *testing.T) {
	script := filepath.Join(t.TempDir(), "crash.py")
	err := os.WriteFile(script, []byte(`import json,sys
for line in sys.stdin:
 r=json.loads(line)
 if 'id' not in r: continue
 if r['method']=='tools/call':
  sys.stderr.write('x'*5000+' CRASH_MARKER\n');sys.stderr.flush();sys.exit(3)
 print(json.dumps({'jsonrpc':'2.0','id':r['id'],'result':{}}),flush=True)
`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := Connect(context.Background(), ServerConfig{Name: "crash", Command: pythonBinary(), Args: []string{script}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err = conn.CallTool(ctx, "crash", nil)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "CRASH_MARKER") || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("call %d hid crash or waited for timeout: %v", i, err)
		}
	}
	if len(conn.stderr.String(false)) > stderrTailBytes {
		t.Fatal("stderr tail unbounded")
	}
}

func TestHTTPTransportPromptsDiscoveryAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"prompts": map[string]any{}}}
		case "tools/list":
			result = map[string]any{"tools": []any{}}
		case "prompts/list":
			result = map[string]any{"prompts": []any{map[string]any{
				"name":        "summarize",
				"description": "Summarize topic",
				"arguments":   []any{map[string]any{"name": "topic", "required": true}},
			}}}
		case "prompts/get":
			args, _ := req.Params["arguments"].(map[string]any)
			topic, _ := args["topic"].(string)
			result = map[string]any{"messages": []any{
				map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "Summarize: " + topic}},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()

	client := NewClient()
	errs := client.ConnectAll(context.Background(), []ServerConfig{{Name: "docs", Transport: "http", URL: srv.URL}}, 2*time.Second)
	if len(errs) != 0 {
		t.Fatalf("connect errors: %v", errs)
	}
	defer client.Close()

	prompts := client.Prompts()
	if len(prompts) != 1 || prompts[0].Server != "docs" || prompts[0].Name != "summarize" {
		t.Fatalf("unexpected prompts: %+v", prompts)
	}
	txt, err := client.GetPrompt(context.Background(), "docs", "summarize", map[string]string{"topic": "auth"})
	if err != nil || txt != "Summarize: auth" {
		t.Fatalf("GetPrompt got %q err=%v", txt, err)
	}
}

func newMockMCPConn(name string) *Conn {
	return &Conn{
		cfg:      ServerConfig{Name: name, Transport: "stdio"},
		pending:  map[int64]chan rpcResult{},
		closedCh: make(chan struct{}),
	}
}

func TestClientCloseRacingWithConnectAllAndReconnect(t *testing.T) {
	origConnect := connectServer
	t.Cleanup(func() { connectServer = origConnect })

	// Part 1: Close() racing with in-flight ConnectAll.
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var created []*Conn
	var mu sync.Mutex
	connectServer = func(ctx context.Context, cfg ServerConfig) (*Conn, error) {
		c := newMockMCPConn(cfg.Name)
		mu.Lock()
		created = append(created, c)
		mu.Unlock()
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return c, nil
	}

	cli := NewClient()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		cli.ConnectAll(context.Background(), []ServerConfig{{Name: "srv1", Command: "fake"}}, 5*time.Second)
	}()
	<-started
	cli.Close()
	close(release)
	wg.Wait()

	if cli.Conn("srv1") != nil {
		t.Fatal("Client still holds srv1 after Close raced ConnectAll")
	}
	mu.Lock()
	if len(created) != 1 || created[0].Alive() {
		t.Fatalf("in-flight ConnectAll conn leaked (len=%d, alive=%v)", len(created), len(created) > 0 && created[0].Alive())
	}
	mu.Unlock()

	// Part 2: reconnectServer after Close must fail without respawning.
	if _, err := cli.reconnectServer(context.Background(), "srv1", nil); err == nil {
		t.Fatal("reconnectServer after Close succeeded, want error")
	}

	// Part 3: Close() racing with in-flight reconnectServer.
	started2 := make(chan struct{}, 1)
	release2 := make(chan struct{})
	var reconnected *Conn
	connectServer = func(ctx context.Context, cfg ServerConfig) (*Conn, error) {
		c := newMockMCPConn(cfg.Name)
		mu.Lock()
		reconnected = c
		mu.Unlock()
		select {
		case started2 <- struct{}{}:
		default:
		}
		<-release2
		return c, nil
	}
	cli2 := NewClient()
	dead := newMockMCPConn("srv2")
	_ = dead.Close()
	cli2.mu.Lock()
	cli2.cfgs["srv2"] = ServerConfig{Name: "srv2", Command: "fake"}
	cli2.conns["srv2"] = dead
	cli2.mu.Unlock()

	var reconErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, reconErr = cli2.reconnectServer(context.Background(), "srv2", dead)
	}()
	<-started2
	cli2.Close()
	close(release2)
	wg.Wait()

	if reconErr == nil {
		t.Fatal("reconnectServer racing with Close succeeded, want error")
	}
	if cli2.Conn("srv2") != nil {
		t.Fatal("Client still holds srv2 after Close raced reconnectServer")
	}
	mu.Lock()
	if reconnected == nil || reconnected.Alive() {
		t.Fatal("in-flight reconnectServer conn was not closed after racing with Client.Close")
	}
	mu.Unlock()
}

func TestConnCloseRacingWithConcurrentWritesAndCanceledRPC(t *testing.T) {
	pr, pw := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	defer pr.Close()

	c := &Conn{
		cfg:      ServerConfig{Name: "race", Transport: "stdio"},
		stdin:    pw,
		pending:  map[int64]chan rpcResult{},
		closedCh: make(chan struct{}),
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := []byte(`{"jsonrpc":"2.0","method":"notifications/test"}`)
			for j := 0; j < 20; j++ {
				_ = c.write(context.Background(), 0, payload, false)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _ = c.rpc(ctx, "tools/call", map[string]any{"name": "x"})
	}()

	time.Sleep(2 * time.Millisecond)
	_ = c.Close()
	wg.Wait()
}

func TestStdioReadLoopHandlesServerPingWithStringID(t *testing.T) {
	// Pipe for server -> client stdout, and client -> server stdin.
	stdoutR, stdoutW := io.Pipe()
	stdinR, stdinW := io.Pipe()
	defer stdoutR.Close()
	defer stdinR.Close()

	pendCh := make(chan rpcResult, 1)
	c := &Conn{
		cfg:      ServerConfig{Name: "ping-srv", Transport: "stdio"},
		stdin:    stdinW,
		stdout:   bufio.NewReader(stdoutR),
		pending:  map[int64]chan rpcResult{5: pendCh},
		closedCh: make(chan struct{}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.readLoop()
	}()

	// Send server-to-client ping with string ID, followed by response to client RPC 5.
	_, _ = io.WriteString(stdoutW, `{"jsonrpc":"2.0","id":"ping-1","method":"ping"}`+"\n")
	_, _ = io.WriteString(stdoutW, `{"jsonrpc":"2.0","id":5,"result":{"ok":true}}`+"\n")
	_ = stdoutW.Close()

	// Verify ping reply arrives on stdinW without blocking RPC 5.
	replyLine, err := bufio.NewReader(stdinR).ReadString('\n')
	if err != nil {
		t.Fatalf("read ping reply: %v", err)
	}
	var got struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      string         `json:"id"`
		Result  map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(replyLine)), &got); err != nil {
		t.Fatalf("unmarshal ping reply %q: %v", replyLine, err)
	}
	if got.JSONRPC != "2.0" || got.ID != "ping-1" || got.Result == nil {
		t.Fatalf("unexpected ping reply: %s", replyLine)
	}

	res := <-pendCh
	if string(res.result) != `{"ok":true}` {
		t.Fatalf("pending RPC 5 result = %s, want {\"ok\":true}", res.result)
	}

	<-done
	_ = c.Close()
}

func TestFailPendingPreservesFirstTransportErrorAcrossClose(t *testing.T) {
	c := newMockMCPConn("crash-srv")
	rootErr := errors.New("server crashed: unexpected EOF")
	c.failPending(rootErr)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	c.pendMu.Lock()
	gotErr := c.readErr
	c.pendMu.Unlock()
	if !errors.Is(gotErr, rootErr) {
		t.Fatalf("readErr = %v, want preserved %v", gotErr, rootErr)
	}
}

func TestGetPromptContentBlockEdgeCases(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"prompts": map[string]any{}}}
		case "tools/list":
			result = map[string]any{"tools": []any{}}
		case "prompts/list":
			result = map[string]any{"prompts": []any{map[string]any{"name": "mixed"}}}
		case "prompts/get":
			result = map[string]any{"messages": []any{
				map[string]any{"role": "user", "content": "First string"},
				// Empty single map block must not add extra blank lines.
				map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": ""}},
				map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "Second map"}},
				// Array of content blocks including an empty block.
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": ""},
					map[string]any{"type": "text", "text": "Third array item"},
					map[string]any{"type": "text", "text": "Fourth array item"},
				}},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()

	client := NewClient()
	if errs := client.ConnectAll(context.Background(), []ServerConfig{{Name: "docs", Transport: "http", URL: srv.URL}}, 2*time.Second); len(errs) != 0 {
		t.Fatalf("ConnectAll: %v", errs)
	}
	defer client.Close()

	got, err := client.GetPrompt(context.Background(), "docs", "mixed", nil)
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	want := "First string\n\nSecond map\n\nThird array item\n\nFourth array item"
	if got != want {
		t.Fatalf("GetPrompt = %q, want %q", got, want)
	}
}

func TestNotifyContextRejectsUnmarshalableParams(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	c := &Conn{
		cfg:      ServerConfig{Name: "bad-notify", Transport: "stdio"},
		stdin:    pw,
		pending:  map[int64]chan rpcResult{},
		closedCh: make(chan struct{}),
	}
	if err := c.notifyContext(context.Background(), "notifications/test", map[string]any{"bad": make(chan int)}); err == nil {
		t.Fatal("notifyContext with unmarshalable params should fail")
	}
}
