package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/modelselect"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/telemetry"
)

func loadConfigOf(p string) (*config.Config, error) {
	return config.Load(config.Options{ExtraPath: p})
}

func TestConfiguredOpenAIMetadataReachesProviderAndPriceResolution(t *testing.T) {
	dataDir := t.TempDir()
	cfg := config.NewDefault()
	cfg.Data.Directory = dataDir
	cfg.Providers = map[string]*config.ProviderConfig{
		"openai": {Type: config.ProviderOpenAIResponses, BaseURL: "https://api.openai.com/v1", Models: []string{"gpt-4o"}},
	}
	aiCfg := aiProviderConfig("openai", cfg.Providers["openai"], dataDir)
	adapterPrice, ok := aiCfg.Models["gpt-4o"]
	if !ok || adapterPrice.PricingUnknown || adapterPrice.ContextWindow <= 0 || adapterPrice.Input <= 0 {
		t.Fatalf("configured OpenAI adapter metadata missing: ok=%v price=%+v", ok, adapterPrice)
	}
	resolved := modelPrice(cfg, aiCfg, "openai", "gpt-4o")
	if resolved != adapterPrice {
		t.Fatalf("resolved price differs from adapter metadata: resolved=%+v adapter=%+v", resolved, adapterPrice)
	}
}

func TestModelsRefreshPreservesBuiltinPricingWhenModelsOmitsIt(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cfgPath := filepath.Join(tmp, "affer.json")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Fatalf("models endpoint path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"}]}`))
	}))
	defer server.Close()
	configJSON := `{"providers":{"openai":{"type":"openai-responses","baseURL":"` + server.URL + `","apiKey":"test-key"}}}`
	if err := os.WriteFile(cfgPath, []byte(configJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"--config", cfgPath, "--data-dir", dataDir, "models", "--provider", "openai", "--refresh", "--json",
	})
	if code := c.Run(); code != ExitOK {
		t.Fatalf("models refresh exit=%d stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	var got map[string]schema.ModelPrice
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
		t.Fatalf("models JSON: %v\n%s", err, out.String())
	}
	price, ok := got["openai/gpt-4o"]
	if !ok || price.PricingUnknown || price.Input <= 0 || price.Output <= 0 || price.ContextWindow <= 0 {
		t.Fatalf("refresh erased builtin metadata: ok=%v price=%+v", ok, price)
	}
}

// runMain invokes cli.Main with isolated config/data env.
func runMain(t *testing.T, args ...string) (int, string) {
	t.Helper()
	tmp := t.TempDir()
	cfgHome := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("AFFER_DATA_DIR", dataDir)
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")
	var sb strings.Builder
	c := New(IO{Stdout: &sb, Stderr: &sb, Stdin: strings.NewReader("")}, args)
	code := c.Run()
	return code, sb.String()
}

func TestExitCodes(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want int
	}{
		{"unknown command", []string{"bogus"}, ExitUsage},
		{"unknown flag", []string{"--nope"}, ExitUsage},
		{"unknown run flag", []string{"run", "--bogus-flag"}, ExitUsage},
		{"completion bad shell", []string{"completion", "tcsh"}, ExitUsage},
		{"version long", []string{"--version"}, ExitOK},
		{"version sub", []string{"version"}, ExitOK},
		{"completion bash", []string{"completion", "bash"}, ExitOK},
		{"completion zsh", []string{"completion", "zsh"}, ExitOK},
		{"completion fish", []string{"completion", "fish"}, ExitOK},
		{"sessions no db", []string{"sessions", "list"}, ExitOK},
		{"mcp list empty", []string{"mcp", "list"}, ExitOK},
		{"config get model", []string{"config", "get", "model"}, ExitOK},
		{"config get missing", []string{"config", "get", "no.such.key"}, ExitError},
		{"doctor ok", []string{"doctor"}, ExitOK},
		{"models", []string{"models"}, ExitOK},
		{"auth status", []string{"auth", "status"}, ExitOK},
		{"run no prompt", []string{"run"}, ExitUsage},
		{"sessions bad sub", []string{"sessions", "bogus"}, ExitUsage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _ := runMain(t, tc.args...)
			if code != tc.want {
				t.Fatalf("exit = %d, want %d", code, tc.want)
			}
		})
	}
}

func TestVersionOutput(t *testing.T) {
	code, out := runMain(t, "--version")
	if code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(out, "afference "+Version) {
		t.Fatalf("output %q does not contain version", out)
	}
}

func TestCompletionScriptsNonEmpty(t *testing.T) {
	for _, shell := range []string{"bash", "zsh", "fish"} {
		code, out := runMain(t, "completion", shell)
		if code != ExitOK || len(strings.TrimSpace(out)) < 50 {
			t.Fatalf("%s: exit=%d len=%d", shell, code, len(out))
		}
	}
}

func TestUnknownCommandPrintsUsage(t *testing.T) {
	code, out := runMain(t, "frobnicate")
	if code != ExitUsage || !strings.Contains(out, "Usage: affer") {
		t.Fatalf("exit=%d out=%q", code, out)
	}
}

func TestSemverCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0-rc.1", "1.0.0", -1}, // prerelease < release
		{"1.0.0", "1.0.0-rc.1", 1},  // release > prerelease
		{"1.0.0-rc.1", "1.0.0-rc.2", -1},
		{"1.0.0-rc.1", "1.0.0-rc.1", 0},
		{"1.0.0-rc.1", "1.0.0-beta.2", 1}, // rc > beta (lexically)
		{"0.2.0", "0.2.0", 0},
		{"0.2.0", "0.10.0", -1}, // numeric not lexical
		{"1.2.3", "1.2.4", -1},
		{"2.0.0", "1.9.9", 1},
		{"1.0.0-alpha.1", "1.0.0-alpha", 1}, // more fields > fewer
		{"v1.0.0", "1.0.0", 0},              // v prefix tolerated
		{"1.0.0-1", "1.0.0-alpha", -1},      // numeric id < alpha id
	}
	for _, tc := range cases {
		got := semverCompare(tc.a, tc.b)
		if got != tc.want {
			t.Errorf("semverCompare(%q,%q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestConfigSetHonorsComments(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "affer.json")
	content := `{
  // my favorite model
  "model": "anthropic/claude-sonnet-5-5"
}
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	tmp2 := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp2, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp2, "data"))
	t.Setenv("HOME", tmp2)
	t.Setenv("NO_COLOR", "1")
	c := New(IO{Stdout: os.Stdout, Stderr: os.Stderr, Stdin: strings.NewReader("")},
		[]string{"--config", cfgPath, "config", "set", "tui.theme", "gruvbox"})
	if code := c.Run(); code != ExitOK {
		t.Fatalf("config set exit = %d", code)
	}
	data, _ := os.ReadFile(cfgPath)
	s := string(data)
	if !strings.Contains(s, "// my favorite model") {
		t.Fatalf("comment lost:\n%s", s)
	}
	if !strings.Contains(s, "gruvbox") {
		t.Fatalf("value not set:\n%s", s)
	}
	// Still parses.
	if _, err := loadConfigOf(cfgPath); err != nil {
		t.Fatalf("config no longer parses: %v", err)
	}
}

func TestMCPAddRemoveRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "affer.json")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tmp2 := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp2, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp2, "data"))
	t.Setenv("HOME", tmp2)
	t.Setenv("NO_COLOR", "1")

	c := New(IO{Stdout: os.Stdout, Stderr: os.Stderr, Stdin: strings.NewReader("")},
		[]string{"--config", cfgPath, "mcp", "add", "echo", "--", "/bin/echo", "hi"})
	if code := c.Run(); code != ExitOK {
		t.Fatalf("mcp add exit = %d", code)
	}
	c = New(IO{Stdout: os.Stdout, Stderr: os.Stderr, Stdin: strings.NewReader("")},
		[]string{"--config", cfgPath, "mcp", "remove", "echo"})
	if code := c.Run(); code != ExitOK {
		t.Fatalf("mcp remove exit = %d", code)
	}
	data, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(data), "echo") {
		t.Fatalf("server not removed:\n%s", data)
	}
}

func TestMCPGetShowsTransportHeadersAndDashArgs(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "affer.json")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	var out, errOut strings.Builder
	run := func(args ...string) int {
		out.Reset()
		errOut.Reset()
		return New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, append([]string{"--config", cfgPath}, args...)).Run()
	}
	if code := run("mcp", "add", "remote", "--transport", "http", "--url", "https://mcp.example.test", "--header", "Authorization=Bearer test"); code != ExitOK {
		t.Fatalf("mcp add http exit=%d stderr=%s", code, errOut.String())
	}
	if code := run("mcp", "add", "dashcmd", "--", "python", "-m", "server", "--flag"); code != ExitOK {
		t.Fatalf("mcp add dash args exit=%d stderr=%s", code, errOut.String())
	}
	if code := run("mcp", "get", "remote"); code != ExitOK {
		t.Fatalf("mcp get exit=%d stderr=%s", code, errOut.String())
	}
	for _, want := range []string{`"transport": "http"`, `"Authorization": "Bearer test"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("mcp get missing %s:\n%s", want, out.String())
		}
	}
	if code := run("mcp", "get", "dashcmd"); code != ExitOK {
		t.Fatalf("mcp get dashcmd exit=%d stderr=%s", code, errOut.String())
	}
	for _, want := range []string{`"-m"`, `"--flag"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("dash-prefixed arg missing %s:\n%s", want, out.String())
		}
	}
}

func TestDoctorEmitsCheckLines(t *testing.T) {
	code, out := runMain(t, "doctor")
	if code != ExitOK {
		t.Fatalf("doctor exit = %d: %s", code, out)
	}
	for _, want := range []string{"PASS", "config", "database", "data-dir"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output missing %q:\n%s", want, out)
		}
	}
}

