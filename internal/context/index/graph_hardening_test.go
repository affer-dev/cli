package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestReadGitHeadRejectsRefPathTraversalAndAbsoluteRef(t *testing.T) {
	parent := t.TempDir()
	outside := filepath.Join(parent, "outside.txt")
	if err := os.WriteFile(outside, []byte("SECRET_OUTSIDE_CONTENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	repo := filepath.Join(parent, "repo")
	gitDir := filepath.Join(repo, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Relative path traversal out of .git/
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: ../../outside.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readGitHead(context.Background(), repo); got != "" {
		t.Fatalf("readGitHead traversed relative ref: got %q, want empty", got)
	}

	// Absolute path ref
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: "+filepath.ToSlash(outside)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readGitHead(context.Background(), repo); got != "" {
		t.Fatalf("readGitHead read absolute ref: got %q, want empty", got)
	}

	// Windows drive-letter ref
	if _, ok := resolveContainedRefPath(gitDir, `C:\Windows\win.ini`); ok {
		t.Fatalf("resolveContainedRefPath must reject Windows drive-letter path")
	}
}

func TestGraphReadersSkipOversizedAndNonRegularFiles(t *testing.T) {
	repo := t.TempDir()
	gitDir := filepath.Join(repo, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}

	makeSparse := func(p string, size int64) {
		t.Helper()
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
	}

	makeSparse(filepath.Join(repo, "go.mod"), maxGoModBytes+1)
	if mod := readGoModulePath(repo); mod != "" {
		t.Fatalf("oversized go.mod returned %q, want empty", mod)
	}

	makeSparse(filepath.Join(gitDir, "HEAD"), maxGitMetaBytes+1)
	if head := readGitHead(context.Background(), repo); head != "" {
		t.Fatalf("oversized HEAD returned %q, want empty", head)
	}

	makeSparse(filepath.Join(gitDir, "packed-refs"), maxPackedRefsBytes+1)
	if sha := readPackedRef(gitDir, "refs/heads/main"); sha != "" {
		t.Fatalf("oversized packed-refs returned %q, want empty", sha)
	}

	// Directory in place of go.mod is skipped cleanly.
	repo2 := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo2, "go.mod"), 0o755); err != nil {
		t.Fatal(err)
	}
	if mod := readGoModulePath(repo2); mod != "" {
		t.Fatalf("directory go.mod returned %q, want empty", mod)
	}
}

func TestReadGitChurnNilContextDoesNotPanic(t *testing.T) {
	churn := readGitChurn(nil, t.TempDir())
	if churn == nil {
		t.Fatalf("expected non-nil map from readGitChurn(nil, ...)")
	}
}
