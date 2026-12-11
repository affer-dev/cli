package runtime

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestDetectVerifyCommand(t *testing.T) {
	cases := []struct {
		marker string
		want   string
	}{
		{"go.mod", "go test ./..."},
		{"Cargo.toml", "cargo test"},
		{"package.json", "npm test"},
		{"pyproject.toml", "pytest"},
	}
	for _, tc := range cases {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, tc.marker), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := DetectVerifyCommand(dir); got != tc.want {
			t.Errorf("marker %s: got %q, want %q", tc.marker, got, tc.want)
		}
	}
	if got := DetectVerifyCommand(t.TempDir()); got != "" {
		t.Errorf("empty dir: got %q, want empty", got)
	}
}

func TestRunVerifyPassFailAndTruncation(t *testing.T) {
	dir := t.TempDir()

	res, err := RunVerify(context.Background(), VerifyOptions{
		Root:    dir,
		Command: "echo verify-ok",
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunVerify pass: %v", err)
	}
	if !res.Passed || !strings.Contains(res.Output, "verify-ok") {
		t.Fatalf("unexpected pass result: %+v", res)
	}

	resFail, err := RunVerify(context.Background(), VerifyOptions{
		Root:    dir,
		Command: "echo boom >&2; exit 2",
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunVerify fail: %v", err)
	}
	if resFail.Passed || resFail.ExitCode != 2 || !strings.Contains(resFail.Output, "boom") {
		t.Fatalf("unexpected fail result: %+v", resFail)
	}

	// Output truncation.
	resTrunc, err := RunVerify(context.Background(), VerifyOptions{
		Root:           dir,
		Command:        "printf '%0.sA' $(seq 1 500)",
		Timeout:        10 * time.Second,
		MaxOutputBytes: 64,
	})
	if err != nil {
		t.Fatalf("RunVerify trunc: %v", err)
	}
	if !resTrunc.Truncated || !strings.Contains(resTrunc.Output, "truncated") {
		t.Fatalf("expected truncated output, got %+v", resTrunc)
	}
}

func TestBoundedBufferPreservesNonUTF8AndTrimsSplitRune(t *testing.T) {
	// 1. A non-UTF-8 byte early in output must not erase the rest of the log.
	var bb boundedBuffer
	bb.max = 1024
	payload := append([]byte("hello"), 0xff)
	payload = append(payload, []byte(" world-after-bad-byte")...)
	_, _ = bb.Write(payload)
	got, trunc := bb.String()
	if trunc {
		t.Fatalf("expected truncated=false")
	}
	if !strings.Contains(got, "world-after-bad-byte") {
		t.Fatalf("non-UTF-8 byte erased valid log content: got %q", got)
	}

	// 2. Even when truncated, an earlier non-UTF-8 byte must not erase output.
	var bb2 boundedBuffer
	bb2.max = 16
	_, _ = bb2.Write(payload)
	got2, trunc2 := bb2.String()
	if !trunc2 || !strings.HasPrefix(got2, "hello") || len(got2) != 16 {
		t.Fatalf("truncated non-UTF-8 buffer got (%q, %v), want len=16 starting with hello", got2, trunc2)
	}

	// 3. Truncating mid-multi-byte UTF-8 rune trims only the incomplete trailing bytes.
	var bb3 boundedBuffer
	bb3.max = 4 // "ab" (2) + first 2 bytes of 3-byte '中'
	_, _ = bb3.Write([]byte("ab中文"))
	got3, trunc3 := bb3.String()
	if !trunc3 || got3 != "ab" || !utf8.ValidString(got3) {
		t.Fatalf("split rune got (%q, %v), want (\"ab\", true)", got3, trunc3)
	}
}

func TestRunVerifyTimeoutWithGrandchildDoesNotHang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh/bash test")
	}
	dir := t.TempDir()
	start := time.Now()
	res, err := RunVerify(context.Background(), VerifyOptions{
		Root:    dir,
		Command: "(sleep 15) & sleep 15",
		Timeout: 250 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("RunVerify timeout returned error: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("RunVerify hung on grandchild holding stdout: %v", elapsed)
	}
	if !res.TimedOut || res.Passed || res.ExitCode != -1 {
		t.Fatalf("unexpected timeout result: %+v", res)
	}
}

func TestRunVerifyPreCancelledAndNilContext(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "should_not_exist.txt")

	// Pre-cancelled context must return cleanly without executing the command.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := RunVerify(canceledCtx, VerifyOptions{
		Root:    dir,
		Command: "echo ran > " + marker,
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunVerify(canceled) unexpected err: %v", err)
	}
	if res.Passed || res.TimedOut || res.ExitCode != 1 {
		t.Fatalf("RunVerify(canceled) = %+v, want Passed=false TimedOut=false ExitCode=1", res)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("pre-cancelled RunVerify executed command and created %s", marker)
	}

	// Already-expired deadline context must report TimedOut=true, ExitCode=-1 without spawning.
	expiredCtx, expCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expCancel()
	resExp, err := RunVerify(expiredCtx, VerifyOptions{
		Root:    dir,
		Command: "echo ran > " + marker,
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunVerify(expired) unexpected err: %v", err)
	}
	if resExp.Passed || !resExp.TimedOut || resExp.ExitCode != -1 {
		t.Fatalf("RunVerify(expired) = %+v, want Passed=false TimedOut=true ExitCode=-1", resExp)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("expired RunVerify executed command and created %s", marker)
	}

	// nil context must default to context.Background() without panicking.
	var nilCtx context.Context
	resNil, err := RunVerify(nilCtx, VerifyOptions{
		Root:    dir,
		Command: "echo nil-ctx-ok",
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunVerify(nil) unexpected err: %v", err)
	}
	if !resNil.Passed || !strings.Contains(resNil.Output, "nil-ctx-ok") {
		t.Fatalf("RunVerify(nil) = %+v, want Passed=true with nil-ctx-ok", resNil)
	}
}
