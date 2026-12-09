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
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/config"
	"github.com/google/uuid"
)

func TestResolvePolicyAndZeroIOWhenDisabled(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("AFFER_TELEMETRY", "")
	t.Setenv("AFFER_TELEMETRY_ENDPOINT", "")
	t.Setenv("DO_NOT_TRACK", "")

	// A zero-value config is disabled and must perform zero filesystem writes.
	rec := NewRecorder(&config.TelemetryConfig{}, tmp, "0.0.1")
	if rec.Enabled() {
		t.Fatal("expected telemetry disabled by default")
	}
	rec.RecordCLICommand("run", 0, 12*time.Millisecond, true)
	rec.RecordSlashCommand("/diff", "tui")
	if err := rec.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "telemetry")); !os.IsNotExist(err) {
		t.Fatalf("disabled telemetry must not create telemetry directory")
	}

	// DO_NOT_TRACK=1 forces off even when config + AFFER_TELEMETRY request remote export.
	t.Setenv("AFFER_TELEMETRY", "remote")
	t.Setenv("AFFER_TELEMETRY_ENDPOINT", "https://telemetry.example.com/v1/events")
	t.Setenv("DO_NOT_TRACK", "1")
	pol := ResolvePolicy(&config.TelemetryConfig{
		Enabled:  true,
		Mode:     ModeRemote,
		Endpoint: "https://telemetry.example.com/v1/events",
	})
	if pol.Enabled || pol.Mode != ModeOff || pol.DisabledBy != "DO_NOT_TRACK" {
		t.Fatalf("expected DO_NOT_TRACK override, got %+v", pol)
	}

	// AFFER_TELEMETRY=local works offline without DO_NOT_TRACK.
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("AFFER_TELEMETRY", "local")
	polLocal := ResolvePolicy(&config.TelemetryConfig{Enabled: false})
	if !polLocal.Enabled || polLocal.Mode != ModeLocal {
		t.Fatalf("expected AFFER_TELEMETRY=local active, got %+v", polLocal)
	}
}

func TestSetPolicyTogglesRecorderLive(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("AFFER_TELEMETRY", "")
	t.Setenv("AFFER_TELEMETRY_ENDPOINT", "")
	t.Setenv("DO_NOT_TRACK", "")

	rec := NewRecorder(&config.TelemetryConfig{Enabled: false, Mode: ModeOff}, tmp, "0.0.1")
	if rec.Enabled() {
		t.Fatal("expected disabled recorder")
	}

	rec.SetPolicy(&config.TelemetryConfig{
		Enabled:  true,
		Mode:     ModeRemote,
		Endpoint: "https://telemetry.example.com/v1/events",
	})
	if !rec.Enabled() || rec.Policy().Mode != ModeRemote {
		t.Fatalf("expected live enable, got %+v", rec.Policy())
	}
	rec.RecordCLICommand("doctor", 0, time.Millisecond, true)
	if rec.QueuedCount() != 1 {
		t.Fatalf("expected one queued event, got %d", rec.QueuedCount())
	}

	rec.SetPolicy(&config.TelemetryConfig{Enabled: false, Mode: ModeOff})
	if rec.Enabled() || rec.Policy().Mode != ModeOff {
		t.Fatalf("expected live disable, got %+v", rec.Policy())
	}
	if rec.QueuedCount() != 0 {
		t.Fatalf("disable must drop queued events, got %d", rec.QueuedCount())
	}
}

func TestSanitizeSignatureStripsSecretsAndPaths(t *testing.T) {
	raw := `GetFileAttributesEx C:\Users\alice\secret\repo\foo.go: fail with sk-secret1234567890 token=Bearer my-jwt-tok id=550e8400-e29b-41d4-a716-446655440000`
	got := SanitizeSignature(raw)
	for _, forbidden := range []string{"alice", `C:\Users`, "sk-secret", "my-jwt-tok", "550e8400"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("sanitized signature leaked %q: %q", forbidden, got)
		}
	}
	if !strings.Contains(got, "<path>") || !strings.Contains(got, "<uuid>") || !strings.Contains(got, "sk-***") {
		t.Fatalf("unexpected sanitized signature format: %q", got)
	}
}

func TestSanitizeSignatureStripsNonstandardAndRelativePaths(t *testing.T) {
	raw := "open /workspace/acme/private/token.go: no such file; also src secret/config.yaml and ~/keys/id_rsa"
	got := SanitizeSignature(raw)
	for _, forbidden := range []string{"acme", "token.go", "config.yaml", "id_rsa", "/workspace", "src secret"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("sanitized signature leaked %q: %q", forbidden, got)
		}
	}
}

