package tui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runDiffGit(tb testing.TB, dir string, args ...string) string {
	tb.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initDiffBenchRepo(tb testing.TB) string {
	tb.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		tb.Skip("git not installed")
	}
	dir := tb.TempDir()
	runDiffGit(tb, dir, "init", "-b", "main")
	runDiffGit(tb, dir, "config", "user.name", "Test User")
	runDiffGit(tb, dir, "config", "user.email", "test@example.com")
	return dir
}

func TestCollectDiffBranchesUnbornDetachedAndHomeGuard(t *testing.T) {
	t.Run("normal_branch_modified_and_untracked", func(t *testing.T) {
		dir := initDiffBenchRepo(t)
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\nfunc Old() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runDiffGit(t, dir, "add", "a.go")
		runDiffGit(t, dir, "commit", "-m", "init")

		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\nfunc New() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "u.txt"), []byte("untracked\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		rep := CollectDiff(dir, filepath.Join(dir, "other-home"))
		if rep.BaseLabel != "HEAD" || rep.Branch != "main" {
			t.Fatalf("BaseLabel=%q Branch=%q, want HEAD/main", rep.BaseLabel, rep.Branch)
		}
		if len(rep.Files) != 2 {
			t.Fatalf("Files len = %d, want 2: %+v", len(rep.Files), rep.Files)
		}
		if !strings.Contains(rep.RawDiff, "func New()") {
			t.Fatalf("RawDiff missing modified content: %q", rep.RawDiff)
		}
	})

	t.Run("detached_head", func(t *testing.T) {
		dir := initDiffBenchRepo(t)
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runDiffGit(t, dir, "add", "a.go")
		runDiffGit(t, dir, "commit", "-m", "init")
		sha := runDiffGit(t, dir, "rev-parse", "HEAD")
		runDiffGit(t, dir, "checkout", "--detach", sha)
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		rep := CollectDiff(dir, filepath.Join(dir, "other-home"))
		if rep.BaseLabel != "HEAD" || rep.Branch != "" {
			t.Fatalf("detached HEAD BaseLabel=%q Branch=%q, want HEAD/\"\"", rep.BaseLabel, rep.Branch)
		}
		if len(rep.Files) != 1 || rep.Files[0].Path != "a.go" {
			t.Fatalf("detached Files = %+v, want [a.go]", rep.Files)
		}
	})

	t.Run("unborn_repo_staged_unstaged_and_untracked", func(t *testing.T) {
		dir := initDiffBenchRepo(t)
		if err := os.WriteFile(filepath.Join(dir, "staged.txt"), []byte("staged-line\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runDiffGit(t, dir, "add", "staged.txt")
		// Modify staged file in working tree so both --cached and unstaged diffs have content.
		if err := os.WriteFile(filepath.Join(dir, "staged.txt"), []byte("staged-line\nunstaged-line\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "extra.txt"), []byte("brand-new\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		rep := CollectDiff(dir, filepath.Join(dir, "other-home"))
		if rep.BaseLabel != "unborn" || rep.Branch != "" {
			t.Fatalf("unborn BaseLabel=%q Branch=%q, want unborn/\"\"", rep.BaseLabel, rep.Branch)
		}
		idxStaged := strings.Index(rep.RawDiff, "+staged-line")
		idxUnstaged := strings.Index(rep.RawDiff, "+unstaged-line")
		if idxStaged < 0 || idxUnstaged < 0 || idxStaged > idxUnstaged {
			t.Fatalf("unborn RawDiff missing or out-of-order staged/unstaged sections:\n%s", rep.RawDiff)
		}
		if len(rep.Files) != 3 {
			t.Fatalf("unborn Files len = %d, want 3: %+v", len(rep.Files), rep.Files)
		}
	})

	t.Run("home_root_guard_unborn", func(t *testing.T) {
		dir := initDiffBenchRepo(t)
		rep := CollectDiff(dir, dir)
		if !strings.Contains(rep.StatusMsg, "diff skipped: git root is home directory") {
			t.Fatalf("home-root unborn StatusMsg = %q", rep.StatusMsg)
		}
	})
}

func BenchmarkCollectDiff(b *testing.B) {
	dir := initDiffBenchRepo(b)
	for i := 0; i < 10; i++ {
		p := filepath.Join(dir, "file"+string(rune('0'+i))+".go")
		if err := os.WriteFile(p, []byte("package demo\n// initial content\n"), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	runDiffGit(b, dir, "add", ".")
	runDiffGit(b, dir, "commit", "-m", "init")

	for i := 0; i < 5; i++ {
		p := filepath.Join(dir, "file"+string(rune('0'+i))+".go")
		if err := os.WriteFile(p, []byte("package demo\n// modified content\nfunc Changed() {}\n"), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("new file\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	otherHome := filepath.Join(dir, "other-home")

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep := CollectDiff(dir, otherHome)
		if len(rep.Files) != 6 {
			b.Fatalf("Files len = %d, want 6", len(rep.Files))
		}
	}
}
