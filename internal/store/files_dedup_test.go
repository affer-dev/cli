package store

import (
	"path/filepath"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func TestSnapshotContentAddressedDedupLegacyAndPruning(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "dedup.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := st.CreateSession(&schema.Session{ID: "sA", ProjectDir: "/p", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSession(&schema.Session{ID: "sB", ProjectDir: "/p", Model: "m"}); err != nil {
		t.Fatal(err)
	}

	shared := "package main\nfunc main() {}\n"
	onlyA := "session A exclusive file content\n"

	// Identical file content across two sessions + empty file content.
	snaps := []*schema.Snapshot{
		{ID: "sn-a1", SessionID: "sA", Path: "main.go", Content: shared, Version: "v1", TimeCreated: 1},
		{ID: "sn-a2", SessionID: "sA", Path: "only_a.go", Content: onlyA, Version: "v1", TimeCreated: 2},
		{ID: "sn-a3", SessionID: "sA", Path: "empty.txt", Content: "", Version: "v1", TimeCreated: 3},
		{ID: "sn-b1", SessionID: "sB", Path: "main.go", Content: shared, Version: "v1", TimeCreated: 4},
		{ID: "sn-b2", SessionID: "sB", Path: "empty.txt", Content: "", Version: "v1", TimeCreated: 5},
	}
	for _, sn := range snaps {
		if err := st.SnapshotInsert(sn); err != nil {
			t.Fatalf("SnapshotInsert %s: %v", sn.ID, err)
		}
	}

	// Only 3 distinct blobs: shared, onlyA, and empty "".
	var blobCount int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM file_blobs`).Scan(&blobCount); err != nil {
		t.Fatal(err)
	}
	if blobCount != 3 {
		t.Fatalf("file_blobs count = %d, want 3 (deduplicated)", blobCount)
	}

	// Both sessions read back identical content (including empty string "").
	gotA, err := st.SnapshotGet("sn-a1")
	if err != nil || gotA.Content != shared {
		t.Fatalf("SnapshotGet sn-a1 = (%+v, %v)", gotA, err)
	}
	gotB, err := st.SnapshotGet("sn-b1")
	if err != nil || gotB.Content != shared {
		t.Fatalf("SnapshotGet sn-b1 = (%+v, %v)", gotB, err)
	}
	gotEmpty, err := st.SnapshotGet("sn-b2")
	if err != nil || gotEmpty.Content != "" {
		t.Fatalf("SnapshotGet empty = (%+v, %v)", gotEmpty, err)
	}

	// Legacy row with content_hash IS NULL and inline content still reads back cleanly.
	if _, err := st.db.Exec(`INSERT INTO files(id, session_id, message_id, path, content, content_hash, version, time_created)
		VALUES('sn-legacy', 'sB', NULL, 'legacy.go', 'legacy inline content', NULL, 'v1', 6)`); err != nil {
		t.Fatal(err)
	}
	leg, err := st.SnapshotGet("sn-legacy")
	if err != nil || leg.Content != "legacy inline content" {
		t.Fatalf("legacy SnapshotGet = (%+v, %v)", leg, err)
	}
	latestLeg, count, maxVer, err := st.LatestSnapshotSummary("sB", "legacy.go")
	if err != nil || latestLeg == nil || latestLeg.Content != "legacy inline content" || count != 1 || maxVer != 1 {
		t.Fatalf("legacy LatestSnapshotSummary = (%+v, %d, %d, %v)", latestLeg, count, maxVer, err)
	}

	// Deleting session A prunes onlyA's blob while keeping shared and empty blobs referenced by sB.
	if err := st.DeleteSession("sA"); err != nil {
		t.Fatalf("DeleteSession sA: %v", err)
	}
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM file_blobs`).Scan(&blobCount); err != nil {
		t.Fatal(err)
	}
	if blobCount != 2 {
		t.Fatalf("file_blobs after DeleteSession(sA) = %d, want 2", blobCount)
	}
	gotBAfter, err := st.SnapshotGet("sn-b1")
	if err != nil || gotBAfter.Content != shared {
		t.Fatalf("sB shared snapshot damaged after deleting sA: (%+v, %v)", gotBAfter, err)
	}

	// Re-opening the migrated DB must be idempotent.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("re-open migrated DB failed: %v", err)
	}
	defer st2.Close()
	allB, err := st2.AllSessionSnapshots("sB")
	if err != nil || len(allB) != 3 {
		t.Fatalf("AllSessionSnapshots after reopen = (%d, %v), want 3", len(allB), err)
	}
}
