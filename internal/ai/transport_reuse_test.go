package ai

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

func TestHTTPKeepAliveConnectionReusedAcrossStreamingRounds(t *testing.T) {
	var newConns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	prov, err := NewProvider(ProviderConfig{
		Name:    "keepalive-test",
		Type:    "openai-compatible",
		BaseURL: srv.URL,
		APIKey:  "sk-test",
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	defer prov.Close()

	for round := 0; round < 4; round++ {
		ch, err := prov.Chat(context.Background(), ChatRequest{
			Model:    "test-model",
			Messages: []schema.Message{{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartText, Text: "ping"}}}},
		})
		if err != nil {
			t.Fatalf("round %d Chat: %v", round, err)
		}
		gotText := false
		for ev := range ch {
			if ev.Type == "error" {
				t.Fatalf("round %d error: %s", round, ev.Message)
			}
			if ev.Type == "text_delta" && ev.Text == "hi" {
				gotText = true
			}
		}
		if !gotText {
			t.Fatalf("round %d missing text delta", round)
		}
	}

	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected 1 reused TCP connection across 4 streaming SSE rounds, got %d new connections", got)
	}
}

func TestLoadCatalogCachesByFileStatAndInvalidatesOnChange(t *testing.T) {
	dir := t.TempDir()
	first := map[string]schema.ModelPrice{
		"custom/m1": {ContextWindow: 64000, DefaultMaxTokens: 8192, Input: 0.5, Output: 1.5},
	}
	if err := SaveCatalog(dir, first); err != nil {
		t.Fatalf("SaveCatalog first: %v", err)
	}

	loaded1 := LoadCatalog(dir)
	if loaded1["custom/m1"].ContextWindow != 64000 {
		t.Fatalf("loaded1 = %+v, want ContextWindow 64000", loaded1)
	}
	// Mutating returned map must not corrupt cached entry.
	loaded1["custom/m1"] = schema.ModelPrice{ContextWindow: 1}
	loaded2 := LoadCatalog(dir)
	if loaded2["custom/m1"].ContextWindow != 64000 {
		t.Fatalf("cache entry was mutated by caller: %+v", loaded2)
	}

	// Updating the file with a distinct size/mtime must invalidate the cache.
	second := map[string]schema.ModelPrice{
		"custom/m1": {ContextWindow: 128000, DefaultMaxTokens: 16384, Input: 0.5, Output: 1.5},
		"custom/m2": {ContextWindow: 32000, DefaultMaxTokens: 4096, Input: 0.2, Output: 0.4},
	}
	if err := SaveCatalog(dir, second); err != nil {
		t.Fatalf("SaveCatalog second: %v", err)
	}
	// Bump mtime explicitly on filesystems with coarse timestamp resolution.
	catPath := filepath.Join(dir, "model-catalog.json")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(catPath, future, future)

	loaded3 := LoadCatalog(dir)
	if loaded3["custom/m1"].ContextWindow != 128000 || loaded3["custom/m2"].ContextWindow != 32000 {
		t.Fatalf("cache did not invalidate on file update: %+v", loaded3)
	}
}

func BenchmarkEffectiveCatalog(b *testing.B) {
	dir := b.TempDir()
	_ = SaveCatalog(dir, map[string]schema.ModelPrice{
		"custom/fast": {ContextWindow: 200000, DefaultMaxTokens: 16384, Input: 0.1, Output: 0.2},
	})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = EffectiveCatalog(dir)
	}
}
