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

func TestProbeServerInfersKindBeforeDefaultURL(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	stVLLM := ProbeServer(ctx, "vllm", "", "")
	if stVLLM.Kind != "vllm" || stVLLM.RootURL != EndpointRoot(DefaultVLLMBaseURL) {
		t.Fatalf("vllm ProbeServer = %+v, want kind=vllm root=http://127.0.0.1:8000", stVLLM)
	}

	stLlama := ProbeServer(ctx, "llamacpp", "", "")
	if stLlama.Kind != "llamacpp" || stLlama.RootURL != EndpointRoot(DefaultLlamaCppBaseURL) {
		t.Fatalf("llamacpp ProbeServer = %+v, want kind=llamacpp root=http://127.0.0.1:8080", stLlama)
	}
}

func TestProbeModelCanceledNotCachedErrorShortTTLAndBoundedCache(t *testing.T) {
	var failMode atomic.Bool
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/show" {
			hits.Add(1)
			if failMode.Load() {
				http.Error(w, "temporary failure", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"capabilities":["tools"],"model_info":{"llama.context_length":32768}}`))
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
	cur := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	probeNowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}

	// 1. Canceled context must NOT poison cache for a subsequent live call.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ProbeModel(canceledCtx, "ollama", srv.URL, "llama3:8b"); err == nil {
		t.Fatalf("expected error on canceled context")
	}
	dm, err := ProbeModel(context.Background(), "ollama", srv.URL, "llama3:8b")
	if err != nil || dm == nil || dm.ContextWindow != 32768 {
		t.Fatalf("live call after canceled probe failed: dm=%+v err=%v", dm, err)
	}

	// 2. Genuine server error uses short probeErrorCacheTTL (5s).
	InvalidateProbeCache()
	failMode.Store(true)
	hitsBefore := hits.Load()
	if _, err := ProbeModel(context.Background(), "ollama", srv.URL, "err-model"); err == nil {
		t.Fatalf("expected 503 error")
	}
	// Within 5s: cached error, no extra HTTP call.
	clockMu.Lock()
	cur = cur.Add(2 * time.Second)
	clockMu.Unlock()
	if _, err := ProbeModel(context.Background(), "ollama", srv.URL, "err-model"); err == nil {
		t.Fatalf("expected cached 503 error within 5s")
	}
	if hits.Load() != hitsBefore+1 {
		t.Fatalf("expected cached error hit without second HTTP call, hits=%d", hits.Load()-hitsBefore)
	}
	// Past 5s: expires and retries, succeeding when server recovers.
	failMode.Store(false)
	clockMu.Lock()
	cur = cur.Add(4 * time.Second)
	clockMu.Unlock()
	dm, err = ProbeModel(context.Background(), "ollama", srv.URL, "err-model")
	if err != nil || dm == nil || dm.ContextWindow != 32768 {
		t.Fatalf("expected recovery after 5s error TTL, dm=%+v err=%v", dm, err)
	}

	// 3. Cache stays bounded <= maxProbeCacheEntries under >300 unique keys.
	InvalidateProbeCache()
	for i := 0; i < maxProbeCacheEntries+60; i++ {
		clockMu.Lock()
		cur = cur.Add(10 * time.Millisecond)
		clockMu.Unlock()
		if _, err := ProbeModel(context.Background(), "ollama", srv.URL, fmt.Sprintf("model-%03d", i)); err != nil {
			t.Fatalf("probe model-%03d failed: %v", i, err)
		}
	}
	probeCacheMu.Lock()
	cacheSize := len(probeCache)
	probeCacheMu.Unlock()
	if cacheSize > maxProbeCacheEntries {
		t.Fatalf("probeCache size = %d, exceeds max %d", cacheSize, maxProbeCacheEntries)
	}
}

func TestProbeAllNormalizesOverridesAndOrdersDeterministically(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	custom := map[string]string{
		"Ollama":    "http://127.0.0.1:11435",
		"llama.cpp": "http://127.0.0.1:8081",
		"zlocal":    "http://127.0.0.1:9002",
		"alocal":    "http://127.0.0.1:9001",
	}
	for run := 0; run < 10; run++ {
		statuses := ProbeAll(ctx, custom)
		if len(statuses) != 5 {
			t.Fatalf("run %d expected 5 targets (3 builtins overridden + 2 custom), got %d: %+v", run, len(statuses), statuses)
		}
		if statuses[0].Provider != "ollama" || statuses[0].RootURL != "http://127.0.0.1:11435" {
			t.Fatalf("ollama override not applied: %+v", statuses[0])
		}
		if statuses[1].Provider != "llamacpp" || statuses[1].RootURL != "http://127.0.0.1:8081" {
			t.Fatalf("llama.cpp override not applied: %+v", statuses[1])
		}
		if statuses[3].Provider != "alocal" || statuses[4].Provider != "zlocal" {
			t.Fatalf("custom endpoints not sorted deterministically: %+v, %+v", statuses[3], statuses[4])
		}
	}
}

func TestShowOllamaModelDeterministicContextLength(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model_info": {
				"general.context_length": 4096,
				"llama.context_length": 131072,
				"qwen3.context_length": 65536
			}
		}`))
	}))
	defer srv.Close()

	for i := 0; i < 20; i++ {
		dm, err := showOllamaModel(context.Background(), srv.Client(), "ollama", srv.URL, "test:latest")
		if err != nil {
			t.Fatalf("showOllamaModel run %d: %v", i, err)
		}
		// Model-specific (non-general.) keys preferred, lexicographically first is llama.context_length (131072).
		if dm.ContextWindow != 131072 {
			t.Fatalf("run %d ContextWindow = %d, want 131072", i, dm.ContextWindow)
		}
	}
}

func TestProbeNilContextDoesNotPanic(t *testing.T) {
	InvalidateProbeCache()
	t.Cleanup(InvalidateProbeCache)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen3:8b"}]}`))
		case "/api/show":
			_, _ = w.Write([]byte(`{"details":{"parameter_size":"8B"},"model_info":{"general.context_length":32768}}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"demo-model"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. ProbeServer with nil ctx.
	st := ProbeServer(nil, "ollama", "ollama", srv.URL)
	if !st.Reachable || len(st.Models) != 1 || st.Models[0].ModelID != "qwen3:8b" {
		t.Fatalf("ProbeServer(nil, ...) = %+v, want reachable with qwen3:8b", st)
	}

	// 2. ProbeModel with nil ctx.
	dm, err := ProbeModel(nil, "ollama", srv.URL, "qwen3:8b")
	if err != nil || dm == nil || dm.ContextWindow != 32768 {
		t.Fatalf("ProbeModel(nil, ...) = (%+v, %v), want ContextWindow=32768", dm, err)
	}

	// 3. ProbeAll with nil ctx (override all 3 default providers to local httptest server).
	results := ProbeAll(nil, map[string]string{
		"ollama":   srv.URL,
		"llamacpp": srv.URL,
		"vllm":     srv.URL,
	})
	if len(results) != 3 {
		t.Fatalf("ProbeAll(nil, ...) len = %d, want 3", len(results))
	}
	for _, r := range results {
		if !r.Reachable {
			t.Errorf("ProbeAll(nil, ...) provider %q unreachable: %+v", r.Provider, r)
		}
	}
}