func TestTier4CLIFixes(t *testing.T) {
	// 1. models --all deduplicates entries across presets.
	code, out := runMain(t, "models", "--all")
	if code != ExitOK {
		t.Fatalf("models --all failed (%d): %s", code, out)
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		id := strings.Fields(line)[0]
		if seen[id] {
			t.Fatalf("duplicate model in models --all: %q", id)
		}
		seen[id] = true
	}

	// 2. doctor --json still returns ExitError when any check fails (bad config).
	badCfg := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badCfg, []byte(`{"unknownRootField": 1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out = runMain(t, "--config", badCfg, "doctor", "--json")
	if code != ExitError || !strings.Contains(out, `"FAIL"`) {
		t.Fatalf("doctor --json on invalid config: exit=%d out=%s", code, out)
	}

	// 3. subcommand --help succeeds with targeted usage.
	code, out = runMain(t, "serve", "--help")
	if code != ExitOK || !strings.Contains(out, "3457") {
		t.Fatalf("serve --help wrong: exit=%d out=%q", code, out)
	}

	// 4. parseRunFlags wires allowed/disallowed tools, add-dir, resume, fork.
	flags, rc := parseRunFlagsWithDiscard([]string{
		"--allowed-tools", "read,glob",
		"--disallowed-tools", "bash",
		"--add-dir", "/extra",
		"--image", "shot.png",
		"--image=chart.png",
		"--resume", "sess_123",
		"--fork", "sess_src",
		"--append-system-prompt", "be brief",
		"hello",
	})
	if rc >= 0 {
		t.Fatalf("parseRunFlags failed with code %d", rc)
	}
	if flags.Resume != "sess_123" || flags.Fork != "sess_src" || !flags.ForkSet ||
		len(flags.AllowedTools) != 2 || len(flags.DisallowedTools) != 1 ||
		len(flags.AddDirs) != 1 || len(flags.Images) != 2 || flags.Images[1] != "chart.png" ||
		flags.AppendSystemPrompt != "be brief" || flags.Prompt != "hello" {
		t.Fatalf("parsed flags mismatch: %+v", flags)
	}
}

func TestNoDefaultModelUsesConnectedRecentInCLI(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	dataDir := filepath.Join(tmp, "data")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", dataDir)
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("NO_COLOR", "1")
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
		"OPENAI_API_KEY", "OPENROUTER_API_KEY", "GROQ_API_KEY", "DEEPSEEK_API_KEY",
	} {
		t.Setenv(k, "")
	}

	var sb strings.Builder
	c := New(IO{Stdout: &sb, Stderr: &sb, Stdin: strings.NewReader("")}, nil)
	cfg, err := c.loadConfig()
	if err != nil {
		t.Fatalf("loadConfig disconnected failed: %v", err)
	}
	modelEmpty := c.resolveModel(cfg, "", nil)
	if modelEmpty != "" || harness.ModelFamily(modelEmpty) != "unknown" {
		t.Fatalf("expected no default model when disconnected, got model=%q family=%q", modelEmpty, harness.ModelFamily(modelEmpty))
	}

	// Connecting openrouter + recording a recent model makes CLI pick it automatically.
	t.Setenv("OPENROUTER_API_KEY", "or-key")
	modelselect.RecordRecentModel(dataDir, "openrouter/recursive/flint-v1.0:free")

	cfg, err = c.loadConfig()
	if err != nil {
		t.Fatalf("loadConfig connected failed: %v", err)
	}
	modelOR := c.resolveModel(cfg, "", nil)
	if modelOR != "openrouter/recursive/flint-v1.0:free" || harness.ModelFamily(modelOR) != "openrouter" {
		t.Fatalf("expected connected recent model, got model=%q family=%q", modelOR, harness.ModelFamily(modelOR))
	}
}

func parseRunFlagsWithDiscard(args []string) (*RunFlags, int) {
	return parseRunFlags(args, io.Discard, io.Discard)
}

func TestCLITelemetryLifecycleStatsAndCloudflareFlush(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	dataDir := filepath.Join(tmp, "data")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", dataDir)
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("AFFER_TELEMETRY", "")
	t.Setenv("AFFER_TELEMETRY_ENDPOINT", "")

	run := func(args ...string) (int, string) {
		var sb strings.Builder
		c := New(IO{Stdout: &sb, Stderr: &sb, Stdin: strings.NewReader("")}, args)
		return c.Run(), sb.String()
	}

	// Telemetry is on by default (remote). Point that default at the mock
	// collector so this test never touches the hosted worker.
	flushedBatches := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env telemetry.BatchEnvelope
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if env.Schema != 1 || len(env.Events) == 0 {
			http.Error(w, "empty", http.StatusBadRequest)
			return
		}
		flushedBatches++
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	t.Setenv("AFFER_TELEMETRY", "")
	t.Setenv("AFFER_TELEMETRY_ENDPOINT", srv.URL+"/v1/events")

	code, stOut := run("telemetry", "status", "--json")
	if code != ExitOK || !strings.Contains(stOut, `"enabled": false`) || !strings.Contains(stOut, `"mode": "off"`) {
		t.Fatalf("expected telemetry disabled/off by default (%d): %s", code, stOut)
	}

	// Turning it on is explicit and points at the mock Cloudflare Worker.
	code, enOut := run("telemetry", "enable", "--mode", "remote", "--endpoint", srv.URL+"/v1/events", "--global", "--json")
	if code != ExitOK || !strings.Contains(enOut, `"enabled": true`) {
		t.Fatalf("telemetry enable failed (%d): %s", code, enOut)
	}

	// Opting out is immediate and persistent (the /telemetry off contract).
	code, offOut := run("telemetry", "disable", "--global", "--json")
	if code != ExitOK || !strings.Contains(offOut, `"enabled": false`) {
		t.Fatalf("telemetry disable failed (%d): %s", code, offOut)
	}
	code, offStatus := run("telemetry", "status", "--json")
	if code != ExitOK || !strings.Contains(offStatus, `"enabled": false`) {
		t.Fatalf("expected disabled status after opt-out (%d): %s", code, offStatus)
	}

	// Enable remote mode pointing to mock Cloudflare Worker.
	code, enOut = run("telemetry", "enable", "--mode", "remote", "--endpoint", srv.URL+"/v1/events", "--global", "--json")
	if code != ExitOK || !strings.Contains(enOut, `"enabled": true`) {
		t.Fatalf("telemetry re-enable failed (%d): %s", code, enOut)
	}

	// Subsequent CLI calls record cli_command + flush cleanly, unless --no-telemetry is passed.
	beforeBatches := flushedBatches
	code, docOut := run("doctor", "--json")
	if code != ExitOK || !strings.Contains(docOut, `"name": "telemetry"`) {
		t.Fatalf("doctor missing telemetry row (%d): %s", code, docOut)
	}
	if flushedBatches <= beforeBatches {
		t.Fatalf("expected doctor command to flush telemetry batch to worker endpoint")
	}

	beforeBatches = flushedBatches
	code, _ = run("--no-telemetry", "models")
	if code != ExitOK || flushedBatches != beforeBatches {
		t.Fatalf("--no-telemetry must suppress telemetry flush (got before=%d after=%d)", beforeBatches, flushedBatches)
	}

	// Verify stats, rejected removed telemetry rsi, inspect, clear, and disable.
	code, statsOut := run("telemetry", "stats", "--json")
	if code != ExitOK || !strings.Contains(statsOut, `"cliCommands"`) {
		t.Fatalf("telemetry stats failed (%d): %s", code, statsOut)
	}
	code, rsiOut := run("telemetry", "rsi", "--json")
	if code != ExitUsage {
		t.Fatalf("expected telemetry rsi to exit %d, got %d: %s", ExitUsage, code, rsiOut)
	}
	code, inspOut := run("telemetry", "inspect", "--limit", "5", "--json")
	if code != ExitOK || !strings.Contains(inspOut, `"cli_command"`) {
		t.Fatalf("telemetry inspect failed (%d): %s", code, inspOut)
	}
	code, flushOut := run("telemetry", "flush", "--json")
	if code != ExitOK || !strings.Contains(flushOut, `"sent":`) {
		t.Fatalf("telemetry flush failed (%d): %s", code, flushOut)
	}
	code, clrOut := run("telemetry", "clear", "--json")
	if code != ExitOK || !strings.Contains(clrOut, `"cleared": true`) {
		t.Fatalf("telemetry clear failed (%d): %s", code, clrOut)
	}
	if _, err := os.Stat(paths.TelemetryEventsPath(dataDir)); !os.IsNotExist(err) {
		t.Fatalf("expected events.jsonl gone immediately after clear")
	}

	code, disOut := run("telemetry", "disable", "--global", "--json")
	if code != ExitOK || !strings.Contains(disOut, `"enabled": false`) {
		t.Fatalf("telemetry disable failed (%d): %s", code, disOut)
	}
}

func TestRSIRemovedCompatibilityContract(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	for _, args := range [][]string{{"rsi"}, {"rsi", "loop", "--from-sim"}, {"rsi", "--help"}} {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, args)
		if code := c.Run(); code != ExitUsage {
			t.Fatalf("%v: exit=%d, want %d", args, code, ExitUsage)
		}
		if out.Len() != 0 {
			t.Fatalf("%v: unexpected stdout %q", args, out.String())
		}
		if got := strings.TrimSpace(errOut.String()); got != "rsi was removed in v0.0.4; edit .affer/harness/*.md directly" {
			t.Fatalf("%v: stderr = %q", args, got)
		}
	}

	code, helpOut := runMain(t, "--help")
	if code != ExitOK {
		t.Fatalf("--help failed: %d", code)
	}
	for _, line := range strings.Split(strings.ToLower(helpOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "rsi" {
			t.Fatalf("--help still mentions rsi command:\n%s", helpOut)
		}
	}
}

func TestCoerceScalarStrictParsing(t *testing.T) {
	strCases := []string{"1.2.3", "2026-12-09", "1_000", "NaN", "Inf", "-Inf", "-", "0x10"}
	for _, raw := range strCases {
		got := coerceScalar(raw)
		s, ok := got.(string)
		if !ok || s != raw {
			t.Errorf("coerceScalar(%q) = %#v (%T), want string %q", raw, got, got, raw)
		}
	}

	numCases := map[string]float64{
		"42":   42,
		"-3.5": -3.5,
		"1e5":  1e5,
	}
	for raw, want := range numCases {
		got := coerceScalar(raw)
		f, ok := got.(float64)
		if !ok || f != want {
			t.Errorf("coerceScalar(%q) = %#v (%T), want float64(%v)", raw, got, got, want)
		}
	}

	if got := coerceScalar("true"); got != true {
		t.Errorf("coerceScalar(true) = %#v", got)
	}
	if got := coerceScalar("false"); got != false {
		t.Errorf("coerceScalar(false) = %#v", got)
	}
	if got := coerceScalar("null"); got != nil {
		t.Errorf("coerceScalar(null) = %#v", got)
	}
	arr, ok := coerceScalar("[1,2]").([]any)
	if !ok || len(arr) != 2 {
		t.Errorf("coerceScalar([1,2]) = %#v", coerceScalar("[1,2]"))
	}
}

func TestConfigSetValidationRollbackAndEndOfFlags(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	// 1. Existing valid config must be restored byte-for-byte on validation failure.
	existingPath := filepath.Join(tmp, "existing.json")
	origBytes := []byte("{\n  // keep comment\n  \"autoCompact\": true\n}\n")
	if err := os.WriteFile(existingPath, origBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"--config", existingPath, "config", "set", "autoCompact", "notabool",
	})
	if code := c.Run(); code != ExitError {
		t.Fatalf("expected ExitError on invalid config set, got %d (out=%q err=%q)", code, out.String(), errOut.String())
	}
	afterBytes, err := os.ReadFile(existingPath)
	if err != nil {
		t.Fatalf("read existingPath after rollback: %v", err)
	}
	if string(afterBytes) != string(origBytes) {
		t.Fatalf("config file not rolled back:\ngot:  %q\nwant: %q", string(afterBytes), string(origBytes))
	}

	// 2. Newly created config file must be removed on validation failure.
	globalPath := paths.GlobalConfigPath()
	out.Reset()
	errOut.Reset()
	c2 := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"config", "set", "autoCompact", "notabool", "--global",
	})
	if code := c2.Run(); code != ExitError {
		t.Fatalf("expected ExitError on invalid new config set, got %d", code)
	}
	if !strings.Contains(errOut.String(), "no longer valid") {
		t.Fatalf("expected validation error, got %q", errOut.String())
	}
	if _, err := os.Stat(globalPath); !os.IsNotExist(err) {
		t.Fatalf("expected newly created invalid config %s to be removed, stat err=%v", globalPath, err)
	}

	// 3. -- end-of-flags terminator allows setting dash-prefixed value.
	dashPath := filepath.Join(tmp, "dash.json")
	if err := os.WriteFile(dashPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	c3 := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"--config", dashPath, "config", "set", "data.directory", "--", "-bar",
	})
	if code := c3.Run(); code != ExitOK {
		t.Fatalf("config set with -- failed code=%d err=%q", code, errOut.String())
	}
	dashBytes, err := os.ReadFile(dashPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dashBytes), `"-bar"`) {
		t.Fatalf("expected -bar in %s, got %q", dashPath, string(dashBytes))
	}
}

func TestAuthHardening(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	// 1. authLogin reads piped key from c.In regardless of os.Stdin.
	var out, errOut strings.Builder
	c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("sk-piped-test\n")}, []string{
		"auth", "login", "openai",
	})
	if code := c.Run(); code != ExitOK {
		t.Fatalf("auth login piped code=%d err=%q", code, errOut.String())
	}
	authStore, err := config.LoadAuth(paths.AuthPath())
	if err != nil {
		t.Fatal(err)
	}
	if authStore["openai"] != "sk-piped-test" {
		t.Fatalf("piped openai key = %q, want sk-piped-test", authStore["openai"])
	}

	// 2. authLogin supports -- end-of-flags terminator for dash-prefixed keys.
	out.Reset()
	errOut.Reset()
	c2 := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"auth", "login", "anthropic", "--", "-dash-key",
	})
	if code := c2.Run(); code != ExitOK {
		t.Fatalf("auth login -- -dash-key code=%d err=%q", code, errOut.String())
	}
	authStore, err = config.LoadAuth(paths.AuthPath())
	if err != nil {
		t.Fatal(err)
	}
	if authStore["anthropic"] != "-dash-key" {
		t.Fatalf("dash anthropic key = %q, want -dash-key", authStore["anthropic"])
	}

	// 3. authLogout surfaces corrupt auth.json error rather than "no saved keys".
	if err := os.WriteFile(paths.AuthPath(), []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	c3 := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"auth", "logout", "openai",
	})
	if code := c3.Run(); code != ExitError {
		t.Fatalf("auth logout corrupt code=%d want %d", code, ExitError)
	}
	if strings.Contains(errOut.String(), "no saved keys") || !strings.Contains(errOut.String(), "cannot read") {
		t.Fatalf("expected cannot read error on corrupt auth.json, got %q", errOut.String())
	}

	// 4. authStatus lists custom providers in deterministic sorted order across repeated runs.
	cfgPath := filepath.Join(tmp, "providers.json")
	cfgJSON := `{
  "providers": {
    "zeta-custom": {"type": "openai-compatible", "baseURL": "https://zeta.example/v1"},
    "alpha-custom": {"type": "openai-compatible", "baseURL": "https://alpha.example/v1"},
    "mid-custom": {"type": "openai-compatible", "baseURL": "https://mid.example/v1"}
  }
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	var firstOut string
	for i := 0; i < 10; i++ {
		out.Reset()
		errOut.Reset()
		cs := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
			"--config", cfgPath, "auth", "status",
		})
		if code := cs.Run(); code != ExitOK {
			t.Fatalf("auth status code=%d err=%q", code, errOut.String())
		}
		got := out.String()
		if i == 0 {
			firstOut = got
			idxA := strings.Index(got, "alpha-custom")
			idxM := strings.Index(got, "mid-custom")
			idxZ := strings.Index(got, "zeta-custom")
			if !(idxA >= 0 && idxA < idxM && idxM < idxZ) {
				t.Fatalf("custom providers not sorted:\n%s", got)
			}
		} else if got != firstOut {
			t.Fatalf("auth status output not deterministic on run %d:\ngot:\n%s\nwant:\n%s", i, got, firstOut)
		}
	}
}

