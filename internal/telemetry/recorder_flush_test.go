package telemetry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

func TestFlushAndCloseSerializeConcurrentDelivery(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once

	var (
		mu       sync.Mutex
		inFlight int32
		maxConc  int32
		received []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := atomic.AddInt32(&inFlight, 1)
		defer atomic.AddInt32(&inFlight, -1)
		for {
			prev := atomic.LoadInt32(&maxConc)
			if cur <= prev || atomic.CompareAndSwapInt32(&maxConc, prev, cur) {
				break
			}
		}

		var env BatchEnvelope
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		firstOnce.Do(func() {
			close(firstStarted)
			<-releaseFirst
		})

		mu.Lock()
		for _, ev := range env.Events {
			received = append(received, ev.Command)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rec := NewRecorder(&config.TelemetryConfig{
		Enabled:  true,
		Mode:     ModeRemote,
		Endpoint: srv.URL,
	}, t.TempDir(), "test")

	rec.RecordCLICommand("first", 0, time.Millisecond, false)

	flushDone := make(chan error, 1)
	go func() {
		flushDone <- rec.Flush(context.Background())
	}()

	<-firstStarted
	// Recording while Flush is in-flight must not block on flushMu.
	rec.RecordCLICommand("second", 0, time.Millisecond, false)

	closeDone := make(chan struct{})
	go func() {
		rec.Close()
		close(closeDone)
	}()

	// Close must wait for the in-flight Flush to finish.
	select {
	case <-closeDone:
		t.Fatal("Close returned while first Flush was still in-flight")
	case <-time.After(40 * time.Millisecond):
	}

	close(releaseFirst)
	if err := <-flushDone; err != nil {
		t.Fatalf("first Flush failed: %v", err)
	}
	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not finish after first Flush completed")
	}

	if got := atomic.LoadInt32(&maxConc); got != 1 {
		t.Fatalf("max concurrent remote batches = %d, want 1", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 || received[0] != "first" || received[1] != "second" {
		t.Fatalf("received commands = %v, want [first second]", received)
	}
}

func TestMarkNoticeShownCreatesMissingParentDir(t *testing.T) {
	freshDataDir := filepath.Join(t.TempDir(), "nested", "new-data-dir")
	rec := NewRecorder(&config.TelemetryConfig{
		Enabled: true,
		Mode:    ModeLocal,
	}, freshDataDir, "test")

	if !rec.NoticePending() {
		t.Fatal("expected NoticePending() == true on fresh nonexistent dataDir")
	}
	rec.MarkNoticeShown()
	if rec.NoticePending() {
		t.Fatal("expected NoticePending() == false after MarkNoticeShown()")
	}
}

func TestFlushFailureDoesNotRestoreQueueAfterConcurrentDisable(t *testing.T) {
	inHandler := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inHandler)
		<-release
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	rec := NewRecorder(&config.TelemetryConfig{
		Enabled:  true,
		Mode:     ModeRemote,
		Endpoint: srv.URL,
	}, t.TempDir(), "test")

	for i := 0; i < 5; i++ {
		rec.RecordCLICommand("run", 0, time.Millisecond, false)
	}
	if got := rec.QueuedCount(); got != 5 {
		t.Fatalf("QueuedCount()=%d, want 5", got)
	}

	flushErr := make(chan error, 1)
	go func() {
		flushErr <- rec.Flush(context.Background())
	}()

	<-inHandler
	// Disable telemetry while Flush is in-flight.
	rec.SetPolicy(&config.TelemetryConfig{Enabled: false, Mode: ModeOff})
	close(release)

	if err := <-flushErr; err == nil {
		t.Fatal("expected Flush to return HTTP 503 error")
	}
	if got := rec.QueuedCount(); got != 0 {
		t.Fatalf("expected QueuedCount()==0 after concurrent disable, got %d", got)
	}
}

func TestWriteInstallIDAtomicOverwritesAndBoundedReadRejectsOversized(t *testing.T) {
	dir := t.TempDir()
	idPath := filepath.Join(dir, "telemetry", "install-id")

	if err := writeInstallIDAtomic(idPath, "first-id"); err != nil {
		t.Fatalf("first writeInstallIDAtomic: %v", err)
	}
	if err := writeInstallIDAtomic(idPath, "second-id"); err != nil {
		t.Fatalf("second writeInstallIDAtomic overwrite: %v", err)
	}
	got, err := readBoundedInstallID(idPath)
	if err != nil || got != "second-id" {
		t.Fatalf("readBoundedInstallID() = (%q, %v), want (%q, nil)", got, err, "second-id")
	}

	// Oversized (>1 KiB) file must be rejected by readBoundedInstallID.
	if err := os.WriteFile(idPath, []byte(strings.Repeat("x", maxInstallIDBytes+16)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBoundedInstallID(idPath); err == nil {
		t.Fatal("expected error reading oversized install-id file")
	}
}
