package checkpoint

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckpointRewindBothPrunesStaleFutureSnapshots(t *testing.T) {
	st, root := setup(t)
	p := filepath.Join(root, "work.txt")
	if err := os.WriteFile(p, []byte("v0"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Turn 1: m1 edits v0 -> v1.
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

	// Turn 2: m2 edits v1 -> v2.
	appendMsg(t, st, "m2")
	if _, err := SnapshotBefore(st, "s1", "m2", p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SnapshotAfter(st, "s1", "m2", p); err != nil {
		t.Fatal(err)
	}

	// RewindBoth to m1: file returns to v1, m2 is removed, AND m2's future snapshots are pruned.
	if err := Rewind(st, root, RewindBoth, "", "s1", "m1"); err != nil {
		t.Fatalf("RewindBoth to m1 failed: %v", err)
	}
	got, ok := readFile(t, p)
	if !ok || got != "v1" {
		t.Fatalf("after RewindBoth, file=%q (ok=%v), want v1", got, ok)
	}
	hist, err := st.History("s1", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 1 || hist[0].ID != "m1" {
		t.Fatalf("expected only m1 after RewindBoth, got %+v", hist)
	}
	snaps, err := st.AllSessionSnapshots("s1")
	if err != nil {
		t.Fatal(err)
	}
	for _, sn := range snaps {
		if sn.MessageID == "m2" {
			t.Fatalf("stale future snapshot from undone turn m2 survived RewindBoth: %+v", sn)
		}
	}
}
