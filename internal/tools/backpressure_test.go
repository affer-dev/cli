package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackpressureVerbosePassingCompactionAndSavedLog(t *testing.T) {
	ctx, dir := newTestCtx(t)
	ctx.OutputDir = filepath.Join(dir, "tool-output")

	var raw strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&raw, "=== RUN   TestCase%02d\n", i)
		fmt.Fprintf(&raw, "    helper_test.go:%d: verbose subtest log\n", i)
		fmt.Fprintf(&raw, "--- PASS: TestCase%02d (0.00s)\n", i)
	}
	raw.WriteString("PASS\n")
	raw.WriteString("ok  \tgithub.com/affer-dev/affer/internal/sample\t0.123s\n")

	out := ctx.formatShellOutput("go test -v ./internal/sample", raw.String(), false, "")
	if !strings.HasSuffix(out, "\n[exit 0]") {
		t.Fatalf("expected exact trailing '\\n[exit 0]', got suffix %q", out[max(0, len(out)-32):])
	}
	if strings.Contains(out, "=== RUN") || strings.Contains(out, "--- PASS:") {
		t.Fatalf("noisy passing lines were not compacted:\n%s", out)
	}
	if !strings.Contains(out, "ok  \tgithub.com/affer-dev/affer/internal/sample\t0.123s") {
		t.Fatalf("package pass line was not preserved:\n%s", out)
	}
	if !strings.Contains(out, "passed: 30") || !strings.Contains(out, "packages ok: 1") {
		t.Fatalf("total counts missing from summary:\n%s", out)
	}

	entries, err := os.ReadDir(ctx.OutputDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 saved log in %s, got %d (err=%v)", ctx.OutputDir, len(entries), err)
	}
	savedPath := filepath.Join(ctx.OutputDir, entries[0].Name())
	if !strings.Contains(out, savedPath) {
		t.Fatalf("summary did not include saved log path %s:\n%s", savedPath, out)
	}
	if !IsToolOutputFile(savedPath) {
		t.Fatalf("saved log %s was not registered via saveFullOutput", savedPath)
	}
	savedBytes, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(savedBytes) != raw.String() {
		t.Fatalf("saved raw output mismatch: got %d bytes, want %d bytes", len(savedBytes), len(raw.String()))
	}
}

func TestBackpressureFailureDiagnosticsPreserved(t *testing.T) {
	ctx, dir := newTestCtx(t)
	ctx.OutputDir = filepath.Join(dir, "tool-output")

	var raw strings.Builder
	for i := 1; i <= 180; i++ {
		fmt.Fprintf(&raw, "=== RUN   TestNoiseBefore%03d\n--- PASS: TestNoiseBefore%03d (0.00s)\n", i, i)
	}
	raw.WriteString("=== RUN   TestBroken\n")
	raw.WriteString("    broken_test.go:42:10: undefined: missingHelper\n")
	raw.WriteString("--- FAIL: TestBroken (0.01s)\n")
	raw.WriteString("panic: unexpected nil state\n")
	raw.WriteString("goroutine 1 [running]:\n")
	raw.WriteString("\t/repo/internal/broken.go:42 +0x1a\n")
	for i := 1; i <= 180; i++ {
		fmt.Fprintf(&raw, "=== RUN   TestNoiseAfter%03d\n--- PASS: TestNoiseAfter%03d (0.00s)\n", i, i)
	}
	raw.WriteString("FAIL\nFAIL\tgithub.com/affer-dev/affer/internal/broken\t0.250s\n")

	if len(raw.String()) <= ReplaySafeBytes {
		t.Fatalf("test fixture must exceed ReplaySafeBytes (%d), got %d", ReplaySafeBytes, len(raw.String()))
	}

	status := "\n[exit: exit status 1]"
	out := ctx.formatShellOutput("go test -v ./...", raw.String(), true, status)
	if len(out) > ReplaySafeBytes {
		t.Fatalf("output exceeded ReplaySafeBytes: %d > %d", len(out), ReplaySafeBytes)
	}
	if !strings.HasSuffix(out, status) {
		t.Fatalf("missing trailing failure status %q in %q", status, out[max(0, len(out)-64):])
	}
	for _, want := range []string{
		"--- FAIL: TestBroken",
		"broken_test.go:42:10: undefined: missingHelper",
		"panic: unexpected nil state",
		"FAIL\tgithub.com/affer-dev/affer/internal/broken",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected failure diagnostic %q to be preserved:\n%s", want, out)
		}
	}

	entries, err := os.ReadDir(ctx.OutputDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 saved failure log in %s, got %d (err=%v)", ctx.OutputDir, len(entries), err)
	}
	savedPath := filepath.Join(ctx.OutputDir, entries[0].Name())
	if !strings.Contains(out, savedPath) {
		t.Fatalf("failure output did not reference saved log %s:\n%s", savedPath, out)
	}
}

func TestBackpressureShortOutputPassThrough(t *testing.T) {
	ctx, dir := newTestCtx(t)
	ctx.OutputDir = filepath.Join(dir, "tool-output")

	short := "=== RUN   TestQuick\n--- PASS: TestQuick (0.00s)\nPASS\nok  \tgithub.com/affer-dev/affer/internal/quick\t0.005s\n"
	out := ctx.formatShellOutput("go test ./internal/quick", short, false, "")
	if out != short {
		t.Fatalf("short test output should pass through unchanged:\ngot:  %q\nwant: %q", out, short)
	}
	if _, err := os.Stat(ctx.OutputDir); !os.IsNotExist(err) {
		t.Fatalf("short output should not create a spill directory, stat err=%v", err)
	}

	// Non-test verbose output under ReplaySafeBytes also passes through intact.
	var lsOut strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&lsOut, "file_%02d.go\n", i)
	}
	if got := ctx.formatShellOutput("ls -1", lsOut.String(), false, ""); got != lsOut.String() {
		t.Fatalf("non-test output should not be compacted:\ngot:  %q\nwant: %q", got, lsOut.String())
	}
}

func TestBashEndToEndBackpressureAndDefs(t *testing.T) {
	ctx, dir := newTestCtx(t)
	ctx.OutputDir = filepath.Join(dir, "tool-output")

	// End-to-end bash call with verbose go-test-like output.
	cmd := `for i in $(seq 1 25); do printf '=== RUN   T%d\n--- PASS: T%d (0.00s)\n' "$i" "$i"; done; printf 'PASS\nok  \tpkg/demo\t0.01s\n'`
	res := run(t, ctx, "bash", fmt.Sprintf(`{"command":%q}`, cmd))
	if res.IsErr {
		t.Fatalf("expected exit 0, got err=%v out=%q", res.IsErr, res.Output)
	}
	if !strings.HasSuffix(res.Output, "\n[exit 0]") {
		t.Fatalf("expected trailing '\\n[exit 0]' from bash tool, got %q", res.Output)
	}
	if strings.Contains(res.Output, "=== RUN") {
		t.Fatalf("expected bash tool to compact === RUN lines, got %q", res.Output)
	}

	reg := NewRegistry()
	for _, name := range []string{"bash", "bash_output", "kill_shell"} {
		def, ok := reg.defs[name]
		if !ok || def.Description == "" {
			t.Fatalf("missing or empty tool definition for %s", name)
		}
	}
	bashDesc := reg.defs["bash"].Description
	for _, want := range []string{"60s", "600s", "read/grep/glob"} {
		if !strings.Contains(bashDesc, want) {
			t.Fatalf("bash description missing %q: %q", want, bashDesc)
		}
	}
}
