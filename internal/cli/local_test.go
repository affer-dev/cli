package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func TestOfflineLocalEndToEndOllamaAndEgressBlocks(t *testing.T) {
	var telemetryHits atomic.Int32
	telemetrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		telemetryHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer telemetrySrv.Close()

	var upgradeHits atomic.Int32
	upgradeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgradeHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v99.0.0"}`))
	}))
	defer upgradeSrv.Close()

	origGitHub := githubAPIBase
	githubAPIBase = upgradeSrv.URL
	t.Cleanup(func() { githubAPIBase = origGitHub })

	var sawShow, sawChat atomic.Bool
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen2.5-coder:7b","details":{"family":"qwen2","parameter_size":"7.6B","quantization_level":"Q4_K_M"}}]}`))
		case "/api/show":
			sawShow.Store(true)
			_, _ = w.Write([]byte(`{"parameters":"num_ctx 8192","capabilities":["tools"],"details":{"family":"qwen2"}}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen2.5-coder:7b"}]}`))
		case "/v1/chat/completions":
			sawChat.Store(true)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"local-offline-ok\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ollamaSrv.Close()

	tmp := t.TempDir()
	cfgHome := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	cfgDir := filepath.Join(cfgHome, "affer")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "affer.json")
	cfgJSON := `{
  "providers": {
    "ollama": { "type": "openai-compatible", "baseURL": "` + ollamaSrv.URL + `/v1" }
  },
  "telemetry": {
    "enabled": true,
    "mode": "remote",
    "endpoint": "` + telemetrySrv.URL + `"
  }
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("AFFER_DATA_DIR", dataDir)
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("OPENAI_API_KEY", "sk-should-be-blocked-offline")

	// 1. Offline models --provider ollama --refresh discovers local model ctx=8192.
	var modOut, modErr strings.Builder
	cMod := New(IO{Stdout: &modOut, Stderr: &modErr, Stdin: strings.NewReader("")}, []string{
		"--offline", "--config", cfgPath, "--data-dir", dataDir, "models", "--provider", "ollama", "--refresh", "--json",
	})
	if code := cMod.Run(); code != ExitOK {
		t.Fatalf("offline ollama models refresh exit=%d out=%s err=%s", code, modOut.String(), modErr.String())
	}
	var modelsMap map[string]schema.ModelPrice
	if err := json.Unmarshal([]byte(modOut.String()), &modelsMap); err != nil {
		t.Fatalf("models json: %v\n%s", err, modOut.String())
	}
	if p, ok := modelsMap["ollama/qwen2.5-coder:7b"]; !ok || p.ContextWindow != 8192 || p.PricingUnknown {
		t.Fatalf("expected ollama/qwen2.5-coder:7b with live ctx=8192 & $0 local cost, got ok=%v price=%+v", ok, p)
	}

	// 2. Offline models --provider openai --refresh blocks remote endpoint.
	var remModOut, remModErr strings.Builder
	cRemMod := New(IO{Stdout: &remModOut, Stderr: &remModErr, Stdin: strings.NewReader("")}, []string{
		"--offline", "--config", cfgPath, "models", "--provider", "openai", "--refresh",
	})
	if code := cRemMod.Run(); code != ExitError || !strings.Contains(remModErr.String(), "offline mode") {
		t.Fatalf("expected remote models refresh blocked, code=%d err=%s", code, remModErr.String())
	}

	// 3. Offline run against remote provider blocks remote host immediately.
	var remRunOut, remRunErr strings.Builder
	cRemRun := New(IO{Stdout: &remRunOut, Stderr: &remRunErr, Stdin: strings.NewReader("")}, []string{
		"--offline", "--config", cfgPath, "run", "-p", "--ephemeral", "--model", "openai/gpt-4o", "hello",
	})
	if code := cRemRun.Run(); code != ExitError || !strings.Contains(remRunErr.String(), "offline mode blocks remote host") {
		t.Fatalf("expected remote provider run blocked offline, code=%d err=%s", code, remRunErr.String())
	}

	// 4. Offline run against localhost ollama succeeds end-to-end with zero telemetry.
	var okRunOut, okRunErr strings.Builder
	cOK := New(IO{Stdout: &okRunOut, Stderr: &okRunErr, Stdin: strings.NewReader("")}, []string{
		"--offline", "--config", cfgPath, "--data-dir", dataDir, "run", "-p", "--ephemeral", "--model", "ollama/qwen2.5-coder:7b", "say ok",
	})
	if code := cOK.Run(); code != ExitOK {
		t.Fatalf("offline local run exit=%d out=%s err=%s", code, okRunOut.String(), okRunErr.String())
	}
	if !strings.Contains(okRunOut.String(), "local-offline-ok") || !sawShow.Load() || !sawChat.Load() {
		t.Fatalf("expected local ollama output and show+chat hits, out=%q show=%v chat=%v", okRunOut.String(), sawShow.Load(), sawChat.Load())
	}

	// 5. Offline blocks telemetry enable --mode remote, telemetry flush, and upgrade --check.
	for _, tc := range [][]string{
		{"--offline", "--config", cfgPath, "telemetry", "enable", "--mode", "remote"},
		{"--offline", "--config", cfgPath, "telemetry", "flush"},
		{"--offline", "--config", cfgPath, "upgrade", "--check"},
	} {
		var out, errB strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errB, Stdin: strings.NewReader("")}, tc)
		if code := c.Run(); code != ExitError || !strings.Contains(errB.String(), "offline mode") {
			t.Fatalf("expected offline refusal for %v, got code=%d err=%q", tc, code, errB.String())
		}
	}

	// 6. Offline doctor --json reports offline + local runtime status.
	var docOut, docErr strings.Builder
	cDoc := New(IO{Stdout: &docOut, Stderr: &docErr, Stdin: strings.NewReader("")}, []string{
		"--offline", "--config", cfgPath, "--data-dir", dataDir, "doctor", "--json",
	})
	if code := cDoc.Run(); code != ExitOK {
		t.Fatalf("offline doctor exit=%d out=%s err=%s", code, docOut.String(), docErr.String())
	}
	if !strings.Contains(docOut.String(), `"offline"`) || !strings.Contains(docOut.String(), `"local.ollama"`) {
		t.Fatalf("doctor JSON missing offline/local checks:\n%s", docOut.String())
	}

	if telemetryHits.Load() != 0 {
		t.Fatalf("expected zero telemetry egress hits under --offline, got %d", telemetryHits.Load())
	}
	if upgradeHits.Load() != 0 {
		t.Fatalf("expected zero upgrade egress hits under --offline, got %d", upgradeHits.Load())
	}
}
