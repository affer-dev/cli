package gates

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/checkpoint"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

// TestGate8WindowsCrossCompile builds ./cmd/afference for windows/amd64.
func TestGate8WindowsCrossCompile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("already on windows")
	}
	if goMissing {
		t.Skip("go toolchain unavailable")
	}
	out := filepath.Join(t.TempDir(), "afference.exe")
	cmd := exec.Command(goTool(), "build", "-o", out, "./cmd/afference")
	cmd.Dir = repoRoot(t)
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	if o, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("GOOS=windows go build ./cmd/afference: %v\n%s", err, o)
	}
	if info, err := os.Stat(out); err != nil || info.Size() == 0 {
		t.Fatalf("windows binary missing: %v", err)
	}
}

// TestGate8BOMConfig parses a UTF-8 BOM config file via config.Load.
func TestGate8BOMConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "cfg"))
	dir := t.TempDir()
	path := filepath.Join(dir, "affer.json")
	dataDir := filepath.Join(dir, "bomdata")
	quotedDir, err := json.Marshal(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	content := "{\n  \"model\": \"anthropic/claude-test\",\n  \"data\": {\"directory\": " + string(quotedDir) + "}\n}\n"
	if err := os.WriteFile(path, append([]byte("\xEF\xBB\xBF"), content...), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{ExtraPath: path})
	if err != nil {
		t.Fatalf("config.Load with BOM: %v", err)
	}
	if cfg.Data.Directory != dataDir {
		t.Fatalf("data.directory = %q, want %q", cfg.Data.Directory, dataDir)
	}
	if cfg.Model.String() != "anthropic/claude-test" {
		t.Fatalf("model = %q", cfg.Model.String())
	}
}

// TestGate8CRLFRewind verifies a CRLF file round-trips through
// checkpoint snapshot + rewind with its CRLF line endings preserved.
func TestGate8CRLFRewind(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "s-crlf", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1}); err != nil {
		t.Fatal(err)
	}

	f := filepath.Join(dir, "windows.txt")
	original := "line one\r\nline two\r\n"
	if err := os.WriteFile(f, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := checkpoint.SnapshotBefore(st, "s-crlf", "msg1", f)
	if err != nil {
		t.Fatal(err)
	}

	// Mutate the file (LF endings, different content).
	if err := os.WriteFile(f, []byte("line one\nline two changed\nline three\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checkpoint.Rewind(st, dir, checkpoint.RewindCode, snap.ID, "s-crlf", ""); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	data, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != original {
		t.Fatalf("rewound content = %q, want original %q", data, original)
	}
	if !strings.Contains(string(data), "\r\n") {
		t.Fatal("CRLF line endings not preserved after rewind")
	}
}

// TestGate8ToolFlowCheckpointRewind edits a file twice through the real
// write/edit tools and verifies a rewind to the first checkpoint restores the
// pre-session content. Regression: the tool layer never recorded pre-edit
// snapshots, so a rewind could not restore anything.
func TestGate8ToolFlowCheckpointRewind(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "s-flow", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1}); err != nil {
		t.Fatal(err)
	}
	msg := &schema.Message{ID: "m1", SessionID: "s-flow", Role: schema.RoleUser, TimeCreated: 1}
	msg.Parts = append(msg.Parts, schema.NewTextPart("m1p", "x"))
	if err := st.AppendMessage(msg); err != nil {
		t.Fatal(err)
	}

	p := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(p, []byte("ORIGINAL"), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	ctx := &tools.Context{
		Root:      dir,
		SessionID: "s-flow",
		OnBeforeFileWrite: func(sessionID, path string) {
			_, _ = checkpoint.SnapshotBefore(st, sessionID, "", path)
		},
		OnFileWrite: func(sessionID, path string) {
			_, _ = checkpoint.SnapshotAfter(st, sessionID, "", path)
		},
	}
	if res := reg.Run(ctx, "read", `{"path":"note.txt"}`); res.IsErr {
		t.Fatal(res.Output)
	}
	if res := reg.Run(ctx, "write", `{"path":"note.txt","content":"EDIT1"}`); res.IsErr {
		t.Fatal(res.Output)
	}
	if res := reg.Run(ctx, "edit", `{"path":"note.txt","oldText":"EDIT1","newText":"EDIT2"}`); res.IsErr {
		t.Fatal(res.Output)
	}

	snaps, err := st.SnapshotsForSession("s-flow", p)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) == 0 {
		t.Fatal("tool flow recorded no snapshots")
	}
	if snaps[0].Version != checkpoint.VersionInitial || snaps[0].Content != "ORIGINAL" {
		t.Fatalf("first snapshot = %q %q, want initial/ORIGINAL", snaps[0].Version, snaps[0].Content)
	}
	if err := checkpoint.Rewind(st, dir, checkpoint.RewindCode, snaps[0].ID, "s-flow", ""); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "ORIGINAL" {
		t.Fatalf("after rewind = %q, want ORIGINAL", got)
	}
}