func TestDoctorReliabilityAndOffline(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", dataDir)
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	// 1. Unknown flag returns ExitUsage.
	var out, errOut strings.Builder
	c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{"doctor", "--bogus"})
	if code := c.Run(); code != ExitUsage {
		t.Fatalf("doctor --bogus code=%d want %d (err=%q)", code, ExitUsage, errOut.String())
	}

	// 2. --offline skips remote HTTP MCP probe without outbound connection.
	cfgPath := filepath.Join(tmp, "offline-mcp.json")
	cfgJSON := `{
  "mcpServers": {
    "remote-svc": {
      "transport": "http",
      "url": "https://203.0.113.10:8443/mcp"
    }
  }
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	c2 := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"--config", cfgPath, "doctor", "--offline", "--json",
	})
	if code := c2.Run(); code != ExitOK {
		t.Fatalf("doctor --offline --json code=%d err=%q out=%s", code, errOut.String(), out.String())
	}
	var checks []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal([]byte(out.String()), &checks); err != nil {
		t.Fatalf("invalid doctor JSON: %v\n%s", err, out.String())
	}
	foundMCP := false
	for _, chk := range checks {
		if chk.Name == "mcp.remote-svc" {
			foundMCP = true
			if chk.Status != "PASS" || !strings.Contains(strings.ToLower(chk.Detail), "offline") {
				t.Fatalf("unexpected remote MCP check in offline mode: %+v", chk)
			}
		}
	}
	if !foundMCP {
		t.Fatalf("missing mcp.remote-svc check in doctor output: %+v", checks)
	}

	// 3. Concurrent doctor runs on the same dataDir do not collide on probe files.
	var wg sync.WaitGroup
	errs := make(chan string, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var o, e strings.Builder
			dc := New(IO{Stdout: &o, Stderr: &e, Stdin: strings.NewReader("")}, []string{
				"--config", cfgPath, "--data-dir", dataDir, "doctor", "--offline", "--json",
			})
			if code := dc.Run(); code != ExitOK {
				errs <- "exit=" + strings.TrimSpace(e.String()) + " out=" + o.String()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Errorf("concurrent doctor failed: %s", msg)
	}
}

func TestModelsFlagsAndCustomProviders(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	// 1. --provider=openai and --provider=OpenAI list OpenAI models; --provider= returns ExitUsage.
	for _, flag := range []string{"--provider=openai", "--provider=OpenAI"} {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{"models", flag})
		if code := c.Run(); code != ExitOK {
			t.Fatalf("models %s failed code=%d err=%q", flag, code, errOut.String())
		}
		if !strings.Contains(out.String(), "openai/") {
			t.Fatalf("models %s missing openai/ entries:\n%s", flag, out.String())
		}
	}
	{
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{"models", "--provider="})
		if code := c.Run(); code != ExitUsage {
			t.Fatalf("models --provider= code=%d want %d (err=%q)", code, ExitUsage, errOut.String())
		}
	}

	// 2. --all --json includes custom models configured across multiple non-disabled providers.
	cfgPath := filepath.Join(tmp, "custom-models.json")
	cfgJSON := `{
  "providers": {
    "custom-a": {
      "type": "openai-compatible",
      "baseURL": "https://a.example/v1",
      "models": ["model-alpha"]
    },
    "custom-b": {
      "type": "openai-compatible",
      "baseURL": "https://b.example/v1",
      "models": ["custom-b/model-beta"]
    },
    "custom-disabled": {
      "type": "openai-compatible",
      "baseURL": "https://c.example/v1",
      "disabled": true,
      "models": ["model-hidden"]
    }
  }
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	{
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
			"--config", cfgPath, "models", "--all", "--json",
		})
		if code := c.Run(); code != ExitOK {
			t.Fatalf("models --all --json code=%d err=%q", code, errOut.String())
		}
		var catalog map[string]any
		if err := json.Unmarshal([]byte(out.String()), &catalog); err != nil {
			t.Fatalf("invalid models JSON: %v\n%s", err, out.String())
		}
		if _, ok := catalog["custom-a/model-alpha"]; !ok {
			t.Fatalf("missing custom-a/model-alpha in --all catalog")
		}
		if _, ok := catalog["custom-b/model-beta"]; !ok {
			t.Fatalf("missing custom-b/model-beta in --all catalog")
		}
		if _, ok := catalog["custom-disabled/model-hidden"]; ok {
			t.Fatalf("disabled provider model leaked into --all catalog")
		}
	}

	// 3. --provider=openai --refresh --offline fails with ExitError blocking remote refresh.
	{
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
			"models", "--provider=openai", "--refresh", "--offline",
		})
		if code := c.Run(); code != ExitError {
			t.Fatalf("models --refresh --offline code=%d want %d (out=%q err=%q)", code, ExitError, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "blocked") {
			t.Fatalf("expected blocked message on --refresh --offline, got %q", errOut.String())
		}
	}
}

