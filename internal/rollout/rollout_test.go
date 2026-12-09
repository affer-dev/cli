package rollout

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUUIDv7MonotonicPrefixAndFormat(t *testing.T) {
	a := NewUUIDv7()
	time.Sleep(2 * time.Millisecond)
	b := NewUUIDv7()
	if len(a) != 36 || len(b) != 36 {
		t.Fatalf("unexpected UUID length: %q, %q", a, b)
	}
	if a[14] != '7' || b[14] != '7' {
		t.Fatalf("expected version 7 UUIDs, got %q, %q", a, b)
	}
	if b <= a {
		t.Fatalf("expected time-ordered UUIDv7 (%s > %s)", b, a)
	}
}

func TestAppendAndTailOffsetSkipsPartialLine(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 26, 10, 11, 12, 0, time.UTC)
	id := NewUUIDv7()
	p := NewRolloutPath(dir, id, now)

	nextOrd, off1, err := AppendRecord(p, 0, TypeSessionMeta, SessionMetaPayload{
		ID:        id,
		SessionID: id,
		Timestamp: now.Format(time.RFC3339Nano),
		Source:    "cli",
	})
	if err != nil {
		t.Fatalf("AppendRecord 1: %v", err)
	}
	if nextOrd != 1 || off1 <= 0 {
		t.Fatalf("unexpected nextOrd=%d off1=%d", nextOrd, off1)
	}

	_, off2, err := AppendRecord(p, nextOrd, TypeTurnContext, TurnContextPayload{
		TurnID:    "turn_1",
		UserInput: "hello",
		Model:     "gemini-2.5-flash",
		Timestamp: now.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("AppendRecord 2: %v", err)
	}

	// Simulate an interrupted/partial append without trailing newline.
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"timestamp":"2026-11-26","ordinal":2,"type":"event_msg"`)
	_ = f.Close()

	recs, tailOff, tailOrd, err := ReadFromOffset(p, 0, 0)
	if err != nil {
		t.Fatalf("ReadFromOffset: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("expected 2 complete records, got %d", len(recs))
	}
	if tailOff != off2 || tailOrd != 2 {
		t.Fatalf("tail mismatch: got (%d, %d), want (%d, 2)", tailOff, tailOrd, off2)
	}

	// Finish writing the partial line cleanly and confirm incremental tail picks up only record 2.
	f, err = os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`,"payload":{"event_type":"turn_completed"}}` + "\n")
	_ = f.Close()

	recs2, _, tailOrd2, err := ReadFromOffset(p, tailOff, tailOrd)
	if err != nil {
		t.Fatalf("ReadFromOffset 2: %v", err)
	}
	if len(recs2) != 1 || recs2[0].Type != TypeEventMsg || tailOrd2 != 3 {
		t.Fatalf("unexpected incremental tail: recs=%+v tailOrd2=%d", recs2, tailOrd2)
	}
}

func TestArchiveUnarchiveAndDiscover(t *testing.T) {
	root := t.TempDir()
	sessDir := filepath.Join(root, "sessions")
	archDir := filepath.Join(root, "archived_sessions")
	now := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	id := NewUUIDv7()
	p := NewRolloutPath(sessDir, id, now)
	if _, _, err := AppendRecord(p, 0, TypeSessionMeta, SessionMetaPayload{ID: id, Title: "fix bug"}); err != nil {
		t.Fatal(err)
	}

	archPath, err := ArchiveFile(sessDir, archDir, p)
	if err != nil {
		t.Fatalf("ArchiveFile: %v", err)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected original file removed, stat err=%v", err)
	}
	if _, err := os.Stat(archPath); err != nil {
		t.Fatalf("expected archived file to exist: %v", err)
	}

	archivedList, err := DiscoverRollouts(archDir, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(archivedList) != 1 || archivedList[0].SessionID != id || !archivedList[0].Archived {
		t.Fatalf("unexpected archived discovery: %+v", archivedList)
	}

	restoredPath, err := UnarchiveFile(sessDir, archDir, archPath)
	if err != nil {
		t.Fatalf("UnarchiveFile: %v", err)
	}
	if restoredPath != p {
		t.Fatalf("restoredPath=%q want %q", restoredPath, p)
	}
	activeList, err := DiscoverRollouts(sessDir, false)
	if err != nil || len(activeList) != 1 || activeList[0].Meta == nil || activeList[0].Meta.Title != "fix bug" {
		t.Fatalf("unexpected active discovery: %+v err=%v", activeList, err)
	}
}

func TestIndexAndAdvisoryLock(t *testing.T) {
	root := t.TempDir()
	idxPath := filepath.Join(root, "session_index.jsonl")
	t1 := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)

	if err := AppendIndex(idxPath, "id-1", "initial name", t1); err != nil {
		t.Fatal(err)
	}
	if err := AppendIndex(idxPath, "id-1", "renamed thread", t2); err != nil {
		t.Fatal(err)
	}
	if entry, ok, err := FindByNameInIndex(idxPath, "initial name"); err != nil || ok {
		t.Fatalf("expected overwritten name not to match, got %+v ok=%v err=%v", entry, ok, err)
	}
	entry, ok, err := FindByNameInIndex(idxPath, "renamed thread")
	if err != nil || !ok || entry.ID != "id-1" {
		t.Fatalf("expected renamed thread to match id-1, got %+v ok=%v err=%v", entry, ok, err)
	}

	locksDir := filepath.Join(root, "locks")
	l1, err := AcquireLock(locksDir, "id-1", time.Hour)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	if _, err := AcquireLock(locksDir, "id-1", time.Hour); !errors.Is(err, ErrSessionLocked) {
		t.Fatalf("expected ErrSessionLocked, got %v", err)
	}
	if err := l1.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l2, err := AcquireLock(locksDir, "id-1", time.Hour)
	if err != nil {
		t.Fatalf("AcquireLock after release: %v", err)
	}
	var payload lockFilePayload
	b, _ := os.ReadFile(l2.path)
	_ = json.Unmarshal(b, &payload)
	if payload.PID == 0 {
		t.Fatalf("expected PID in lock payload: %s", string(b))
	}
	_ = l2.Release()
}

func TestLockReleaseDoesNotDeleteReplacedStaleLock(t *testing.T) {
	locksDir := t.TempDir()
	l1, err := AcquireLock(locksDir, "sess-stale", time.Hour)
	if err != nil {
		t.Fatalf("AcquireLock l1: %v", err)
	}
	lockPath := l1.path

	// Age l1's lock file so l2 treats it as stale and replaces it.
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(lockPath, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	l2, err := AcquireLock(locksDir, "sess-stale", time.Minute)
	if err != nil {
		t.Fatalf("AcquireLock l2: %v", err)
	}

	// Releasing l1 must not remove l2's lock file.
	if err := l1.Release(); err != nil {
		t.Fatalf("l1.Release: %v", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("l2's lock file was unexpectedly removed: %v", err)
	}
	if _, err := AcquireLock(locksDir, "sess-stale", time.Hour); !errors.Is(err, ErrSessionLocked) {
		t.Fatalf("expected ErrSessionLocked while l2 still holds lock, got %v", err)
	}

	if err := l2.Release(); err != nil {
		t.Fatalf("l2.Release: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected lock file removed after l2.Release, got err=%v", err)
	}
}

func TestLockConcurrentReleaseRaceSafe(t *testing.T) {
	locksDir := t.TempDir()
	l, err := AcquireLock(locksDir, "sess-race", time.Hour)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := l.Release(); err != nil {
				t.Errorf("concurrent Release: %v", err)
			}
		}()
	}
	wg.Wait()
}

func TestSanitizeIDForFilename(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"../escape", "_-escape"},
		{"a:b*c?d", "a-b-c-d"},
		{"", "unknown"},
		{"   ", "unknown"},
		{".", "unknown"},
		{"a<b|c>d\"e", "a-b-c-d-e"},
		{"foo\r\nbar\x00baz", "foo--bar-baz"},
	}
	for _, tc := range cases {
		got := sanitizeIDForFilename(tc.in)
		if got != tc.want {
			t.Errorf("sanitizeIDForFilename(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if strings.Contains(got, "..") || strings.ContainsAny(got, `:/\<>|?*"`+"\r\n\x00") {
			t.Errorf("sanitizeIDForFilename(%q) left unsafe chars: %q", tc.in, got)
		}
	}
}

func TestReadIndexSkipsOversizedCorruptedLine(t *testing.T) {
	dir := t.TempDir()
	idxPath := filepath.Join(dir, "session_index.jsonl")

	before := `{"id":"id-before","thread_name":"first","updated_at":"2026-12-01T00:00:00Z"}` + "\n"
	oversized := `{"id":"id-huge","thread_name":"` + strings.Repeat("x", maxIndexLineBytes+4096) + `"}` + "\n"
	after := `{"id":"id-after","thread_name":"second","updated_at":"2026-12-02T00:00:00Z"}`

	if err := os.WriteFile(idxPath, []byte(before+oversized+after), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, latest, err := ReadIndex(idxPath)
	if err != nil {
		t.Fatalf("ReadIndex: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 valid entries around oversized line, got %d: %+v", len(entries), entries)
	}
	if latest["id-before"].ThreadName != "first" || latest["id-after"].ThreadName != "second" {
		t.Fatalf("unexpected latest map: %+v", latest)
	}
	if _, ok := latest["id-huge"]; ok {
		t.Fatalf("oversized entry should have been skipped")
	}
}
