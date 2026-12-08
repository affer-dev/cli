package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/paths"
)

// TestPruneWalkCancelReturnsPartial proves a walk canceled mid-traversal stops
// promptly, reports context.Canceled, and still delivered the entries it saw
// before the cancel. This is the regression guard for a glob in a home
// directory that ran for minutes instead of honoring cancellation.
func TestPruneWalkCancelReturnsPartial(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 3000; i++ {
		if err := os.WriteFile(filepath.Join(root, "f"+itoaTool(i)+".txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	visited := 0
	err := pruneWalk(ctx, root, func(_ string, _ os.DirEntry) error {
		visited++
		if visited == 5 {
			cancel()
		}
		return nil
	}, true)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if visited >= 3000 {
		t.Fatalf("walk kept going after cancel: visited %d", visited)
	}
	if visited < 5 {
		t.Fatalf("expected at least 5 entries before cancel, saw %d", visited)
	}
}

func TestGrepCancellationNotesInEveryMode(t *testing.T) {
	for _, mode := range []string{"content", "files", "count"} {
		for _, singleFile := range []bool{false, true} {
			t.Run(mode+"/single="+strconv.FormatBool(singleFile), func(t *testing.T) {
				ctx, dir := newTestCtx(t)
				if err := os.WriteFile(filepath.Join(dir, "sample.txt"), []byte("needle\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				execCtx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx.ExecutionContext = execCtx
				ctx.CanReadPath = func(string) bool {
					cancel() // cancel after Registry.Run's initial check, during the tool
					return true
				}
				args := map[string]any{"pattern": "needle", "output_mode": mode}
				if singleFile {
					args["path"] = "sample.txt"
				}
				raw, _ := json.Marshal(args)
				res := NewRegistry().Run(ctx, "grep", string(raw))
				if res.IsErr || !strings.Contains(res.Output, "[walk canceled]") {
					t.Fatalf("partial zero-match output hid cancellation: %+v", res)
				}
			})
		}
	}
}

func TestGrepStopsWhileScanningLargeFile(t *testing.T) {
	ctx, dir := newTestCtx(t)
	data := strings.Repeat("aaaaab\n", 2_000_000)
	if err := os.WriteFile(filepath.Join(dir, "large.txt"), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	execCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx.ExecutionContext = execCtx
	ctx.CanReadPath = func(string) bool {
		time.AfterFunc(time.Millisecond, cancel)
		return true
	}
	started := time.Now()
	res := NewRegistry().Run(ctx, "grep", `{"pattern":"a+z","path":"large.txt","output_mode":"count"}`)
	if res.IsErr || !strings.Contains(res.Output, "[walk canceled]") {
		t.Fatalf("large single-file search ignored cancellation: %+v", res)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("canceled search took %s", elapsed)
	}
}

func TestScanFilePreCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out strings.Builder
	count, lines, full := 0, 0, false
	err := scanFileContext(ctx, filepath.Join(t.TempDir(), "missing.txt"), regexp.MustCompile("x"), "count", &out, &count, &lines, 1, "missing", map[string]bool{}, &full)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("scan attempted file I/O before checking cancellation: %v", err)
	}
}

func TestLsCancellationKeepsNoteAndSkipsExtraScan(t *testing.T) {
	ctx, dir := newTestCtx(t)
	if err := os.MkdirAll(filepath.Join(dir, "nested", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	execCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx.ExecutionContext = execCtx
	checks := 0
	ctx.CanReadPath = func(string) bool {
		checks++
		cancel()
		return true
	}
	res := NewRegistry().Run(ctx, "ls", `{"depth":1}`)
	if res.IsErr || !strings.Contains(res.Output, "[walk canceled]") || checks != 1 {
		t.Fatalf("ls kept scanning after cancellation: checks=%d result=%+v", checks, res)
	}
}

func TestLsEmptyDirsPreCanceled(t *testing.T) {
	ctx, dir := newTestCtx(t)
	if err := os.MkdirAll(filepath.Join(dir, "empty_sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	execCtx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ctx.walker().Walk(execCtx, paths.WalkRequest{
		Root:             dir,
		Policy:           ctx.compilePathPolicy(),
		MaxDepth:         2,
		IncludeEmptyDirs: true,
	}, func(paths.WalkEntry) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled empty-dir walk hid cancellation: %v", err)
	}
}

func TestGlobNarrowRootAndDepth(t *testing.T) {
	ctx, dir := newTestCtx(t)
	for _, path := range []string{"src/wanted.go", "src/nested/hidden.go", "other/hidden.go", "node_modules/ignored.go"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	checks := 0
	ctx.CanReadPath = func(path string) bool {
		checks++
		if filepath.ToSlash(path) != filepath.ToSlash(filepath.Join(dir, "src", "wanted.go")) {
			t.Errorf("glob visited unrelated file %s", path)
		}
		return true
	}
	res := NewRegistry().Run(ctx, "glob", `{"pattern":"src/*.go","include_ignored":true}`)
	if res.IsErr || !strings.HasSuffix(res.Output, "src/wanted.go") || checks != 1 {
		t.Fatalf("glob did not restrict traversal to literal prefix and depth: checks=%d result=%+v", checks, res)
	}
	ctx.CanReadPath = nil
	ignored := NewRegistry().Run(ctx, "glob", `{"pattern":"node_modules/*.go"}`)
	if ignored.IsErr || strings.Contains(ignored.Output, "ignored.go") {
		t.Fatalf("narrowing bypassed dependency exclusion: %+v", ignored)
	}
}

func TestGlobNarrowRootRespectsGitIgnore(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	ctx, dir := newTestCtx(t)
	if out, err := exec.Command("git", "init", "--quiet", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	for path, text := range map[string]string{
		".gitignore":        "ignored/\n",
		"ignored/hidden.go": "x",
		"src/.gitignore":    "hidden.go\n",
		"src/hidden.go":     "x",
		"src/visible.go":    "x",
	} {
		abs := filepath.Join(dir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, pattern := range []string{"ignored/*.go", "src/*.go"} {
		raw, _ := json.Marshal(map[string]any{"pattern": pattern})
		res := NewRegistry().Run(ctx, "glob", string(raw))
		if res.IsErr || strings.Contains(res.Output, "hidden.go") {
			t.Fatalf("narrowed glob bypassed Git ignores for %s: %+v", pattern, res)
		}
		if pattern == "src/*.go" && !strings.Contains(res.Output, "visible.go") {
			t.Fatalf("narrowed glob lost visible file: %+v", res)
		}
	}
}

// TestWalkPartialClassification pins the partial-vs-failure contract: budget,
// deadline, and cancel are partial results; any other error is a real failure.
func TestWalkPartialClassification(t *testing.T) {
	partial := []error{
		paths.ErrWalkBudget,
		context.DeadlineExceeded,
		context.Canceled,
	}
	for _, err := range partial {
		if !walkPartial(err) {
			t.Errorf("walkPartial(%v) = false, want true", err)
		}
		if walkNote(err) == "" {
			t.Errorf("walkNote(%v) empty, want an explanatory note", err)
		}
	}
	if walkPartial(errors.New("disk on fire")) {
		t.Error("walkPartial of a real error must be false")
	}
	if walkPartial(nil) {
		t.Error("walkPartial(nil) must be false")
	}
}

func itoaTool(n int) string {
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