func TestServeFlagsAndHelp(t *testing.T) {
	for _, flag := range []string{"--port=0", "--port=70000", "--port=abc", "--port="} {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{"serve", flag})
		if code := c.Run(); code != ExitUsage {
			t.Fatalf("serve %s code=%d want %d (err=%q)", flag, code, ExitUsage, errOut.String())
		}
	}
	for _, helpFlag := range []string{"--help", "-h"} {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{"serve", helpFlag})
		if code := c.Run(); code != ExitOK {
			t.Fatalf("serve %s code=%d want %d (err=%q)", helpFlag, code, ExitOK, errOut.String())
		}
		if !strings.Contains(out.String(), "usage: afference serve") {
			t.Fatalf("serve %s missing usage text: %q", helpFlag, out.String())
		}
	}
}

func TestCompletionScriptsAndHelp(t *testing.T) {
	for _, helpFlag := range []string{"--help", "-h"} {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{"completion", helpFlag})
		if code := c.Run(); code != ExitOK || !strings.Contains(out.String(), "usage: afference completion") {
			t.Fatalf("completion %s code=%d out=%q err=%q", helpFlag, code, out.String(), errOut.String())
		}
	}

	{
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{"completion", "bogus"})
		if code := c.Run(); code != ExitUsage {
			t.Fatalf("completion bogus code=%d want %d", code, ExitUsage)
		}
	}

	checks := map[string][]string{
		"bash": {"get", "schema", "--header", "--verify", "--loop", "--loop-max", "--allowed-tools", "--disallowed-tools", "--add-dir", "--offline", "--dir"},
		"zsh":  {"get", "schema", "--header", "--verify", "--loop", "--offline", "--dir"},
		"fish": {"get", "schema", "-l header", "-l verify", "-l loop", "-l offline", "-l dir"},
	}
	for shell, wants := range checks {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{"completion", shell})
		if code := c.Run(); code != ExitOK {
			t.Fatalf("completion %s code=%d err=%q", shell, code, errOut.String())
		}
		script := out.String()
		for _, want := range wants {
			if !strings.Contains(script, want) {
				t.Errorf("completion %s missing %q", shell, want)
			}
		}
	}
}

