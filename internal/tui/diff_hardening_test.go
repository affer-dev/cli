package tui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.name", "Test User")
	runGit(t, dir, "config", "user.email", "test@example.com")
	return dir
}

func TestCollectDiffSubdirectoryUntrackedFiles(t *testing.T) {
	repo := initTestRepo(t)
	sub := filepath.Join(repo, "sub", "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "README.md")
	runGit(t, repo, "commit", "-q", "-m", "init")

	// Untracked files both at repo root and inside sub/pkg.
	if err := os.WriteFile(filepath.Join(repo, "root_note.txt"), []byte("root line 1\nroot line 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "nested.txt"), []byte("nested line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep := CollectDiff(sub, "")
	if rep.StatusMsg != "" {
		t.Fatalf("unexpected StatusMsg: %q", rep.StatusMsg)
	}

	byPath := map[string]DiffFile{}
	for _, f := range rep.Files {
		byPath[f.Path] = f
	}
	rootFile, ok := byPath["root_note.txt"]
	if !ok {
		t.Fatalf("missing root_note.txt in %+v", rep.Files)
	}
	if rootFile.Added != 2 || len(rootFile.Lines) != 2 || rootFile.Lines[0].Text != "root line 1" {
		t.Fatalf("root_note.txt content not loaded from topLevel: %+v", rootFile)
	}

	nestedFile, ok := byPath["sub/pkg/nested.txt"]
	if !ok {
		t.Fatalf("missing sub/pkg/nested.txt in %+v", rep.Files)
	}
	if nestedFile.Added != 1 || len(nestedFile.Lines) != 1 || nestedFile.Lines[0].Text != "nested line" {
		t.Fatalf("sub/pkg/nested.txt content not loaded from topLevel: %+v", nestedFile)
	}
}

func TestCollectDiffNonASCIIFilenames(t *testing.T) {
	repo := initTestRepo(t)
	// Force core.quotePath=true in repo config to ensure CollectDiff overrides it.
	runGit(t, repo, "config", "core.quotePath", "true")

	tracked := filepath.Join(repo, "café.txt")
	if err := os.WriteFile(tracked, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "café.txt")
	runGit(t, repo, "commit", "-q", "-m", "add non-ascii")

	if err := os.WriteFile(tracked, []byte("after\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	untracked := filepath.Join(repo, "naïve.txt")
	if err := os.WriteFile(untracked, []byte("fresh\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep := CollectDiff(repo, "")
	if rep.StatusMsg != "" {
		t.Fatalf("unexpected StatusMsg: %q", rep.StatusMsg)
	}
	byPath := map[string]DiffFile{}
	for _, f := range rep.Files {
		byPath[f.Path] = f
	}
	cf, ok := byPath["café.txt"]
	if !ok {
		t.Fatalf("expected unquoted path café.txt, got files: %+v", rep.Files)
	}
	if cf.Added != 1 || cf.Removed != 1 {
		t.Fatalf("café.txt diff counts = +%d/-%d, want +1/-1", cf.Added, cf.Removed)
	}
	nf, ok := byPath["naïve.txt"]
	if !ok {
		t.Fatalf("expected unquoted path naïve.txt, got files: %+v", rep.Files)
	}
	if !nf.Untracked || nf.Added != 1 || len(nf.Lines) != 1 || nf.Lines[0].Text != "fresh" {
		t.Fatalf("naïve.txt untracked diff mismatch: %+v", nf)
	}
}

func TestGitCmdOutputRespectsContextTimeout(t *testing.T) {
	repo := initTestRepo(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	_, _, err := gitCmdOutput(ctx, repo, "status")
	if err == nil {
		t.Fatal("expected deadline exceeded error for expired context")
	}
}
