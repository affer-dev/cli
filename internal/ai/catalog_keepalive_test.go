package ai

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestFetchCatalogKeepAliveReuse(t *testing.T) {
	var (
		newConns atomic.Int32
		failOnce atomic.Bool
	)
	failOnce.Store(true)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failOnce.Swap(false) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"upstream busy"}` + "\n\n"))
			return
		}
		// Include trailing whitespace/newlines after JSON so json.NewDecoder leaves unread bytes.
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o","context_length":128000}]}` + "   \n\n"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	cfg := ProviderConfig{
		Name:    "custom",
		Type:    "openai-compatible",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	}

	// First call returns 502 with error body; must drain & return socket to pool.
	if got := FetchCatalog(context.Background(), cfg); got != nil {
		t.Fatalf("first FetchCatalog on 502 = %+v, want nil", got)
	}

	// Subsequent 200 calls with trailing JSON whitespace must reuse the single TCP connection.
	for i := 0; i < 3; i++ {
		got := FetchCatalog(context.Background(), cfg)
		if got == nil {
			t.Fatalf("FetchCatalog %d returned nil, want models", i)
		}
		if p, ok := got["custom/gpt-4o"]; !ok || p.ContextWindow != 128000 {
			t.Fatalf("FetchCatalog %d model = (%+v, %v), want ContextWindow=128000", i, p, ok)
		}
	}

	if got := newConns.Load(); got != 1 {
		t.Fatalf("FetchCatalog opened %d TCP connections across 502 + 3x 200 calls, want 1", got)
	}
}