func TestModelsAndConfigHelp(t *testing.T) {
	for _, helpFlag := range []string{"-h", "--help"} {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{"models", helpFlag})
		if code := c.Run(); code != ExitOK {
			t.Fatalf("models %s code=%d want %d (err=%q)", helpFlag, code, ExitOK, errOut.String())
		}
		if !strings.Contains(out.String(), "usage: afference models") {
			t.Fatalf("models %s missing usage text: %q", helpFlag, out.String())
		}
	}
	for _, helpFlag := range []string{"-h", "--help"} {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{"config", helpFlag})
		if code := c.Run(); code != ExitOK {
			t.Fatalf("config %s code=%d want %d (err=%q)", helpFlag, code, ExitOK, errOut.String())
		}
		if !strings.Contains(out.String(), "usage: afference config") {
			t.Fatalf("config %s missing usage text: %q", helpFlag, out.String())
		}
	}
}

func TestModelsEmptyJSONValid(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg-cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))

	var out, errOut strings.Builder
	c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"--data-dir", filepath.Join(tmp, "custom-data"),
		"models", "--provider", "nonexistent", "--offline", "--json",
	})
	if code := c.Run(); code != ExitOK {
		t.Fatalf("models --provider nonexistent --offline --json code=%d want %d (out=%q err=%q)", code, ExitOK, out.String(), errOut.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out.String()), &parsed); err != nil {
		t.Fatalf("expected valid JSON object, got %q: %v", out.String(), err)
	}
	if len(parsed) != 0 {
		t.Fatalf("expected empty JSON object, got %v", parsed)
	}
}

