package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseRunFlagsLoop(t *testing.T) {
	var out, errOut bytes.Buffer
	flags, code := parseRunFlags([]string{"--loop", "30s", "--loop-max", "3", "check status"}, &out, &errOut)
	if code != -1 || flags == nil {
		t.Fatalf("parseRunFlags failed: code=%d err=%s", code, errOut.String())
	}
	if flags.LoopInterval != 30*time.Second || flags.LoopMax != 3 || flags.Prompt != "check status" {
		t.Fatalf("unexpected flags: %+v", flags)
	}

	// Below minimum interval floor (10s) must fail.
	_, code = parseRunFlags([]string{"--loop", "2s", "ping"}, &out, &errOut)
	if code != ExitUsage {
		t.Fatalf("expected ExitUsage for sub-10s interval, got %d", code)
	}

	// Non-positive --loop-max must fail.
	_, code = parseRunFlags([]string{"--loop", "30s", "--loop-max", "0", "ping"}, &out, &errOut)
	if code != ExitUsage {
		t.Fatalf("expected ExitUsage for --loop-max 0, got %d", code)
	}
}

func TestRunHeadlessLoopMaxAndCancel(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions") {
			calls.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"tick\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cfgPath := filepath.Join(tmp, "affer.json")
	cfgJSON := `{"model":"mock/m1","providers":{"mock":{"type":"openai-compatible","baseURL":"` + srv.URL + `","apiKey":"k","models":["m1"]}}}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	origWait := waitLoopInterval
	t.Cleanup(func() { waitLoopInterval = origWait })
	waitLoopInterval = func(ctx context.Context, _ time.Duration) bool {
		return ctx.Err() == nil
	}

	t.Chdir(tmp)
	var out, errOut bytes.Buffer
	c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"--data-dir", dataDir,
		"--config", cfgPath,
		"run",
		"--model", "mock/m1",
		"--ephemeral",
		"--loop", "10s",
		"--loop-max", "3",
		"ping",
	})
	code := c.Run()
	if code != ExitOK {
		t.Fatalf("expected ExitOK, got %d stderr=%q", code, errOut.String())
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("expected 3 loop iterations, got %d", got)
	}
	if strings.Count(out.String(), "tick") != 3 {
		t.Fatalf("expected 3 ticks in output, got %q", out.String())
	}

	// Verify clean cancellation during waitLoopInterval returns ExitAborted.
	calls.Store(0)
	waitLoopInterval = func(context.Context, time.Duration) bool { return false }
	out.Reset()
	errOut.Reset()
	c2 := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"--data-dir", dataDir,
		"--config", cfgPath,
		"run",
		"--model", "mock/m1",
		"--ephemeral",
		"--loop", "10s",
		"--loop-max", "5",
		"ping",
	})
	code2 := c2.Run()
	if code2 != ExitAborted {
		t.Fatalf("expected ExitAborted on cancel, got %d", code2)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 iteration before cancel, got %d", got)
	}
}
