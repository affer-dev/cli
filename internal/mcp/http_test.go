package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestStartHTTPURLValidation(t *testing.T) {
	bad := []string{
		"",
		"://missing-scheme",
		"file:///etc/passwd",
		"ftp://example.com/mcp",
		"http://",
		"https:///no-host",
	}
	for _, raw := range bad {
		c := &Conn{cfg: ServerConfig{URL: raw}}
		if err := c.startHTTP(); err == nil {
			t.Fatalf("startHTTP(%q) succeeded, want error", raw)
		}
	}

	good := []string{
		"http://127.0.0.1:8080/mcp",
		"https://mcp.example.com/v1",
	}
	for _, raw := range good {
		c := &Conn{cfg: ServerConfig{URL: raw}}
		if err := c.startHTTP(); err != nil {
			t.Fatalf("startHTTP(%q) error = %v, want nil", raw, err)
		}
	}
}

func TestReadJSONResponseIgnoresNotificationsAndEnforcesLimit(t *testing.T) {
	ch0 := make(chan rpcResult, 1)
	c := &Conn{
		pending: map[int64]chan rpcResult{0: ch0},
	}

	// Notification (no id, has method) must not deliver to pending id 0.
	delivered, err := c.readJSONResponse(strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/progress","params":{}}`), 0)
	if err != nil || delivered {
		t.Fatalf("notification readJSONResponse = (%v, %v), want (false, nil)", delivered, err)
	}
	select {
	case res := <-ch0:
		t.Fatalf("notification unexpectedly delivered to pending id 0: %+v", res)
	default:
	}

	// Missing id without method also ignored.
	delivered, err = c.readJSONResponse(strings.NewReader(`{"jsonrpc":"2.0","result":{"ok":true}}`), 0)
	if err != nil || delivered {
		t.Fatalf("missing-id readJSONResponse = (%v, %v), want (false, nil)", delivered, err)
	}

	// Body exceeding maxMCPHTTPBodyBytes returns explicit size-limit error.
	oversized := bytes.NewReader(bytes.Repeat([]byte("x"), maxMCPHTTPBodyBytes+1))
	delivered, err = c.readJSONResponse(oversized, 1)
	if err == nil || !strings.Contains(err.Error(), "exceeds") || delivered {
		t.Fatalf("oversized readJSONResponse = (%v, %v), want explicit size-limit error", delivered, err)
	}
}

func TestReadSSEResponseBOMAndSizeLimit(t *testing.T) {
	ch := make(chan rpcResult, 1)
	c := &Conn{
		pending: map[int64]chan rpcResult{7: ch},
	}

	// Leading UTF-8 BOM before first data: line must still parse.
	stream := "\xef\xbb\xbfdata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"ok\":true}}\n\n"
	delivered, err := c.readSSEResponse(strings.NewReader(stream), 7)
	if err != nil || !delivered {
		t.Fatalf("BOM SSE readSSEResponse = (%v, %v), want (true, nil)", delivered, err)
	}
	res := <-ch
	if string(res.result) != `{"ok":true}` {
		t.Fatalf("SSE result = %s, want {\"ok\":true}", res.result)
	}

	// Multi-line data: event exceeding maxMCPHTTPBodyBytes must error.
	var huge bytes.Buffer
	chunk := "data: " + strings.Repeat("a", 1024*1024) + "\n"
	for i := 0; i < 9; i++ {
		huge.WriteString(chunk)
	}
	huge.WriteByte('\n')
	delivered, err = c.readSSEResponse(&huge, 7)
	if err == nil || !strings.Contains(err.Error(), "exceeds") || delivered {
		t.Fatalf("oversized SSE readSSEResponse = (%v, %v), want explicit size-limit error", delivered, err)
	}
}

func TestHTTPWrite204AndCaseInsensitiveSSEContentType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/notify":
			w.WriteHeader(http.StatusNoContent)
		case "/sse":
			w.Header().Set("Content-Type", "Text/Event-Stream; charset=utf-8")
			_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"id\":42,\"result\":{\"status\":\"ok\"}}\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 204 No Content for notification (!expectReply).
	cNotify := &Conn{
		cfg:     ServerConfig{URL: srv.URL + "/notify"},
		pending: map[int64]chan rpcResult{},
	}
	if err := cNotify.httpWrite(context.Background(), 0, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), false); err != nil {
		t.Fatalf("httpWrite 204 notification error = %v, want nil", err)
	}

	// Case-insensitive Text/Event-Stream Content-Type.
	ch := make(chan rpcResult, 1)
	cSSE := &Conn{
		cfg:     ServerConfig{URL: srv.URL + "/sse"},
		pending: map[int64]chan rpcResult{42: ch},
	}
	if err := cSSE.httpWrite(context.Background(), 42, []byte(`{"jsonrpc":"2.0","id":42,"method":"ping"}`), true); err != nil {
		t.Fatalf("httpWrite case-insensitive SSE error = %v, want nil", err)
	}
	res := <-ch
	if string(res.result) != `{"status":"ok"}` {
		t.Fatalf("SSE result = %s, want {\"status\":\"ok\"}", res.result)
	}
}