func TestConfigLeadingGlobalFlagDispatchesSubcommand(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg-cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))

	// Set a model value in the global config first.
	{
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
			"config", "--global", "set", "model", "openai/gpt-5",
		})
		if code := c.Run(); code != ExitOK {
			t.Fatalf("config --global set model code=%d want %d (out=%q err=%q)", code, ExitOK, out.String(), errOut.String())
		}
	}

	// Now pass --global BEFORE the `get` subcommand and verify it dispatches to `get` rather than `list`.
	{
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
			"config", "--global", "get", "model",
		})
		if code := c.Run(); code != ExitOK {
			t.Fatalf("config --global get model code=%d want %d (out=%q err=%q)", code, ExitOK, out.String(), errOut.String())
		}
		got := strings.TrimSpace(out.String())
		want := `{"provider":"openai","id":"gpt-5"}`
		if got != want {
			t.Fatalf("config --global get model output=%q want %q", got, want)
		}
	}
}

func TestAuthHelpAndFlagValidation(t *testing.T) {
	runHelpCases := [][]string{
		{"auth", "-h"},
		{"auth", "--help"},
		{"auth", "login", "-h"},
		{"auth", "login", "--help"},
		{"auth", "logout", "-h"},
		{"auth", "logout", "--help"},
		{"auth", "status", "-h"},
		{"auth", "status", "--help"},
	}
	for _, args := range runHelpCases {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, args)
		if code := c.Run(); code != ExitOK {
			t.Fatalf("Run(%v) code=%d want %d (out=%q err=%q)", args, code, ExitOK, out.String(), errOut.String())
		}
		if !strings.Contains(out.String(), "usage: afference auth") {
			t.Fatalf("Run(%v) stdout=%q want usage text", args, out.String())
		}
	}

	directHelpCases := []struct {
		args []string
		want string
	}{
		{[]string{"-h"}, "usage: afference auth"},
		{[]string{"--help"}, "usage: afference auth"},
		{[]string{"login", "-h"}, "usage: afference auth login"},
		{[]string{"login", "--help"}, "usage: afference auth login"},
		{[]string{"logout", "-h"}, "usage: afference auth logout"},
		{[]string{"logout", "--help"}, "usage: afference auth logout"},
		{[]string{"status", "-h"}, "usage: afference auth status"},
		{[]string{"status", "--help"}, "usage: afference auth status"},
	}
	for _, tc := range directHelpCases {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, nil)
		if code := c.cmdAuth(tc.args); code != ExitOK {
			t.Fatalf("cmdAuth(%v) code=%d want %d (out=%q err=%q)", tc.args, code, ExitOK, out.String(), errOut.String())
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Fatalf("cmdAuth(%v) stdout=%q want substring %q", tc.args, out.String(), tc.want)
		}
	}

	badFlagCases := [][]string{
		{"auth", "logout", "--bogus"},
		{"auth", "status", "--bogus"},
	}
	for _, args := range badFlagCases {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, args)
		if code := c.Run(); code != ExitUsage {
			t.Fatalf("%v code=%d want %d (out=%q err=%q)", args, code, ExitUsage, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "unknown flag") {
			t.Fatalf("%v stderr=%q want unknown flag message", args, errOut.String())
		}
	}
}

