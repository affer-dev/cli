package checkpoint

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

func setup(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.CreateSession(&schema.Session{
		ID: "s1", Title: "t", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1,
	}); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	return st, root
}

func appendMsg(t *testing.T, st *store.Store, id string) {
	t.Helper()
	m := &schema.Message{ID: id, SessionID: "s1", Role: schema.RoleUser, TimeCreated: 1}
	m.Parts = append(m.Parts, schema.NewTextPart(id+"p", "x"))
	if err := st.AppendMessage(m); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, p string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false
		}
		t.Fatal(err)
	}
	return string(b), true
}

func TestSnapshotAbsentVsEmpty(t *testing.T) {
	st, root := setup(t)
	absent := filepath.Join(root, "missing.txt")
	empty := filepath.Join(root, "empty.txt")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sn1, err := SnapshotBefore(st, "s1", "m1", absent)
	if err != nil {
		t.Fatal(err)
	}
	if sn1.Version != VersionInitialAbsent {
		t.Fatalf("absent file version = %q", sn1.Version)
	}
	sn2, err := SnapshotBefore(st, "s1", "m1", empty)
	if err != nil {
		t.Fatal(err)
	}
	if sn2.Version != VersionInitial {
		t.Fatalf("empty file version = %q", sn2.Version)
	}
	if sn2.Content != "" || sn1.Content != "" {
		t.Fatalf("contents should be empty: %q %q", sn1.Content, sn2.Content)
	}
	// dedupe: identical state is not re-inserted
	again, err := SnapshotBefore(st, "s1", "m2", empty)
	if err != nil {
		t.Fatal(err)
	}
	if again != nil {
		t.Fatalf("expected dedupe, got %+v", again)
	}
	snaps, _ := st.SnapshotsForSession("s1", empty)
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot for empty file, got %d", len(snaps))
	}
}

