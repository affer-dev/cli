package rollout

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReadSessionMetaStreamingAndLongLines(t *testing.T) {
	dir := t.TempDir()
	path := NewRolloutPath(dir, "sess-stream", time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC))

	// Write a >100 KiB non-meta line BEFORE session_meta so bufio.Scanner's 64 KiB
	// default limit would have failed, then session_meta, then a 3 MiB trailing payload.
	bigText := strings.Repeat("x", 128*1024)
	if _, _, err := AppendRecord(path, 0, TypeResponseItem, ResponseItemPayload{
		ItemID:   "pre",
		ItemType: "message",
		Content:  bigText,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AppendRecord(path, 1, TypeSessionMeta, SessionMetaPayload{
		ID:        "sess-stream",
		Title:     "Streaming Meta",
		Timestamp: "2026-12-09T10:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	hugeTail := strings.Repeat("y", 3*1024*1024)
	if _, _, err := AppendRecord(path, 2, TypeResponseItem, ResponseItemPayload{
		ItemID:   "post",
		ItemType: "message",
		Content:  hugeTail,
	}); err != nil {
		t.Fatal(err)
	}

	found, err := DiscoverRollouts(dir, false)
	if err != nil {
		t.Fatalf("DiscoverRollouts: %v", err)
	}
	if len(found) != 1 {
		t.Fatalf("found %d rollouts, want 1", len(found))
	}
	if found[0].Meta == nil || found[0].Meta.Title != "Streaming Meta" || found[0].SessionID != "sess-stream" {
		t.Fatalf("unexpected meta: %+v", found[0])
	}
}

func TestFindByNameInIndexRFC3339NanoOrdering(t *testing.T) {
	dir := t.TempDir()
	idx := filepath.Join(dir, "session_index.jsonl")

	tExact := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)          // "2026-12-09T10:00:00Z" ('Z' > '.' in ASCII!)
	tFrac := time.Date(2026, 12, 9, 10, 0, 0, 500_000_000, time.UTC) // "2026-12-09T10:00:00.5Z"
	tExact2 := time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC)
	tFrac2 := time.Date(2026, 12, 9, 11, 0, 0, 250_000_000, time.UTC)

	if err := AppendIndex(idx, "sess-older", "Deploy Fix", tExact); err != nil {
		t.Fatal(err)
	}
	if err := AppendIndex(idx, "sess-newer", "Deploy Fix", tFrac); err != nil {
		t.Fatal(err)
	}
	if err := AppendIndex(idx, "sess-fold-older", "Release Notes", tExact2); err != nil {
		t.Fatal(err)
	}
	if err := AppendIndex(idx, "sess-fold-newer", "Release Notes", tFrac2); err != nil {
		t.Fatal(err)
	}

	got, ok, err := FindByNameInIndex(idx, "Deploy Fix")
	if err != nil || !ok {
		t.Fatalf("FindByNameInIndex exact: ok=%v err=%v", ok, err)
	}
	if got.ID != "sess-newer" {
		t.Fatalf("exact match ID = %q (UpdatedAt=%q), want sess-newer", got.ID, got.UpdatedAt)
	}

	gotFold, ok, err := FindByNameInIndex(idx, "release notes")
	if err != nil || !ok {
		t.Fatalf("FindByNameInIndex fold: ok=%v err=%v", ok, err)
	}
	if gotFold.ID != "sess-fold-newer" {
		t.Fatalf("fold match ID = %q (UpdatedAt=%q), want sess-fold-newer", gotFold.ID, gotFold.UpdatedAt)
	}
}

func TestMoveRolloutFileConcurrentNoDeadlock(t *testing.T) {
	base := t.TempDir()
	activeDir := filepath.Join(base, "sessions")
	archiveDir := filepath.Join(base, "archived")
	ts := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	activePath := NewRolloutPath(activeDir, "sess-race", ts)
	archivedPath := NewRolloutPath(archiveDir, "sess-race", ts)

	if _, _, err := AppendRecord(activePath, 0, TypeSessionMeta, SessionMetaPayload{
		ID:        "sess-race",
		Timestamp: ts.Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = ArchiveFile(activeDir, archiveDir, activePath)
		}()
		go func() {
			defer wg.Done()
			_, _ = UnarchiveFile(activeDir, archiveDir, archivedPath)
		}()
	}
	wg.Wait()

	// File must exist cleanly in at least one of the two locations.
	_, errA := os.Stat(activePath)
	_, errB := os.Stat(archivedPath)
	if errA != nil && errB != nil {
		t.Fatalf("rollout file vanished after concurrent moves: active=%v archived=%v", errA, errB)
	}
}

func TestCopyFileAtomic(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.jsonl")
	dst := filepath.Join(dir, "dst.jsonl")
	want := "line1\nline2\n"
	if err := os.WriteFile(src, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(src, dst); err != nil {
		t.Fatalf("copyFile: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("dst content = %q, want %q", string(got), want)
	}
	// Ensure no stray temp files were left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 files in dir, got %d", len(entries))
	}
}

func TestAcquireLockConcurrentStaleReplacement(t *testing.T) {
	locksDir := t.TempDir()
	p := filepath.Join(locksDir, "sess-stale.lock")
	if err := os.WriteFile(p, []byte(`{"pid":999999}`), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(p, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	const workers = 12
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners []*Lock
	)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			l, err := AcquireLock(locksDir, "sess-stale", time.Minute)
			if err == nil {
				mu.Lock()
				winners = append(winners, l)
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()

	if len(winners) != 1 {
		t.Fatalf("got %d lock winners, want exactly 1", len(winners))
	}
	if err := winners[0].Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

func BenchmarkDiscoverRollouts(b *testing.B) {
	dir := b.TempDir()
	payload := strings.Repeat("a", 16*1024)
	baseTime := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("bench-sess-%02d", i)
		p := NewRolloutPath(dir, id, baseTime.Add(time.Duration(i)*time.Second))
		if _, _, err := AppendRecord(p, 0, TypeSessionMeta, SessionMetaPayload{
			ID:        id,
			Title:     "Bench " + id,
			Timestamp: baseTime.Format(time.RFC3339Nano),
		}); err != nil {
			b.Fatal(err)
		}
		for j := 1; j <= 32; j++ {
			if _, _, err := AppendRecord(p, int64(j), TypeResponseItem, ResponseItemPayload{
				ItemID:   fmt.Sprintf("item-%d", j),
				ItemType: "message",
				Content:  payload,
			}); err != nil {
				b.Fatal(err)
			}
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		found, err := DiscoverRollouts(dir, false)
		if err != nil {
			b.Fatal(err)
		}
		if len(found) != 20 {
			b.Fatalf("len(found) = %d, want 20", len(found))
		}
	}
}