func TestMCPHelpAndOfflineList(t *testing.T) {
	for _, args := range [][]string{
		{"mcp", "-h"},
		{"mcp", "--help"},
		{"mcp", "list", "-h"},
		{"mcp", "list", "--help"},
	} {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, args)
		if code := c.Run(); code != ExitOK {
			t.Fatalf("Run(%v) code=%d want %d (out=%q err=%q)", args, code, ExitOK, out.String(), errOut.String())
		}
		if !strings.Contains(out.String(), "usage: afference mcp") {
			t.Fatalf("Run(%v) stdout=%q want usage text", args, out.String())
		}
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-h"}, "usage: afference mcp"},
		{[]string{"--help"}, "usage: afference mcp"},
		{[]string{"list", "-h"}, "usage: afference mcp list"},
		{[]string{"list", "--help"}, "usage: afference mcp list"},
		{[]string{"add", "--help"}, "usage: afference mcp add"},
		{[]string{"get", "--help"}, "usage: afference mcp get"},
		{[]string{"remove", "--help"}, "usage: afference mcp remove"},
		{[]string{"serve-proxy", "--help"}, "usage: afference mcp serve-proxy"},
	} {
		var out, errOut strings.Builder
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, nil)
		if code := c.cmdMCP(tc.args); code != ExitOK {
			t.Fatalf("cmdMCP(%v) code=%d want %d (out=%q err=%q)", tc.args, code, ExitOK, out.String(), errOut.String())
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Fatalf("cmdMCP(%v) stdout=%q want substring %q", tc.args, out.String(), tc.want)
		}
	}

	// Remote HTTP MCP server must be skipped under --offline without attempting network connection.
	tmp := t.TempDir()
	t.Chdir(tmp)
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg-cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))

	cfgPath := filepath.Join(tmp, "custom.json")
	cfgBody := `{"mcpServers":{"remote":{"transport":"http","url":"https://example.invalid/mcp"}}}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errOut strings.Builder
	c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"--offline", "--config", cfgPath, "mcp", "list",
	})
	if code := c.Run(); code != ExitOK {
		t.Fatalf("afference --offline mcp list code=%d want %d (out=%q err=%q)", code, ExitOK, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "skipped (offline mode)") {
		t.Fatalf("afference --offline mcp list stdout=%q want %q", out.String(), "skipped (offline mode)")
	}
}
