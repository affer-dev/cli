package telemetry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/config"
)

func TestFlushMoreThan100EventsNoDeadlockNoLoss(t *testing.T) {
	const totalEvents = 250

	var mu sync.Mutex
	var batchSizes []int
	var received int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env BatchEnvelope
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		// Enforce the Cloudflare Worker's exact MAX_BATCH_EVENTS = 100 contract.
		if len(env.Events) > 100 {
			http.Error(w, "batch too large", http.StatusBadRequest)
			return
		}
		mu.Lock()
		batchSizes = append(batchSizes, len(env.Events))
		received += len(env.Events)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := &config.TelemetryConfig{
		Enabled:  true,
		Mode:     ModeRemote,
		Endpoint: srv.URL,
	}
	rec := NewRecorder(cfg, t.TempDir(), "test")
	for i := 0; i < totalEvents; i++ {
		rec.RecordCLICommand("run", 0, time.Millisecond, false)
	}
	if got := rec.QueuedCount(); got != totalEvents {
		t.Fatalf("QueuedCount()=%d, want %d", got, totalEvents)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rec.Flush(ctx); err != nil {
		t.Fatalf("Flush(%d events) failed: %v", totalEvents, err)
	}
	if got := rec.QueuedCount(); got != 0 {
		t.Fatalf("expected empty queue after Flush, got %d pending", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if received != totalEvents {
		t.Fatalf("received %d events, want %d (batches=%v)", received, totalEvents, batchSizes)
	}
	if len(batchSizes) != 3 || batchSizes[0] != 100 || batchSizes[1] != 100 || batchSizes[2] != 50 {
		t.Fatalf("unexpected chunk sizes: %v (want [100 100 50])", batchSizes)
	}
}

func TestFlushRestoresOnlyUnsentTailOnChunkFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			http.Error(w, "transient error", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rec := NewRecorder(&config.TelemetryConfig{
		Enabled:  true,
		Mode:     ModeRemote,
		Endpoint: srv.URL,
	}, t.TempDir(), "test")

	for i := 0; i < 150; i++ {
		rec.RecordCLICommand("run", 0, time.Millisecond, false)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rec.Flush(ctx); err == nil {
		t.Fatal("expected error on 2nd chunk failure")
	}
	if got := rec.QueuedCount(); got != 50 {
		t.Fatalf("expected only unsent tail (50) restored, got %d", got)
	}
	// Retry succeeds and drains remaining 50 without losing or duplicating the first 100.
	if err := rec.Flush(ctx); err != nil {
		t.Fatalf("retry Flush failed: %v", err)
	}
	if got := rec.QueuedCount(); got != 0 {
		t.Fatalf("expected 0 pending after retry, got %d", got)
	}
}
