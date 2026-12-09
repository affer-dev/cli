package harness

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRuntimeContextWithoutGit(t *testing.T) {
	t.Setenv("PATH", "")
	dir := t.TempDir()
	got := RuntimeContext(context.Background(), dir, dir)
	for _, expected := range []string{"OS: " + runtime.GOOS, "Working directory:", "Project directory:",
		time.Now().Format("2006-01-02"), "Git status: unavailable"} {
		if !strings.Contains(got, expected) {
			t.Errorf("runtime context missing %q: %s", expected, got)
		}
	}
	if runtime.GOOS == "windows" && !strings.Contains(got, "Git Bash") {
		t.Fatal("Windows context must identify Git Bash")
	}
}

func TestRuntimeContextIncludesGitState(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "--quiet", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	_ = os.WriteFile(filepath.Join(dir, "pending.txt"), []byte("work in progress"), 0o644)
	got := RuntimeContext(context.Background(), dir, dir)
	if !strings.Contains(got, "?? pending.txt") || !utf8.ValidString(got) {
		t.Fatalf("missing uncommitted state: %s", got)
	}
}

func TestRuntimeSnapshotBoundsOutput(t *testing.T) {
	var out snapshotBuffer
	input := []byte(strings.Repeat("界", 10000))
	n, err := out.Write(input)
	if err != nil || n != len(input) || out.Len() > 6000 || !out.truncated {
		t.Fatalf("git output capture is not bounded: wrote=%d, retained=%d, truncated=%v, err=%v",
			n, out.Len(), out.truncated, err)
	}
	_, _ = out.Write(input)
	if out.Len() > 6000 {
		t.Fatal("repeated writes exceeded the capture limit")
	}
}

func TestRuntimeContextGitCacheHitAndInvalidation(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	headPath := filepath.Join(gitDir, "HEAD")
	indexPath := filepath.Join(gitDir, "index")
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(indexPath, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	origNow := envNowFn
	origRunner := gitStatusRunner
	InvalidateGitStatusCache("")
	t.Cleanup(func() {
		envNowFn = origNow
		gitStatusRunner = origRunner
		InvalidateGitStatusCache("")
	})

	curTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	envNowFn = func() time.Time { return curTime }

	runs := 0
	gitStatusRunner = func(ctx context.Context, root string) string {
		runs++
		return "Git status (snapshot; recheck before committing):\n## main"
	}

	// First call populates cache.
	got1 := RuntimeContext(context.Background(), dir, dir)
	if !strings.Contains(got1, "## main") || runs != 1 {
		t.Fatalf("first call: runs=%d got=%s", runs, got1)
	}

	// Second call within TTL hits cache.
	curTime = curTime.Add(2 * time.Second)
	got2 := RuntimeContext(context.Background(), dir, dir)
	if !strings.Contains(got2, "## main") || runs != 1 {
		t.Fatalf("expected cache hit within TTL, runs=%d", runs)
	}

	// Mutating .git/index invalidates cache immediately.
	time.Sleep(15 * time.Millisecond)
	if err := os.WriteFile(indexPath, []byte("v2-modified"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = RuntimeContext(context.Background(), dir, dir)
	if runs != 2 {
		t.Fatalf("expected cache invalidation on .git/index change, runs=%d", runs)
	}

	// Explicit invalidation clears cache.
	InvalidateGitStatusCache(dir)
	_ = RuntimeContext(context.Background(), dir, dir)
	if runs != 3 {
		t.Fatalf("expected cache invalidation on InvalidateGitStatusCache, runs=%d", runs)
	}

	// Advancing past TTL invalidates cache.
	curTime = curTime.Add(gitStatusCacheTTL + time.Second)
	_ = RuntimeContext(context.Background(), dir, dir)
	if runs != 4 {
		t.Fatalf("expected cache invalidation after TTL expiry, runs=%d", runs)
	}
}
