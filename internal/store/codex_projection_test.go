package store

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

func TestProjectionMessagesTruncatedDeletesAfterCutoffAtomically(t *testing.T) {
	dataDir := t.TempDir()
	st, err := Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-proj-trunc"
	now := time.Now().UnixMilli()
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		Title:       "truncate-test",
		ProjectDir:  t.TempDir(),
		TimeCreated: now,
		TimeUpdated: now,
		RecencyAt:   now,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	for i, msgID := range []string{"m1", "m2", "m3"} {
		if err := st.AppendMessage(&schema.Message{
			ID:        msgID,
			SessionID: sessID,
			Role:      schema.RoleUser,
			Parts: []schema.Part{
				{ID: "p-" + msgID, Type: schema.PartText, Text: fmt.Sprintf("msg %d", i+1)},
			},
			TimeCreated: now + int64(i+1),
		}); err != nil {
			t.Fatalf("AppendMessage %s: %v", msgID, err)
		}
	}

	if err := st.appendRolloutAndProject(sessID, rollout.TypeEventMsg, rollout.EventMsgPayload{
		EventType: "messages_truncated",
		Data:      map[string]any{"cutoff_message_id": "m1"},
	}); err != nil {
		t.Fatalf("appendRolloutAndProject(messages_truncated): %v", err)
	}

	msgs, err := st.History(sessID, true)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(msgs) != 1 || msgs[0].ID != "m1" {
		t.Fatalf("History after truncation = %+v, want only m1", msgs)
	}

	var partCount, itemCount int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM parts WHERE session_id = ?`, sessID).Scan(&partCount); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM session_items WHERE session_id = ?`, sessID).Scan(&itemCount); err != nil {
		t.Fatal(err)
	}
	if partCount != 1 || itemCount != 1 {
		t.Fatalf("after truncation: parts=%d items=%d, want 1 and 1", partCount, itemCount)
	}
}

func TestAppendRolloutAndProjectReconcilesExternalRecordsWithoutOrdinalCollision(t *testing.T) {
	dataDir := t.TempDir()
	st, err := Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-proj-reconcile"
	now := time.Now().UnixMilli()
	sess, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		Title:       "reconcile-test",
		ProjectDir:  t.TempDir(),
		TimeCreated: now,
		TimeUpdated: now,
		RecencyAt:   now,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if sess.RolloutPath == "" {
		t.Fatal("expected non-empty RolloutPath")
	}

	// Seed one record through Store so projection state is initialized.
	if err := st.appendRolloutAndProject(sessID, rollout.TypeResponseItem, rollout.ResponseItemPayload{
		ItemID:   "item-0",
		Role:     "user",
		ItemType: "message",
		Content:  "seed",
	}); err != nil {
		t.Fatalf("seed appendRolloutAndProject: %v", err)
	}

	psBefore, err := st.GetProjectionState(sessID)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate an external process appending 2 records directly to the JSONL rollout file.
	ord := psBefore.NextRolloutOrdinal
	for i := 1; i <= 2; i++ {
		_, nextOrd, _, err := rollout.AppendRecordDetail(sess.RolloutPath, ord, rollout.TypeResponseItem, rollout.ResponseItemPayload{
			ItemID:   fmt.Sprintf("ext-%d", i),
			Role:     "user",
			ItemType: "message",
			Content:  fmt.Sprintf("external %d", i),
		})
		if err != nil {
			t.Fatalf("external AppendRecordDetail %d: %v", i, err)
		}
		ord = nextOrd
	}

	// Concurrently append additional records through Store under -race.
	const concurrentWrites = 12
	var wg sync.WaitGroup
	for i := 0; i < concurrentWrites; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if err := st.appendRolloutAndProject(sessID, rollout.TypeResponseItem, rollout.ResponseItemPayload{
				ItemID:   fmt.Sprintf("conc-%02d", idx),
				Role:     "user",
				ItemType: "message",
				Content:  fmt.Sprintf("concurrent %d", idx),
			}); err != nil {
				t.Errorf("concurrent appendRolloutAndProject(%d): %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	// Verify all rollout records have strictly increasing, unique ordinals.
	recs, _, _, err := rollout.ReadFromOffset(sess.RolloutPath, 0, 0)
	if err != nil {
		t.Fatalf("ReadFromOffset: %v", err)
	}
	seenOrd := make(map[int64]bool, len(recs))
	var prev int64 = -1
	for _, r := range recs {
		if seenOrd[r.Ordinal] {
			t.Fatalf("duplicate rollout ordinal %d", r.Ordinal)
		}
		if r.Ordinal <= prev {
			t.Fatalf("non-monotonic rollout ordinal %d after %d", r.Ordinal, prev)
		}
		seenOrd[r.Ordinal] = true
		prev = r.Ordinal
	}

	// Verify external + concurrent items are all projected.
	page, err := st.ListItems(sessID, "", 100, 0)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	wantItems := 1 + 2 + concurrentWrites
	if int(page.Total) != wantItems {
		t.Fatalf("projected items = %d, want %d", page.Total, wantItems)
	}
}
