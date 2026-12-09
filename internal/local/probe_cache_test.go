package local

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

func TestProbeModelTTLCacheHitExpiryAndConcurrency(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/show" {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"capabilities":["tools","thinking"],"model_info":{"qwen3.context_length":65536},"details":{"family":"qwen3","parameter_size":"8B"}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	origNow := probeNowFn
	InvalidateProbeCache()
	t.Cleanup(func() {
		probeNowFn = origNow
		InvalidateProbeCache()
	})

	var clockMu sync.Mutex
	cur := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	probeNowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}

	// Prime the cache.
	price, prof := EnrichModelPrice(context.Background(), "ollama", srv.URL, "qwen3:8b", schema.ModelPrice{}, 1500)
	if prof == nil || price.ContextWindow != 65536 || hits.Load() != 1 {
		t.Fatalf("initial probe failed: hits=%d price=%+v prof=%+v", hits.Load(), price, prof)
	}

	// Concurrent reads within TTL must all hit cache without extra HTTP calls.
	clockMu.Lock()
	cur = cur.Add(30 * time.Second)
	clockMu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, pr := EnrichModelPrice(context.Background(), "ollama", srv.URL, "qwen3:8b", schema.ModelPrice{}, 1500)
			if pr == nil || p.ContextWindow != 65536 {
				t.Errorf("cached probe returned wrong context window: %+v", p)
			}
		}()
	}
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HTTP hit within TTL, got %d", hits.Load())
	}

	// Advancing past 60s TTL triggers a fresh probe.
	clockMu.Lock()
	cur = cur.Add(31 * time.Second)
	clockMu.Unlock()
	if _, err := ProbeModel(context.Background(), "ollama", srv.URL, "qwen3:8b"); err != nil {
		t.Fatalf("probe after TTL: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 HTTP hits after TTL expiry, got %d", hits.Load())
	}

	// Explicit invalidation forces refresh even within TTL.
	InvalidateProbeCache()
	if _, err := ProbeModel(context.Background(), "ollama", srv.URL, "qwen3:8b"); err != nil {
		t.Fatalf("probe after invalidate: %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("expected 3 HTTP hits after InvalidateProbeCache, got %d", hits.Load())
	}
}

func TestProbeOllamaParallelShow(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[
				{"name":"m0"},{"name":"m1"},{"name":"m2"},
				{"name":"m3"},{"name":"m4"},{"name":"m5"}
			]}`))
		case "/api/show":
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(60 * time.Millisecond)
			inFlight.Add(-1)
			var req struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_, _ = fmt.Fprintf(w, `{"capabilities":["tools"],"model_info":{"llama.context_length":32768},"details":{"family":"%s"}}`, req.Model)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	start := time.Now()
	st := ProbeServer(context.Background(), "ollama", "ollama", srv.URL)
	elapsed := time.Since(start)

	if !st.Reachable || len(st.Models) != 6 {
		t.Fatalf("unexpected ProbeServer status: %+v", st)
	}
	for i, m := range st.Models {
		want := fmt.Sprintf("m%d", i)
		if m.ModelID != want || m.Family != want || m.ContextWindow != 32768 {
			t.Fatalf("model[%d] = %+v, want ModelID/Family=%q ctx=32768", i, m, want)
		}
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected parallel /api/show calls (maxInFlight >= 2), got %d", maxInFlight.Load())
	}
	if elapsed >= 320*time.Millisecond {
		t.Fatalf("parallel /api/show took too long: %v (sequential would be ~360ms)", elapsed)
	}
}
