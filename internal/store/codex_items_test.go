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

func seedEphemeralSession(t *testing.T, st *Store, sessID string) {
	t.Helper()
	now := time.Now().UnixMilli()
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		Title:       "ephemeral-items",
		ProjectDir:  t.TempDir(),
		TimeCreated: now,
		TimeUpdated: now,
		RecencyAt:   now,
		Ephemeral:   true,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
}

func TestUpsertSessionItemDirectPreservesOrdinalOnConflict(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "items-upsert.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-eph-upsert"
	seedEphemeralSession(t, st, sessID)

	now := time.Now().UnixMilli()
	st.upsertSessionItemDirect(sessID, rollout.ResponseItemPayload{
		TurnID:   "turn-1",
		ItemID:   "item-1",
		Role:     "assistant",
		ItemType: "tool_result",
		Content:  "initial content",
		Output:   "initial output",
		IsError:  false,
	}, now)
	st.upsertSessionItemDirect(sessID, rollout.ResponseItemPayload{
		TurnID:   "turn-1",
		ItemID:   "item-2",
		Role:     "assistant",
		ItemType: "message",
		Content:  "second item",
	}, now+1)

	// Re-upsert item-1 with updated content/output/is_error; ordinal must stay 1.
	st.upsertSessionItemDirect(sessID, rollout.ResponseItemPayload{
		TurnID:   "turn-1",
		ItemID:   "item-1",
		Role:     "assistant",
		ItemType: "tool_result",
		Content:  "updated content",
		Output:   "updated output",
		IsError:  true,
	}, now+2)

	page, err := st.ListItems(sessID, "turn-1", 10, 0)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("len(items) = %d, want 2", len(page.Items))
	}
	first := page.Items[0]
	if first.ItemID != "item-1" || first.Ordinal != 1 {
		t.Fatalf("first item = (%s, ord=%d), want (item-1, ord=1)", first.ItemID, first.Ordinal)
	}
	if first.Content != "updated content" || first.Output != "updated output" || !first.IsError {
		t.Fatalf("updated fields mismatch: %+v", first)
	}
	second := page.Items[1]
	if second.ItemID != "item-2" || second.Ordinal != 2 {
		t.Fatalf("second item = (%s, ord=%d), want (item-2, ord=2)", second.ItemID, second.Ordinal)
	}
}

func TestUpsertSessionItemDirectConcurrentDistinctMonotonicOrdinals(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "items-race.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-eph-race"
	seedEphemeralSession(t, st, sessID)

	const total = 24
	now := time.Now().UnixMilli()
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			st.upsertSessionItemDirect(sessID, rollout.ResponseItemPayload{
				TurnID:   "turn-race",
				ItemID:   fmt.Sprintf("item-%02d", idx),
				Role:     "user",
				ItemType: "message",
				Content:  fmt.Sprintf("msg %d", idx),
			}, now+int64(idx))
		}(i)
	}
	wg.Wait()

	page, err := st.ListItems(sessID, "turn-race", total+10, 0)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if len(page.Items) != total {
		t.Fatalf("len(items) = %d, want %d", len(page.Items), total)
	}
	for i, it := range page.Items {
		wantOrd := int64(i + 1)
		if it.Ordinal != wantOrd {
			t.Fatalf("item[%d] (%s) ordinal = %d, want %d", i, it.ItemID, it.Ordinal, wantOrd)
		}
	}
}
