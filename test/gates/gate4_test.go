// Package gates implements the milestone gate tests (SPEC §15, M4–M8).
// These tests execute the real packages end-to-end and are the release
// gate for affer v0.2.0.
package gates

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/cli"
)

// builtBinary is the compiled cmd/afference binary, built once per process.
var (
	binOnce   sync.Once
	binPath   string
	binErr    error
	goMissing bool
)

func goTool() string {
	goName := "go"
	if runtime.GOOS == "windows" {
		goName = "go.exe"
	}
	if p := os.Getenv("GOROOT"); p != "" {
		cand := filepath.Join(p, "bin", goName)
		if _, err := os.Stat(cand); err == nil {
			goMissing = false
			return cand
		}
	}
	if _, err := exec.LookPath("go"); err != nil {
		goMissing = true
		return ""
	}
	goMissing = false
	return "go"
}

func buildBinary(t *testing.T) string {
	t.Helper()
	if goMissing {
		t.Skip("go toolchain unavailable")
	}
	binOnce.Do(func() {
		dir, err := os.MkdirTemp("", "affer-gate-bin")
		if err != nil {
			binErr = err
			return
		}
		name := "afference"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		binPath = filepath.Join(dir, name)
		cmd := exec.Command(goTool(), "build", "-o", binPath, "./cmd/afference")
		cmd.Dir = repoRoot(t)
		if out, err := cmd.CombinedOutput(); err != nil {
			binErr = fmt.Errorf("go build ./cmd/afference: %v: %s", err, out)
		}
	})
	if binErr != nil {
		t.Fatalf("build binary: %v", binErr)
	}
	return binPath
}

// repoRoot locates the affer module root (test/gates sits inside it).
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above test/gates")
		}
		dir = parent
	}
}

func runBinary(t *testing.T, dir string, env []string, stdin string, args ...string) (int, string, string) {
	t.Helper()
	bin := buildBinary(t)
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	cmd.Env = append(os.Environ(), env...)
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("run %v: %v", args, err)
		}
	}
	return code, outBuf.String(), errBuf.String()
}

func isolatedEnv(t *testing.T) []string {
	t.Helper()
	tmp := t.TempDir()
	return []string{
		"HOME=" + tmp,
		"XDG_CONFIG_HOME=" + filepath.Join(tmp, "cfg"),
		"XDG_DATA_HOME=" + filepath.Join(tmp, "data"),
		"AFFER_DATA_DIR=",
		"NO_COLOR=1",
		"AFFER_CONFIG=",
		"AFFER_TELEMETRY=off",
	}
}

func writeConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestGate4ExitCodes verifies the closed exit-code set {0,1,2,130},
// unknown command = 2 and --version = 0 (SPEC §11.1).
func TestGate4ExitCodes(t *testing.T) {
	// In-process: every code returned by cli.Main must be one of 0/1/2/130.
	sweep := [][]string{
		{"--version"}, {"version"}, {"completion", "bash"}, {"doctor"}, {"models"},
		{"auth", "status"}, {"sessions", "list"}, {"mcp", "list"},
		{"config", "get", "model"}, {"config", "get", "no.such.key"},
		{"run"}, {"bogus"}, {"--nope"}, {"sessions", "bogus"}, {"completion", "tcsh"},
		{"run", "--bogus-flag"},
	}
	for _, args := range sweep {
		var sb strings.Builder
		code := cli.New(cli.IO{Stdout: &sb, Stderr: &sb, Stdin: strings.NewReader("")}, args).Run()
		if code != 0 && code != 1 && code != 2 && code != 130 {
			t.Errorf("cli.Run(%v) = %d, not in {0,1,2,130}", args, code)
		}
	}
	// Specific expectations in-process.
	var sb strings.Builder
	if c := cli.New(cli.IO{Stdout: &sb, Stderr: &sb, Stdin: strings.NewReader("")}, []string{"--version"}).Run(); c != 0 {
		t.Errorf("--version exit = %d, want 0", c)
	}
	if c := cli.New(cli.IO{Stdout: &sb, Stderr: &sb, Stdin: strings.NewReader("")}, []string{"bogus-command-xyz"}).Run(); c != 2 {
		t.Errorf("unknown command exit = %d, want 2", c)
	}

	// End-to-end via the real binary.
	dir := t.TempDir()
	env := isolatedEnv(t)
	code, out, _ := runBinary(t, dir, env, "", "--version")
	if code != 0 || !strings.Contains(out, cli.Version) {
		t.Fatalf("--version: exit=%d out=%q", code, out)
	}
	code, _, _ = runBinary(t, dir, env, "", "definitely-not-a-command")
	if code != 2 {
		t.Fatalf("unknown command: exit=%d, want 2", code)
	}
	code, _, _ = runBinary(t, dir, env, "", "completion", "zsh")
	if code != 0 {
		t.Fatalf("completion zsh: exit=%d, want 0", code)
	}
	code, _, _ = runBinary(t, dir, env, "", "config", "get", "no.such.key")
	if code != 1 {
		t.Fatalf("config get missing key: exit=%d, want 1", code)
	}
}

