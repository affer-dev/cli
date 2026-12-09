package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
