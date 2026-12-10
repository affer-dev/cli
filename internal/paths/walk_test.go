package paths

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// flatTree writes n files into dir and returns dir.
func flatTree(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < n; i++ {
		name := filepath.Join(dir, "f"+itoa(i)+".txt")
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestWalkPreCanceledEmptyDirectory(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := WalkProjectFiles(t.TempDir(), WalkOptions{Context: ctx, IncludeIgnored: true}, func(string, os.DirEntry) error {
		t.Fatal("called visitor after cancellation")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("empty directory hid cancellation: %v", err)
	}
}

func TestWalkChecksCancelBeforeDescending(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "nested", "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var seen []string
	err := WalkProjectFiles(root, WalkOptions{Context: ctx, IncludeIgnored: true}, func(rel string, d os.DirEntry) error {
		seen = append(seen, rel)
		if rel == "nested" {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || len(seen) != 1 || seen[0] != "nested" {
		t.Fatalf("canceled directory was descended into: seen=%v err=%v", seen, err)
	}
}

func TestWalkDepthAndDirectoryBudget(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "nested", "deeper", "deepest"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "nested", "deeper", "deepest", "hit.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var seen []string
	err := WalkProjectFiles(root, WalkOptions{IncludeIgnored: true, MaxDepth: 1}, func(rel string, d os.DirEntry) error {
		seen = append(seen, rel)
		return nil
	})
	if err != nil || len(seen) != 1 || seen[0] != "nested" {
		t.Fatalf("depth 1 descended into children: seen=%v err=%v", seen, err)
	}
	seen = nil
	err = WalkProjectFiles(root, WalkOptions{IncludeIgnored: true, MaxEntries: 1}, func(rel string, d os.DirEntry) error {
		seen = append(seen, rel)
		return nil
	})
	if !errors.Is(err, ErrWalkBudget) || len(seen) != 1 || seen[0] != "nested" {
		t.Fatalf("budget did not count directory before descent: seen=%v err=%v", seen, err)
	}
}

func TestGitWalkCancelsDuringEnumeration(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	root := flatTree(t, 20)
	if out, err := exec.Command("git", "init", "--quiet", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	visited := 0
	err := WalkProjectFiles(root, WalkOptions{Context: ctx}, func(string, os.DirEntry) error {
		visited++
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || visited != 1 {
		t.Fatalf("git enumeration ignored cancellation: visits=%d err=%v", visited, err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// TestWalkCancelsPromptly proves a canceled context stops the directory walk
// within a couple of iterations instead of traversing the whole tree. This is
// the regression guard for the home-directory glob that hung for minutes.
func TestWalkCancelsPromptly(t *testing.T) {
	root := flatTree(t, 5000)
	ctx, cancel := context.WithCancel(context.Background())

	visited := 0
	err := WalkProjectFiles(root, WalkOptions{
		IncludeIgnored: true, // force the os.ReadDir path so the test is git-independent
		Context:        ctx,
	}, func(rel string, d os.DirEntry) error {
		visited++
		if visited == 3 {
			cancel()
		}
		return nil
	})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if visited > 6 {
		t.Fatalf("walk kept going after cancel: visited %d of 5000 entries", visited)
	}
}

// TestWalkEntryBudget proves the entry cap returns ErrWalkBudget and partial
// results rather than walking an unbounded tree.
func TestWalkEntryBudget(t *testing.T) {
	root := flatTree(t, 200)
	visited := 0
	err := WalkProjectFiles(root, WalkOptions{
		IncludeIgnored: true,
		MaxEntries:     10,
	}, func(rel string, d os.DirEntry) error {
		visited++
		return nil
	})

	if !errors.Is(err, ErrWalkBudget) {
		t.Fatalf("expected ErrWalkBudget, got %v", err)
	}
	if visited != 10 {
		t.Fatalf("expected the budget to stop at 10 entries, visited %d", visited)
	}
}

// TestWalkSkipsProfileDebris proves the Windows profile debris directories are
// never traversed by the fallback walk.
func TestWalkSkipsProfileDebris(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"AppData", "$RECYCLE.BIN", "System Volume Information", "keep"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name, "hit.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var seen []string
	err := WalkProjectFiles(root, WalkOptions{IncludeIgnored: false}, func(rel string, d os.DirEntry) error {
		seen = append(seen, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected walk error: %v", err)
	}
	for _, rel := range seen {
		for _, debris := range []string{"AppData/", "$RECYCLE.BIN/", "System Volume Information/"} {
			if len(rel) >= len(debris) && rel[:len(debris)] == debris {
				t.Fatalf("walked into skipped debris directory: %q", rel)
			}
		}
	}
	found := false
	for _, rel := range seen {
		if rel == "keep/hit.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected keep/hit.txt in walk results, got %v", seen)
	}
}

func TestGitFileWalkDepthCappedAndTruncatedDirDepth(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.name", "test")
	runGit("config", "user.email", "test@example.com")

	shallow := filepath.Join(root, "top.go")
	deep := filepath.Join(root, "a", "b", "c", "d", "deep.go") // depth 5
	if err := os.MkdirAll(filepath.Dir(deep), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shallow, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deep, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")

	w := DefaultWalker()

	// 1. Pattern == "" with MaxDepth: 4 -> gitFileWalk runs, sets DepthCapped, and emits truncated dir at Depth 4.
	var capped bool
	foundTruncDir := false
	err := w.Walk(context.Background(), WalkRequest{
		Root:        root,
		MaxDepth:    4,
		DepthCapped: &capped,
	}, func(e WalkEntry) error {
		if e.Depth > 4 {
			t.Fatalf("entry %q emitted with Depth=%d > MaxDepth=4", e.Rel, e.Depth)
		}
		if e.Rel == "a/b/c/d" {
			foundTruncDir = true
			if e.Depth != 4 {
				t.Fatalf("truncated dir %q Depth = %d, want 4", e.Rel, e.Depth)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Walk(Pattern=''): %v", err)
	}
	if !capped {
		t.Fatal("expected DepthCapped=true for gitFileWalk with Pattern=''")
	}
	if !foundTruncDir {
		t.Fatal("expected truncated directory a/b/c/d at Depth 4")
	}

	// 2. Non-empty Pattern with MaxDepth: 4 -> gitFileWalk still sets DepthCapped even though truncated dirs are skipped.
	capped = false
	err = w.Walk(context.Background(), WalkRequest{
		Root:        root,
		Pattern:     "**/*.go",
		MaxDepth:    4,
		DepthCapped: &capped,
	}, func(e WalkEntry) error {
		if e.Depth > 4 {
			t.Fatalf("entry %q emitted with Depth=%d > MaxDepth=4", e.Rel, e.Depth)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Walk(Pattern='**/*.go'): %v", err)
	}
	if !capped {
		t.Fatal("expected DepthCapped=true for gitFileWalk with non-empty Pattern")
	}
}
