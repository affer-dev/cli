package harness

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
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

func TestRuntimeContextSkipsGitSubprocessInNonGitDir(t *testing.T) {
	dir := t.TempDir()

	origNow := envNowFn
	origRunner := gitStatusRunner
	InvalidateGitStatusCache("")
	t.Cleanup(func() {
		envNowFn = origNow
		gitStatusRunner = origRunner
		InvalidateGitStatusCache("")
	})

	curTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	envNowFn = func() time.Time { return curTime }

	var runs atomic.Int32
	gitStatusRunner = func(ctx context.Context, root string) string {
		runs.Add(1)
		return "Git status (snapshot; recheck before committing):\n## main"
	}

	// Non-git directory must NOT invoke gitStatusRunner at all.
	got1 := RuntimeContext(context.Background(), dir, dir)
	if !strings.Contains(got1, "Git status: unavailable") {
		t.Fatalf("expected unavailable git status, got: %s", got1)
	}
	if runs.Load() != 0 {
		t.Fatalf("gitStatusRunner called %d times in non-git dir, want 0", runs.Load())
	}

	// Repeat call after TTL expiry still must not invoke gitStatusRunner.
	curTime = curTime.Add(gitStatusCacheTTL + time.Second)
	got2 := RuntimeContext(context.Background(), dir, dir)
	if !strings.Contains(got2, "Git status: unavailable") || runs.Load() != 0 {
		t.Fatalf("repeat non-git call: runs=%d got=%s", runs.Load(), got2)
	}

	// Creating .git/ immediately transitions to invoking gitStatusRunner without waiting for TTL.
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got3 := RuntimeContext(context.Background(), dir, dir)
	if !strings.Contains(got3, "## main") || runs.Load() != 1 {
		t.Fatalf("after creating .git: runs=%d got=%s", runs.Load(), got3)
	}
}

func TestRuntimeContextCancelledDoesNotPoisonGitCacheAndHandlesNilCtx(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "index"), []byte("v1"), 0o644); err != nil {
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

	curTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	envNowFn = func() time.Time { return curTime }

	var runs atomic.Int32
	var midCancel context.CancelFunc
	gitStatusRunner = func(ctx context.Context, root string) string {
		n := runs.Add(1)
		if n == 1 && midCancel != nil {
			midCancel()
			return gitStatusUnavailable
		}
		return "Git status (snapshot; recheck before committing):\n## main-healthy"
	}

	// (a) Pre-cancelled context must return gitStatusUnavailable without invoking runner or poisoning cache.
	preCanceled, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	gotPre := RuntimeContext(preCanceled, dir, dir)
	if !strings.Contains(gotPre, gitStatusUnavailable) {
		t.Fatalf("pre-cancelled ctx = %q, want unavailable", gotPre)
	}
	if runs.Load() != 0 {
		t.Fatalf("pre-cancelled ctx invoked gitStatusRunner %d times, want 0", runs.Load())
	}

	// (b) Context cancelled mid-runner must not poison cache for the next healthy call.
	midCtx, cancelMid := context.WithCancel(context.Background())
	midCancel = cancelMid
	gotMid := RuntimeContext(midCtx, dir, dir)
	if !strings.Contains(gotMid, gitStatusUnavailable) {
		t.Fatalf("mid-cancelled ctx = %q, want unavailable", gotMid)
	}
	if runs.Load() != 1 {
		t.Fatalf("mid-cancelled ctx runs = %d, want 1", runs.Load())
	}

	// Next healthy call within TTL must run gitStatusRunner and return fresh healthy output.
	midCancel = nil
	gotHealthy := RuntimeContext(context.Background(), dir, dir)
	if !strings.Contains(gotHealthy, "## main-healthy") {
		t.Fatalf("healthy call after cancelled call got poisoned cache: %q", gotHealthy)
	}
	if runs.Load() != 2 {
		t.Fatalf("healthy call runs = %d, want 2", runs.Load())
	}

	// (c) nil context must not panic and should hit the valid cached entry.
	var nilCtx context.Context
	gotNil := RuntimeContext(nilCtx, dir, dir)
	if !strings.Contains(gotNil, "## main-healthy") {
		t.Fatalf("nil ctx RuntimeContext = %q, want cached healthy status", gotNil)
	}
	if runs.Load() != 2 {
		t.Fatalf("nil ctx should have hit cache, runs = %d", runs.Load())
	}
}

func TestFindGitDir_BoundedRegularFile(t *testing.T) {
	t.Run("valid worktree gitdir file", func(t *testing.T) {
		dir := t.TempDir()
		realGit := filepath.Join(dir, "real-git-dir")
		if err := os.Mkdir(realGit, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: real-git-dir\n"), 0o600); err != nil {
			t.Fatalf("write .git: %v", err)
		}
		if got := findGitDir(dir); got != realGit {
			t.Fatalf("findGitDir = %q, want %q", got, realGit)
		}
	})

	t.Run("oversized .git file rejected", func(t *testing.T) {
		dir := t.TempDir()
		oversized := append([]byte("gitdir: real-git-dir\n"), make([]byte, (64<<10)+1024)...)
		if err := os.WriteFile(filepath.Join(dir, ".git"), oversized, 0o600); err != nil {
			t.Fatalf("write oversized .git: %v", err)
		}
		if got := findGitDir(dir); got != "" {
			t.Fatalf("findGitDir on oversized .git = %q, want empty", got)
		}
	})
}