// TestGate8StackedForkTitles verifies the fork-title ladder.
func TestGate8StackedForkTitles(t *testing.T) {
	t1 := store.SuggestForkTitle("Foo")
	if t1 != "Foo (fork)" {
		t.Fatalf("1st fork title = %q", t1)
	}
	t2 := store.SuggestForkTitle(t1)
	if t2 != "Foo (fork x2)" {
		t.Fatalf("2nd fork title = %q", t2)
	}
	t3 := store.SuggestForkTitle(t2)
	if t3 != "Foo (fork x3)" {
		t.Fatalf("3rd fork title = %q", t3)
	}
	// Forking an oddly-suffixed title restarts the ladder.
	if got := store.SuggestForkTitle("Foo (fork typo)"); got != "Foo (fork typo) (fork)" {
		t.Fatalf("odd suffix = %q", got)
	}
}

// TestGate8BackgroundBashTimeoutKill runs the bash tool with a 300ms
// timeout on `sleep 5` and verifies a fast timeout error and that the
// child process group is dead.
func TestGate8BackgroundBashTimeoutKill(t *testing.T) {
	reg := tools.NewRegistry()
	cwd := t.TempDir()
	ctx := &tools.Context{Root: cwd, Cwd: &cwd}

	start := time.Now()
	res := reg.Run(ctx, "bash", `{"command":"sleep 5 && touch after_sleep_marker","timeout":300}`)
	elapsed := time.Since(start)

	if !res.IsErr {
		t.Fatalf("expected timeout error, got: %q", res.Output)
	}
	if !strings.Contains(res.Output, "timed out") {
		t.Fatalf("output missing timeout status: %q", res.Output)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("bash tool returned after %v, want < ~2s", elapsed)
	}
	// The post-sleep marker must never appear: the whole process group
	// was killed, not just the shell.
	if _, err := os.Stat(filepath.Join(cwd, "after_sleep_marker")); err == nil {
		t.Fatal("process group survived the timeout kill (marker file exists)")
	}
	// No lingering `sleep` process from our command.
	if out, err := exec.Command("pgrep", "-x", "sleep").CombinedOutput(); err == nil && len(strings.TrimSpace(string(out))) > 0 {
		// Only fail if the pid belongs to a sleep started within our
		// lifetime; other users' sleeps are possible in shared sandboxes.
		t.Logf("pgrep sleep returned: %s (may be unrelated)", out)
	}
}

// TestGate8FullCheckpointRewind snapshots two files before edits,
// rewinds in code mode, and verifies both contents are restored.
func TestGate8FullCheckpointRewind(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "s-rewind", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1}); err != nil {
		t.Fatal(err)
	}

	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "sub", "b.txt")
	if err := os.MkdirAll(filepath.Dir(b), 0o755); err != nil {
		t.Fatal(err)
	}
	originalA, originalB := "alpha v1\n", "beta v1\n"
	os.WriteFile(a, []byte(originalA), 0o644)
	os.WriteFile(b, []byte(originalB), 0o644)
	// A message-cutoff rewind requires the cutoff message to exist.
	g8msg := &schema.Message{ID: "m1", SessionID: "s-rewind", Role: schema.RoleUser, TimeCreated: 1}
	g8msg.Parts = append(g8msg.Parts, schema.NewTextPart("m1p", "x"))
	if err := st.AppendMessage(g8msg); err != nil {
		t.Fatal(err)
	}

	snapA, err := checkpoint.SnapshotBefore(st, "s-rewind", "m1", a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkpoint.SnapshotBefore(st, "s-rewind", "m1", b); err != nil {
		t.Fatal(err)
	}

	// Edit both files.
	os.WriteFile(a, []byte("alpha edited\nmore edits\n"), 0o644)
	os.WriteFile(b, []byte("beta edited\n"), 0o644)

	// Rewind to the FIRST checkpoint (a.txt v1).
	if err := checkpoint.Rewind(st, dir, checkpoint.RewindCode, snapA.ID, "s-rewind", ""); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	gotA, _ := os.ReadFile(a)
	gotB, _ := os.ReadFile(b)
	if string(gotA) != originalA {
		t.Errorf("a.txt after rewind = %q, want %q", gotA, originalA)
	}
	if string(gotB) != originalB {
		t.Errorf("b.txt after rewind = %q, want %q", gotB, originalB)
	}

	// Rewind again using a message cutoff instead of a checkpoint ID.
	os.WriteFile(a, []byte("alpha edited again\n"), 0o644)
	if err := checkpoint.Rewind(st, dir, checkpoint.RewindCode, "", "s-rewind", "m1"); err != nil {
		t.Fatalf("rewind by cutoff: %v", err)
	}
	gotA2, _ := os.ReadFile(a)
	if string(gotA2) != originalA {
		t.Errorf("a.txt after cutoff rewind = %q, want %q", gotA2, originalA)
	}
}

// keep the context import referenced even in short builds.
var _ = context.Background