func TestHTTPSessionExpired404ReinitializesAndRetries(t *testing.T) {
	var (
		initCount atomic.Int32
		toolCount atomic.Int32
		mu        sync.Mutex
		activeSID = "sid-v1"
		expired   bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     *int64         `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			sid := fmt.Sprintf("sid-v%d", n)
			mu.Lock()
			activeSID = sid
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", sid)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": protocolVersion,
					"capabilities":    map[string]any{},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{
						"name":        "echo",
						"description": "echo tool",
						"inputSchema": map[string]any{"type": "object"},
					}},
				},
			})
		case "tools/call":
			gotSID := r.Header.Get("Mcp-Session-Id")
			mu.Lock()
			wantSID := activeSID
			shouldExpire := !expired
			if shouldExpire {
				expired = true
			}
			mu.Unlock()
			if shouldExpire || gotSID != wantSID {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte("session expired"))
				return
			}
			toolCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "ok:" + gotSID}},
				},
			})
		}
	}))
	defer srv.Close()

	conn, err := Connect(context.Background(), ServerConfig{
		Name:      "demo",
		Transport: "http",
		URL:       srv.URL,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer conn.Close()

	// First tools/call hits 404 on sid-v1, transparently re-initializes to sid-v2, and succeeds.
	res, err := conn.callToolResult(context.Background(), "echo", map[string]any{"msg": "hi"})
	if err != nil {
		t.Fatalf("callToolResult after session expiry: %v", err)
	}
	if res.Text() != "ok:sid-v2" {
		t.Fatalf("got text %q, want %q", res.Text(), "ok:sid-v2")
	}
	if initCount.Load() != 2 {
		t.Fatalf("initialize calls = %d, want 2", initCount.Load())
	}
	if toolCount.Load() != 1 {
		t.Fatalf("successful tool calls = %d, want 1", toolCount.Load())
	}
}

func TestHTTP404WithoutSessionIDDoesNotRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("wrong endpoint"))
	}))
	defer srv.Close()

	c := &Conn{
		cfg:      ServerConfig{Name: "missing", Transport: "http", URL: srv.URL},
		pending:  map[int64]chan rpcResult{},
		closedCh: make(chan struct{}),
	}
	if err := c.startHTTP(); err != nil {
		t.Fatal(err)
	}
	_, err := c.rpc(context.Background(), "tools/list", map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "http 404") {
		t.Fatalf("expected http 404 error, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 request without retry when no Mcp-Session-Id was sent, got %d", hits.Load())
	}
}

func TestHTTPConcurrentToolCallsRaceFree(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     *int64         `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sid-concurrent")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{
						"name":        "ping",
						"description": "ping",
						"inputSchema": map[string]any{"type": "object"},
					}},
				},
			})
		case "tools/call":
			args, _ := req.Params["arguments"].(map[string]any)
			val := fmt.Sprint(args["n"])
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "pong:" + val}},
				},
			})
		}
	}))
	defer srv.Close()

	conn, err := Connect(context.Background(), ServerConfig{
		Name:      "pool",
		Transport: "http",
		URL:       srv.URL,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer conn.Close()

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(n int) {
			defer wg.Done()
			res, err := conn.callToolResult(context.Background(), "ping", map[string]any{"n": n})
			if err != nil {
				errs <- err
				return
			}
			want := fmt.Sprintf("pong:%d", n)
			if res.Text() != want {
				errs <- fmt.Errorf("got %q, want %q", res.Text(), want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestHTTPSSEResponseReusesKeepAliveConn(t *testing.T) {
	if mcpHTTPTransport.TLSClientConfig == nil || mcpHTTPTransport.TLSClientConfig.ClientSessionCache == nil {
		t.Fatal("mcpHTTPTransport missing TLS ClientSessionCache")
	}

	var newConns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID int64 `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		// Emit the matching RPC result followed by trailing SSE frames/newlines so
		// readSSEResponse returns before EOF; keep-alive reuse requires draining the tail.
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"seq\":%d}}\n\n", req.ID, req.ID)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n\n"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	c := &Conn{
		cfg:     ServerConfig{URL: srv.URL},
		pending: map[int64]chan rpcResult{},
	}
	for i := int64(1); i <= 5; i++ {
		ch := make(chan rpcResult, 1)
		c.pendMu.Lock()
		c.pending[i] = ch
		c.pendMu.Unlock()

		payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, i)
		if err := c.httpWrite(context.Background(), i, []byte(payload), true); err != nil {
			t.Fatalf("call %d httpWrite: %v", i, err)
		}
		res := <-ch
		want := fmt.Sprintf(`{"seq":%d}`, i)
		if string(res.result) != want {
			t.Fatalf("call %d result = %s, want %s", i, res.result, want)
		}
	}

	if got := newConns.Load(); got != 1 {
		t.Fatalf("opened %d TCP connections across 5 sequential SSE RPC calls, want 1 (keep-alive reuse)", got)
	}
}