// TestGate4SemverPrereleaseOrdering checks prerelease semver ordering
// (1.0.0-rc.1 < 1.0.0). semverCompare is unexported to internal/cli, so
// the gate runs that package's own semver test suite as the external
// verifier and asserts it passes.
func TestGate4SemverPrereleaseOrdering(t *testing.T) {
	if goMissing {
		t.Skip("go toolchain unavailable")
	}
	cmd := exec.Command(goTool(), "test", "./internal/cli/", "-run", "TestSemverCompare", "-count=1")
	cmd.Dir = repoRoot(t)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("internal/cli semver ordering tests failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected go test output:\n%s", out)
	}
}

// TestGate4PipedStdinPrompt runs the real binary with the prompt piped
// through stdin against an in-process Anthropic mock and expects exit 0
// with the scripted assistant reply.
func TestGate4PipedStdinPrompt(t *testing.T) {
	m := startAnthropicTextMock(t)

	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	cfgPath := filepath.Join(dir, "affer.json")
	writeConfig(t, cfgPath, fmt.Sprintf(`{
		"model": "mock/claude-test",
		"providers": {"mock": {"type": "anthropic", "baseURL": %q, "apiKey": "test-key", "models": ["claude-test"]}},
		"data": {"directory": %q}
	}`, m.URL, dataDir))

	env := append(isolatedEnv(t), "AFFER_CONFIG="+cfgPath)
	code, out, errOut := runBinary(t, dir, env, "say the magic word\n", "run")
	if code != 0 {
		t.Fatalf("piped-stdin run: exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
	}
	if !strings.Contains(out, "MOCK_REPLY_SENTINEL") {
		t.Fatalf("assistant reply missing from stdout: %q", out)
	}
	if m.Count() < 1 {
		t.Fatal("mock API server received no request")
	}
}

// TestGate4DataDirectoryHonored sets data.directory in the config layer
// and verifies the sessions DB is created there, not in the default
// XDG location.
func TestGate4DataDirectoryHonored(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "mydata")
	cfgPath := filepath.Join(dir, "affer.json")
	writeConfig(t, cfgPath, fmt.Sprintf(`{"data": {"directory": %q}}`, dataDir))

	env := append(isolatedEnv(t), "AFFER_CONFIG="+cfgPath)
	code, out, errOut := runBinary(t, dir, env, "", "sessions", "list")
	if code != 0 {
		t.Fatalf("sessions list: exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "state.db")); err != nil {
		t.Fatalf("state.db not created in configured data.directory %s: %v", dataDir, err)
	}
	// The default XDG data dir must NOT have received the DB.
	xdgData := ""
	for _, e := range env {
		if strings.HasPrefix(e, "XDG_DATA_HOME=") {
			xdgData = strings.TrimPrefix(e, "XDG_DATA_HOME=")
		}
	}
	if xdgData != "" {
		if _, err := os.Stat(filepath.Join(xdgData, "affer", "state.db")); err == nil {
			t.Fatal("state.db unexpectedly created in default XDG data dir")
		}
	}
}

// TestGate4ExitAbortedOnSIGINT drives a real run against a slow mock and
// verifies SIGINT maps to exit code 130.
func TestGate4ExitAbortedOnSIGINT(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support sending os.Interrupt via Process.Signal to a child process")
	}
	m := startSlowAnthropicMock(t)
	defer m.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "affer.json")
	writeConfig(t, cfgPath, fmt.Sprintf(`{
		"model": "mock/claude-test",
		"providers": {"mock": {"type": "anthropic", "baseURL": %q, "apiKey": "test-key", "models": ["claude-test"]}}
	}`, m.URL))

	bin := buildBinary(t)
	cmd := exec.Command(bin, "run", "long running task")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), isolatedEnv(t)...)
	cmd.Env = append(cmd.Env, "AFFER_CONFIG="+cfgPath)
	var outBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Give the run a moment to enter the streaming round, then interrupt.
	time.Sleep(700 * time.Millisecond)
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("SIGINT: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("wait: %v", err)
			}
		}
		if code != 130 {
			t.Fatalf("SIGINT exit = %d, want 130 (output: %s)", code, outBuf.String())
		}
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		t.Fatal("run did not exit after SIGINT")
	}
}