func TestLocalJSONLRemoteBatchAndStatsSummary(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("AFFER_TELEMETRY", "")
	t.Setenv("AFFER_TELEMETRY_ENDPOINT", "")

	var mu sync.Mutex
	var received []BatchEnvelope
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/events" || r.Method != http.MethodPost {
			http.Error(w, "bad route", http.StatusNotFound)
			return
		}
		var env BatchEnvelope
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, env)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	rec := NewRecorder(&config.TelemetryConfig{
		Enabled:  true,
		Mode:     ModeRemote,
		Endpoint: srv.URL + "/v1/events",
	}, tmp, "0.2.0")

	rec.RecordCLICommand("tui", 0, 1200*time.Millisecond, false)
	rec.RecordCLICommand("run", 1, 450*time.Millisecond, true)
	rec.RecordSlashCommand("/diff", "tui")
	rec.RecordSlashCommand("plan", "tui")

	rec.RecordProviderCall(ProviderCallInput{ModelRef: "gemini/gemini-3.8-flash", HTTPStatus: 200, ErrorKind: "ok", LatencyMs: 420})
	rec.RecordProviderCall(ProviderCallInput{ModelRef: "gemini/gemini-3.8-flash", HTTPStatus: 429, RetryCount: 1, LatencyMs: 810})
	rec.RecordProviderCall(ProviderCallInput{ModelRef: "openrouter/model", HTTPStatus: 0, ErrorKind: "stream_drop", LatencyMs: 950})

	// Session turn 1 with failure signals
	rec.RecordTurnUsage(TurnUsageInput{
		SessionKind: "run", Ephemeral: true, ModelRef: "gemini/gemini-3.8-flash",
		HarnessVersion: "hrn_old111111111", PermissionMode: "plan",
		InputTokens: 1000, OutputTokens: 300, CacheTokens: 200, CostUSD: 0.012,
		DurationMs: 900, Rounds: 2, ToolCalls: 3, ToolErrors: 2, TurnStatus: "done",
	})
	rec.RecordFailureSignal(FailureSignalInput{
		FailureClass: "invalid_tool_args", ModelRef: "gemini/gemini-3.8-flash",
		Tool: "ls", HarnessVersion: "hrn_old111111111", PermissionMode: "default",
		Signature: `invalid_json_args:ls C:\Users\bob\proj`,
	})
	rec.RecordFailureSignal(FailureSignalInput{
		FailureClass: "invalid_tool_args", ModelRef: "gemini/gemini-3.8-flash",
		Tool: "ls", HarnessVersion: "hrn_old111111111", PermissionMode: "default",
		Signature: "invalid_json_args:ls",
	})

	// Session turns 2-3 with clean completion
	rec.RecordTurnUsage(TurnUsageInput{
		SessionKind: "tui", ModelRef: "anthropic/claude-sonnet-5-5",
		HarnessVersion: "hrn_new222222222", PermissionMode: "acceptEdits",
		InputTokens: 2000, OutputTokens: 500, CostUSD: 0.028,
		DurationMs: 600, Rounds: 1, ToolCalls: 2, ToolErrors: 0, TurnStatus: "done",
	})
	rec.RecordTurnUsage(TurnUsageInput{
		SessionKind: "tui", ModelRef: "anthropic/claude-sonnet-5-5",
		HarnessVersion: "hrn_new222222222", PermissionMode: "acceptEdits",
		InputTokens: 1500, OutputTokens: 250, CostUSD: 0.020,
		DurationMs: 500, Rounds: 1, ToolCalls: 1, ToolErrors: 0, TurnStatus: "done",
	})

	if rec.QueuedCount() != 12 {
		t.Fatalf("expected 12 queued remote events, got %d", rec.QueuedCount())
	}
	if err := rec.Flush(context.Background()); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}
	if rec.QueuedCount() != 0 {
		t.Fatalf("expected queue emptied after Flush, got %d", rec.QueuedCount())
	}

	mu.Lock()
	if len(received) != 1 || received[0].Schema != 1 || len(received[0].Events) != 12 {
		t.Fatalf("unexpected remote payload: %+v", received)
	}
	for _, ev := range received[0].Events {
		if strings.Contains(ev.Signature, "bob") {
			t.Fatalf("remote batch leaked local path: %+v", ev)
		}
	}
	mu.Unlock()

	rep, err := Summarize(rec.EventsPath(), StatsOptions{})
	if err != nil {
		t.Fatalf("Summarize failed: %v", err)
	}
	if rep.TotalTurns != 3 || rep.EphemeralTurns != 1 || rep.TotalSignals != 2 {
		t.Fatalf("unexpected usage totals: %+v", rep)
	}
	if rep.TotalCostUSD < 0.059 || rep.TotalCostUSD > 0.061 {
		t.Fatalf("expected cost ~0.060, got %.6f", rep.TotalCostUSD)
	}
	if len(rep.Providers) != 2 || len(rep.Hotspots) != 1 || rep.Hotspots[0].Count != 2 {
		t.Fatalf("unexpected providers/hotspots: prov=%+v hotspots=%+v", rep.Providers, rep.Hotspots)
	}

	// Inspect & Clear verification
	latest, err := Inspect(rec.EventsPath(), 3)
	if err != nil || len(latest) != 3 {
		t.Fatalf("Inspect failed: len=%d err=%v", len(latest), err)
	}
	if cleared, err := Clear(rec.EventsPath()); err != nil || !cleared {
		t.Fatalf("Clear failed: cleared=%v err=%v", cleared, err)
	}
	if evs, _ := ReadEvents(rec.EventsPath()); len(evs) != 0 {
		t.Fatalf("expected 0 events after Clear, got %d", len(evs))
	}
}

func TestConcurrentInstallIDAtomicNoTempLeftovers(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("AFFER_TELEMETRY", "")
	t.Setenv("DO_NOT_TRACK", "")

	const workers = 12
	ids := make([]string, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			rec := NewRecorder(&config.TelemetryConfig{Enabled: true, Mode: ModeLocal}, tmp, "0.1.0")
			ids[idx] = rec.InstallID()
		}(i)
	}
	close(start)
	wg.Wait()

	for i, id := range ids {
		if id == "" {
			t.Fatalf("worker %d got empty install ID", i)
		}
		if _, err := uuid.Parse(id); err != nil {
			t.Fatalf("worker %d got invalid UUID %q: %v", i, id, err)
		}
	}

	// Verify no .install-id-*.tmp files remain on disk.
	telDir := filepath.Join(tmp, "telemetry")
	entries, err := os.ReadDir(telDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", telDir, err)
	}
	for _, ent := range entries {
		if strings.HasSuffix(ent.Name(), ".tmp") {
			t.Fatalf("leftover temp file in telemetry dir: %s", ent.Name())
		}
	}
}