func TestSnapshotVersionProgression(t *testing.T) {
	st, root := setup(t)
	p := filepath.Join(root, "a.txt")
	if err := os.WriteFile(p, []byte("v0"), 0o644); err != nil {
		t.Fatal(err)
	}
	s0, _ := SnapshotBefore(st, "s1", "m1", p)
	if s0.Version != VersionInitial {
		t.Fatalf("first = %q", s0.Version)
	}
	if err := os.WriteFile(p, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	s1, _ := SnapshotAfter(st, "s1", "m1", p)
	if s1.Version != "v1" {
		t.Fatalf("second = %q", s1.Version)
	}
	if err := os.WriteFile(p, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	s2, _ := SnapshotBefore(st, "s1", "m2", p)
	if s2.Version != "v2" {
		t.Fatalf("third = %q", s2.Version)
	}
}

func TestSnapshotCRLFRoundtrip(t *testing.T) {
	st, root := setup(t)
	p := filepath.Join(root, "crlf.txt")
	original := "line1\r\nline2\r\n"
	if err := os.WriteFile(p, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	// The cutoff message must exist in history for a message rewind.
	appendMsg(t, st, "m1")
	if _, err := SnapshotBefore(st, "s1", "m1", p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("rewritten\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Rewind(st, root, RewindCode, "", "s1", "m1"); err != nil {
		t.Fatal(err)
	}
	got, ok := readFile(t, p)
	if !ok || got != original {
		t.Fatalf("CRLF not restored: %q (exists=%v)", got, ok)
	}
}

func TestRewindDeletesCreatedAndRestoresModified(t *testing.T) {
	st, root := setup(t)
	modified := filepath.Join(root, "modified.txt")
	created := filepath.Join(root, "created.txt")
	preEmpty := filepath.Join(root, "preempty.txt")

	if err := os.WriteFile(modified, []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(preEmpty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// checkpoint 1: pre-state of modified + preempty
	if _, err := SnapshotBefore(st, "s1", "m1", modified); err != nil {
		t.Fatal(err)
	}
	appendMsg(t, st, "m1")
	if _, err := SnapshotBefore(st, "s1", "m1", preEmpty); err != nil {
		t.Fatal(err)
	}
	// checkpoint 2 (cutoff message m2): next turn starts
	appendMsg(t, st, "m2")

	// edits after the cutoff
	if err := os.WriteFile(modified, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	// a file created after the cutoff
	if _, err := SnapshotBefore(st, "s1", "m3", created); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(created, []byte("new file"), 0o644); err != nil {
		t.Fatal(err)
	}
	// mutate the pre-existing empty file
	if err := os.WriteFile(preEmpty, []byte("now has content"), 0o644); err != nil {
		t.Fatal(err)
	}
	appendMsg(t, st, "m3")

	if err := Rewind(st, root, RewindBoth, "", "s1", "m2"); err != nil {
		t.Fatal(err)
	}
	if got, ok := readFile(t, modified); !ok || got != "orig" {
		t.Fatalf("modified not restored: %q exists=%v", got, ok)
	}
	if _, ok := readFile(t, created); ok {
		t.Fatalf("created file should have been deleted")
	}
	if got, ok := readFile(t, preEmpty); !ok || got != "" {
		t.Fatalf("pre-existing empty file should exist empty: %q exists=%v", got, ok)
	}
	// conversation truncated to m2
	hist, err := st.History("s1", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 2 || hist[1].ID != "m2" {
		t.Fatalf("conversation not truncated: %+v", hist)
	}
}

func TestRewindByCheckpointID(t *testing.T) {
	st, root := setup(t)
	p := filepath.Join(root, "c.txt")
	if err := os.WriteFile(p, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	cp, err := SnapshotBefore(st, "s1", "m1", p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SnapshotAfter(st, "s1", "m1", p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("three"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Rewind(st, root, RewindCode, cp.ID, "s1", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := readFile(t, p); got != "one" {
		t.Fatalf("checkpoint restore got %q", got)
	}
}

func TestSnapshotConcurrent(t *testing.T) {
	st, root := setup(t)
	done := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func(i int) {
			p := filepath.Join(root, "conc.txt")
			if err := os.WriteFile(p, []byte{byte('a' + i)}, 0o644); err != nil {
				done <- err
				return
			}
			_, err := SnapshotBefore(st, "s1", "m1", p)
			done <- err
		}(i)
	}
	for i := 0; i < 8; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	snaps, err := st.SnapshotsForSession("s1", filepath.Join(root, "conc.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) == 0 {
		t.Fatal("no snapshots recorded")
	}
}

// TestRewindToMessageKeepsCutoffTurnEdits verifies a message rewind restores
// the state at the end of the selected turn: that turn's own edits are kept
// and only later turns are undone.
func TestRewindToMessageKeepsCutoffTurnEdits(t *testing.T) {
	st, root := setup(t)
	p := filepath.Join(root, "f.txt")
	if err := os.WriteFile(p, []byte("v0"), 0o644); err != nil {
		t.Fatal(err)
	}

	appendMsg(t, st, "m1")
	if _, err := SnapshotBefore(st, "s1", "m1", p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SnapshotAfter(st, "s1", "m1", p); err != nil {
		t.Fatal(err)
	}

	appendMsg(t, st, "m2")
	// The pre-edit state equals the last stored content, so dedupe skips it.
	if _, err := SnapshotBefore(st, "s1", "m2", p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SnapshotAfter(st, "s1", "m2", p); err != nil {
		t.Fatal(err)
	}

	appendMsg(t, st, "m3")

	if err := Rewind(st, root, RewindCode, "", "s1", "m2"); err != nil {
		t.Fatalf("rewind to m2: %v", err)
	}
	if got, _ := readFile(t, p); got != "v2" {
		t.Fatalf("rewind to m2 = %q, want post-m2 %q", got, "v2")
	}

	if err := Rewind(st, root, RewindCode, "", "s1", "m1"); err != nil {
		t.Fatalf("rewind to m1: %v", err)
	}
	if got, _ := readFile(t, p); got != "v1" {
		t.Fatalf("rewind to m1 = %q, want post-m1 %q", got, "v1")
	}
}

// TestRewindUnknownTargetsError ensures an unresolvable rewind target fails
// loudly instead of silently doing nothing.
func TestRewindUnknownTargetsError(t *testing.T) {
	st, root := setup(t)
	p := filepath.Join(root, "a.txt")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	appendMsg(t, st, "m1")
	if _, err := SnapshotBefore(st, "s1", "m1", p); err != nil {
		t.Fatal(err)
	}

	if err := Rewind(st, root, RewindCode, "", "s1", "nope"); err == nil || !strings.Contains(err.Error(), "unknown message") {
		t.Fatalf("unknown message cutoff error = %v", err)
	}
	if err := Rewind(st, root, RewindCode, "snap_nope", "s1", ""); err == nil || !strings.Contains(err.Error(), "unknown checkpoint") {
		t.Fatalf("unknown checkpoint error = %v", err)
	}
	if got, _ := readFile(t, p); got != "x" {
		t.Fatalf("failed rewind must not touch files: %q", got)
	}
}

// TestSnapshotSkipsOversizedAndBinary keeps snapshots bounded to text files.
func TestSnapshotSkipsOversizedAndBinary(t *testing.T) {
	st, root := setup(t)
	big := filepath.Join(root, "big.txt")
	if err := os.WriteFile(big, bytes.Repeat([]byte("a"), MaxSnapshotBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if sn, err := SnapshotBefore(st, "s1", "m1", big); err != nil || sn != nil {
		t.Fatalf("oversized snapshot = %v, %v; want nil", sn, err)
	}
	bin := filepath.Join(root, "img.bin")
	if err := os.WriteFile(bin, []byte{0xff, 0xfe, 0x00, 0x01}, 0o644); err != nil {
		t.Fatal(err)
	}
	if sn, err := SnapshotBefore(st, "s1", "m1", bin); err != nil || sn != nil {
		t.Fatalf("binary snapshot = %v, %v; want nil", sn, err)
	}
	snaps, err := st.AllSessionSnapshots("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 0 {
		t.Fatalf("skipped files recorded %d snapshots", len(snaps))
	}
}

func TestRewindInvalidModeReturnsError(t *testing.T) {
	st, root := setup(t)
	f := filepath.Join(root, "a.txt")
	if err := os.WriteFile(f, []byte("current"), 0o644); err != nil {
		t.Fatal(err)
	}
	appendMsg(t, st, "m1")
	sn, err := SnapshotBefore(st, "s1", "m1", f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("modified"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []RewindMode{"", "all", "invalid"} {
		err := Rewind(st, root, bad, sn.ID, "s1", "m1")
		if err == nil || !strings.Contains(err.Error(), "invalid rewind mode") {
			t.Fatalf("Rewind(mode=%q) error = %v, want invalid rewind mode", bad, err)
		}
	}
	if got, _ := readFile(t, f); got != "modified" {
		t.Fatalf("invalid rewind mode must not touch files: got %q, want %q", got, "modified")
	}
}

func TestRewindBothMissingMessageCutoffLeavesFilesUntouched(t *testing.T) {
	st, root := setup(t)
	f := filepath.Join(root, "doc.txt")
	if err := os.WriteFile(f, []byte("v0"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Take a snapshot with no messages in the session so MessageID remains empty.
	sn, err := SnapshotBefore(st, "s1", "", f)
	if err != nil {
		t.Fatal(err)
	}
	if sn.MessageID != "" {
		t.Fatalf("expected empty MessageID, got %q", sn.MessageID)
	}
	if err := os.WriteFile(f, []byte("v1-live"), 0o644); err != nil {
		t.Fatal(err)
	}

	err = Rewind(st, root, RewindBoth, sn.ID, "s1", "")
	if err == nil || !strings.Contains(err.Error(), "requires a message cutoff") {
		t.Fatalf("RewindBoth without message cutoff error = %v, want message cutoff error", err)
	}
	if got, _ := readFile(t, f); got != "v1-live" {
		t.Fatalf("failed RewindBoth mutated workspace file: got %q, want %q", got, "v1-live")
	}
}

func TestReadFileIfExistsBounded(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(f, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, exists, tooLarge, err := readFileIfExists(f, 10)
	if err != nil || !exists || tooLarge || got != "0123456789" {
		t.Fatalf("exact-limit read = (%q, %v, %v, %v)", got, exists, tooLarge, err)
	}

	got, exists, tooLarge, err = readFileIfExists(f, 9)
	if err != nil || !exists || !tooLarge || got != "" {
		t.Fatalf("over-limit read = (%q, %v, %v, %v); want (\"\", true, true, nil)", got, exists, tooLarge, err)
	}

	got, exists, tooLarge, err = readFileIfExists(filepath.Join(dir, "missing.txt"), 10)
	if err != nil || exists || tooLarge || got != "" {
		t.Fatalf("missing read = (%q, %v, %v, %v); want (\"\", false, false, nil)", got, exists, tooLarge, err)
	}
}

func TestRewindRestoresFileThatGrewPastMaxSnapshotBytes(t *testing.T) {
	st, root := setup(t)
	f := filepath.Join(root, "grow.txt")
	if err := os.WriteFile(f, []byte("small-original"), 0o644); err != nil {
		t.Fatal(err)
	}
	appendMsg(t, st, "m1")
	sn, err := SnapshotBefore(st, "s1", "m1", f)
	if err != nil {
		t.Fatal(err)
	}

	// Overwrite with a file larger than MaxSnapshotBytes.
	if err := os.WriteFile(f, bytes.Repeat([]byte("z"), MaxSnapshotBytes+64), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := Rewind(st, root, RewindCode, sn.ID, "s1", ""); err != nil {
		t.Fatalf("rewind oversized file: %v", err)
	}
	if got, _ := readFile(t, f); got != "small-original" {
		t.Fatalf("restored content = %q, want %q", got, "small-original")
	}
}

func TestSnapshotAndReadRejectDirectory(t *testing.T) {
	st, root := setup(t)
	subdir := filepath.Join(root, "adir")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := readFileIfExists(subdir, MaxSnapshotBytes); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("readFileIfExists(dir) error = %v, want not a regular file", err)
	}
	appendMsg(t, st, "m1")
	if _, err := SnapshotBefore(st, "s1", "m1", subdir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("SnapshotBefore(dir) error = %v, want not a regular file", err)
	}
}

func TestRewindSymlinkDoesNotChmodTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits and unprivileged symlinks differ on Windows")
	}
	st, root := setup(t)
	// Create a read-only target inside workspace so workspace confinement passes,
	// and verify chmodIfRegular + Rewind never mutate the symlink target's mode bits.
	target := filepath.Join(root, "readonly_target.txt")
	if err := os.WriteFile(target, []byte("secret-target"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(target, 0o600) })

	f := filepath.Join(root, "work.txt")
	if err := os.WriteFile(f, []byte("original-work"), 0o644); err != nil {
		t.Fatal(err)
	}
	appendMsg(t, st, "m1")
	sn, err := SnapshotBefore(st, "s1", "m1", f)
	if err != nil {
		t.Fatal(err)
	}

	// Replace work.txt with a symlink pointing to the 0o400 target.
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, f); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	// Directly verify chmodIfRegular does not follow the symlink.
	chmodIfRegular(f, 0o644)
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o400 {
		t.Fatalf("chmodIfRegular mutated symlink target mode to %o, want 0400", info.Mode().Perm())
	}

	// Rewind replaces the symlink with the snapshotted regular file without altering target permissions.
	if err := Rewind(st, root, RewindCode, sn.ID, "s1", ""); err != nil {
		t.Fatalf("Rewind over symlink: %v", err)
	}
	linfo, err := os.Lstat(f)
	if err != nil {
		t.Fatal(err)
	}
	if !linfo.Mode().IsRegular() {
		t.Fatalf("rewound path mode = %v, want regular file", linfo.Mode())
	}
	if got, _ := readFile(t, f); got != "original-work" {
		t.Fatalf("rewound content = %q, want %q", got, "original-work")
	}
	info, err = os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o400 {
		t.Fatalf("Rewind mutated symlink target mode to %o, want 0400", info.Mode().Perm())
	}
}

func BenchmarkSnapshotBeforeLargeSession(b *testing.B) {
	dir := b.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { st.Close() })
	if _, err := st.CreateSession(&schema.Session{
		ID: "bench-s1", Title: "bench", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1,
	}); err != nil {
		b.Fatal(err)
	}

	// Populate 300 messages with 4 KiB payloads to simulate a long session with tool outputs.
	payload := strings.Repeat("x", 4096)
	for i := 0; i < 300; i++ {
		id := fmt.Sprintf("m-%04d", i)
		m := &schema.Message{
			ID:          id,
			SessionID:   "bench-s1",
			Role:        schema.RoleAssistant,
			TimeCreated: int64(1000 + i),
		}
		m.Parts = append(m.Parts, schema.NewTextPart(id+"-p", payload))
		if err := st.AppendMessage(m); err != nil {
			b.Fatal(err)
		}
	}

	root := filepath.Join(dir, "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		b.Fatal(err)
	}
	target := filepath.Join(root, "target.go")
	if err := os.WriteFile(target, []byte("package main\n// initial\n"), 0o644); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sn, err := SnapshotBefore(st, "bench-s1", "", target)
		if err != nil {
			b.Fatal(err)
		}
		if i == 0 && (sn == nil || sn.MessageID != "m-0299") {
			b.Fatalf("first snapshot = %+v, want MessageID m-0299", sn)
		}
	}
}

func BenchmarkSnapshotBeforeRepeatedEdits(b *testing.B) {
	dir := b.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { st.Close() })
	if _, err := st.CreateSession(&schema.Session{
		ID: "bench-rep", Title: "bench", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1,
	}); err != nil {
		b.Fatal(err)
	}

	root := filepath.Join(dir, "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		b.Fatal(err)
	}
	target := filepath.Join(root, "large.go")

	// Seed 40 historical ~200 KiB snapshots in SQLite.
	bodyBase := strings.Repeat("func line() { /* padding for realistic 200KB source file */ }\n", 3200)
	for i := 0; i < 40; i++ {
		content := fmt.Sprintf("// version %03d\n", i) + bodyBase
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
		if _, err := SnapshotBefore(st, "bench-rep", fmt.Sprintf("m-%02d", i), target); err != nil {
			b.Fatal(err)
		}
	}

	// Benchmark SnapshotBefore on the latest (deduped) state so b.N iterations
	// measure the exact per-edit lookup + dedupe cost with 40 prior 200 KiB rows.
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sn, err := SnapshotBefore(st, "bench-rep", "m-40", target)
		if err != nil {
			b.Fatal(err)
		}
		if sn != nil {
			b.Fatalf("expected dedupe nil, got %+v", sn)
		}
	}
}

func TestSnapshotRepeatedEditsAbsentDedupeAndRewind(t *testing.T) {
	st, root := setup(t)
	p := filepath.Join(root, "cycle.txt")

	// 1. Initial absent snapshot.
	s0, err := SnapshotBefore(st, "s1", "m1", p)
	if err != nil || s0 == nil {
		t.Fatalf("s0 = (%+v, %v)", s0, err)
	}
	if s0.Version != VersionInitialAbsent || !strings.HasSuffix(s0.ID, "_initial_absent_1") {
		t.Fatalf("s0 = id=%q ver=%q", s0.ID, s0.Version)
	}
	// Dedupe absent -> absent.
	if dup, err := SnapshotBefore(st, "s1", "m1", p); err != nil || dup != nil {
		t.Fatalf("absent dedupe = (%+v, %v), want (nil, nil)", dup, err)
	}

	// 2. Create file -> v1.
	if err := os.WriteFile(p, []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	s1, err := SnapshotAfter(st, "s1", "m1", p)
	if err != nil || s1 == nil {
		t.Fatalf("s1 = (%+v, %v)", s1, err)
	}
	if s1.Version != "v1" || !strings.HasSuffix(s1.ID, "_v1_2") {
		t.Fatalf("s1 = id=%q ver=%q", s1.ID, s1.Version)
	}
	// Dedupe identical content.
	if dup, err := SnapshotBefore(st, "s1", "m2", p); err != nil || dup != nil {
		t.Fatalf("content dedupe = (%+v, %v), want (nil, nil)", dup, err)
	}

	// 3. Delete file -> v2:absent.
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	s2, err := SnapshotAfter(st, "s1", "m2", p)
	if err != nil || s2 == nil {
		t.Fatalf("s2 = (%+v, %v)", s2, err)
	}
	if s2.Version != "v2:absent" || !strings.HasSuffix(s2.ID, "_v2_absent_3") {
		t.Fatalf("s2 = id=%q ver=%q", s2.ID, s2.Version)
	}

	// 4. Recreate file -> v3.
	if err := os.WriteFile(p, []byte("beta"), 0o644); err != nil {
		t.Fatal(err)
	}
	s3, err := SnapshotAfter(st, "s1", "m3", p)
	if err != nil || s3 == nil {
		t.Fatalf("s3 = (%+v, %v)", s3, err)
	}
	if s3.Version != "v3" || !strings.HasSuffix(s3.ID, "_v3_4") {
		t.Fatalf("s3 = id=%q ver=%q", s3.ID, s3.Version)
	}

	// 5. Rewind back to s1 restores "alpha", then rewind to s0 removes file.
	if err := Rewind(st, root, RewindCode, s2.ID, "s1", ""); err != nil {
		t.Fatalf("Rewind to s2 (pre-delete): %v", err)
	}
	if got, ok := readFile(t, p); !ok || got != "alpha" {
		t.Fatalf("after rewind to s2: (%q, %v), want (\"alpha\", true)", got, ok)
	}
	if err := Rewind(st, root, RewindCode, s0.ID, "s1", ""); err != nil {
		t.Fatalf("Rewind to s0: %v", err)
	}
	if _, ok := readFile(t, p); ok {
		t.Fatal("after rewind to s0: file should be absent")
	}
}
