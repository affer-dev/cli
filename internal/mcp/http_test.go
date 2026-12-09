package mcp

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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
