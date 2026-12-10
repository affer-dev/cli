package store

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

func seedQueueSession(t *testing.T, st *Store, sessID string) {
	t.Helper()
	now := time.Now().UnixMilli()
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		Title:       "queue-test",
		ProjectDir:  t.TempDir(),
		TimeCreated: now,
		TimeUpdated: now,
		RecencyAt:   now,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
}

func TestQueueSameMillisecondStrictFIFO(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-fifo"
	seedQueueSession(t, st, sessID)

	const count = 20
	wantPrompts := make([]string, 0, count)
	for i := 0; i < count; i++ {
		prompt := fmt.Sprintf("prompt-%02d", i)
		wantPrompts = append(wantPrompts, prompt)
		if _, err := st.EnqueueItem(sessID, prompt, "steer"); err != nil {
			t.Fatalf("EnqueueItem %d: %v", i, err)
		}
	}

	// Force identical created_at across all rows to guarantee tie-breaking is exercised
	// even on slower CI clocks.
	if _, err := st.db.Exec(`UPDATE queued_items SET created_at = 1700000000000 WHERE session_id = ?`, sessID); err != nil {
		t.Fatalf("normalize created_at: %v", err)
	}

	listed, err := st.ListQueue(sessID, "pending")
	if err != nil {
		t.Fatalf("ListQueue(pending): %v", err)
	}
	if len(listed) != count {
		t.Fatalf("ListQueue len = %d, want %d", len(listed), count)
	}
	for i, item := range listed {
		if item.Prompt != wantPrompts[i] {
			t.Fatalf("ListQueue[%d].Prompt = %q, want %q", i, item.Prompt, wantPrompts[i])
		}
	}

	allListed, err := st.ListQueue(sessID, "")
	if err != nil {
		t.Fatalf("ListQueue(all): %v", err)
	}
	if len(allListed) != count {
		t.Fatalf("ListQueue(all) len = %d, want %d", len(allListed), count)
	}
	for i, item := range allListed {
		if item.Prompt != wantPrompts[i] {
			t.Fatalf("ListQueue(all)[%d].Prompt = %q, want %q", i, item.Prompt, wantPrompts[i])
		}
	}

	for i, want := range wantPrompts {
		popped, err := st.PopQueuedItem(sessID)
		if err != nil {
			t.Fatalf("PopQueuedItem %d: %v", i, err)
		}
		if popped == nil {
			t.Fatalf("PopQueuedItem %d returned nil", i)
		}
		if popped.Prompt != want {
			t.Fatalf("PopQueuedItem %d prompt = %q, want %q", i, popped.Prompt, want)
		}
	}
	if extra, err := st.PopQueuedItem(sessID); err != nil || extra != nil {
		t.Fatalf("expected empty queue after draining, got (%+v, %v)", extra, err)
	}
}

func TestCancelQueuedItemNoOpDoesNotBumpRevision(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "queue-cancel.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-cancel"
	seedQueueSession(t, st, sessID)

	first, err := st.EnqueueItem(sessID, "first", "steer")
	if err != nil {
		t.Fatalf("EnqueueItem first: %v", err)
	}
	second, err := st.EnqueueItem(sessID, "second", "steer")
	if err != nil {
		t.Fatalf("EnqueueItem second: %v", err)
	}

	// Dispatch first item.
	popped, err := st.PopQueuedItem(sessID)
	if err != nil || popped == nil || popped.ID != first.ID {
		t.Fatalf("PopQueuedItem = (%+v, %v), want %s", popped, err, first.ID)
	}
	revBefore, err := st.QueueRevision(sessID)
	if err != nil {
		t.Fatalf("QueueRevision: %v", err)
	}

	// Cancelling an already-dispatched item must be a no-op and leave revision unchanged.
	if err := st.CancelQueuedItem(first.ID); err != nil {
		t.Fatalf("CancelQueuedItem(dispatched): %v", err)
	}
	revAfterDispatchedCancel, err := st.QueueRevision(sessID)
	if err != nil {
		t.Fatalf("QueueRevision: %v", err)
	}
	if revAfterDispatchedCancel != revBefore {
		t.Fatalf("revision bumped on dispatched cancel: got %d, want %d", revAfterDispatchedCancel, revBefore)
	}

	// Cancelling a pending item must bump revision once.
	if err := st.CancelQueuedItem(second.ID); err != nil {
		t.Fatalf("CancelQueuedItem(pending): %v", err)
	}
	revAfterPendingCancel, err := st.QueueRevision(sessID)
	if err != nil {
		t.Fatalf("QueueRevision: %v", err)
	}
	if revAfterPendingCancel != revBefore+1 {
		t.Fatalf("revision after pending cancel = %d, want %d", revAfterPendingCancel, revBefore+1)
	}

	// Cancelling the already-cancelled item again must NOT bump revision.
	if err := st.CancelQueuedItem(second.ID); err != nil {
		t.Fatalf("CancelQueuedItem(already cancelled): %v", err)
	}
	revAfterRepeatCancel, err := st.QueueRevision(sessID)
	if err != nil {
		t.Fatalf("QueueRevision: %v", err)
	}
	if revAfterRepeatCancel != revAfterPendingCancel {
		t.Fatalf("revision bumped on repeat cancel: got %d, want %d", revAfterRepeatCancel, revAfterPendingCancel)
	}
}

func TestMarkQueuedDoneOnlyTransitionsDispatched(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "queue-done.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-done"
	seedQueueSession(t, st, sessID)

	dispatchedItem, err := st.EnqueueItem(sessID, "dispatch-me", "steer")
	if err != nil {
		t.Fatal(err)
	}
	cancelledItem, err := st.EnqueueItem(sessID, "cancel-me", "steer")
	if err != nil {
		t.Fatal(err)
	}
	pendingItem, err := st.EnqueueItem(sessID, "stay-pending", "steer")
	if err != nil {
		t.Fatal(err)
	}

	popped, err := st.PopQueuedItem(sessID)
	if err != nil || popped == nil || popped.ID != dispatchedItem.ID {
		t.Fatalf("PopQueuedItem = (%+v, %v), want %s", popped, err, dispatchedItem.ID)
	}
	if err := st.CancelQueuedItem(cancelledItem.ID); err != nil {
		t.Fatal(err)
	}

	// MarkQueuedDone on cancelled and pending must leave their statuses untouched.
	if err := st.MarkQueuedDone(cancelledItem.ID); err != nil {
		t.Fatalf("MarkQueuedDone(cancelled): %v", err)
	}
	if err := st.MarkQueuedDone(pendingItem.ID); err != nil {
		t.Fatalf("MarkQueuedDone(pending): %v", err)
	}
	// MarkQueuedDone on dispatched must transition it to done.
	if err := st.MarkQueuedDone(dispatchedItem.ID); err != nil {
		t.Fatalf("MarkQueuedDone(dispatched): %v", err)
	}

	items, err := st.ListQueue(sessID, "")
	if err != nil {
		t.Fatal(err)
	}
	statuses := make(map[string]string, len(items))
	for _, it := range items {
		statuses[it.ID] = it.Status
	}
	if statuses[dispatchedItem.ID] != "done" {
		t.Fatalf("dispatchedItem status = %q, want done", statuses[dispatchedItem.ID])
	}
	if statuses[cancelledItem.ID] != "cancelled" {
		t.Fatalf("cancelledItem status = %q, want cancelled", statuses[cancelledItem.ID])
	}
	if statuses[pendingItem.ID] != "pending" {
		t.Fatalf("pendingItem status = %q, want pending", statuses[pendingItem.ID])
	}
}

func TestQueueConcurrentEnqueuePopCancelListRaceSafe(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "queue-race.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-race"
	seedQueueSession(t, st, sessID)

	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		cancelIDs []string
	)

	// Enqueue workers
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				item, err := st.EnqueueItem(sessID, fmt.Sprintf("w%d-%d", worker, i), "steer")
				if err != nil {
					t.Errorf("EnqueueItem: %v", err)
					return
				}
				if i%3 == 0 {
					mu.Lock()
					cancelIDs = append(cancelIDs, item.ID)
					mu.Unlock()
				}
			}
		}(w)
	}

	// Pop + done workers
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				it, err := st.PopQueuedItem(sessID)
				if err != nil {
					t.Errorf("PopQueuedItem: %v", err)
					return
				}
				if it != nil {
					if err := st.MarkQueuedDone(it.ID); err != nil {
						t.Errorf("MarkQueuedDone: %v", err)
						return
					}
				}
			}
		}()
	}

	// Cancel + list workers
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			mu.Lock()
			var id string
			if len(cancelIDs) > 0 {
				id = cancelIDs[len(cancelIDs)-1]
				cancelIDs = cancelIDs[:len(cancelIDs)-1]
			}
			mu.Unlock()
			if id != "" {
				if err := st.CancelQueuedItem(id); err != nil {
					t.Errorf("CancelQueuedItem: %v", err)
					return
				}
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			if _, err := st.ListQueue(sessID, ""); err != nil {
				t.Errorf("ListQueue: %v", err)
				return
			}
			if _, err := st.QueueRevision(sessID); err != nil {
				t.Errorf("QueueRevision: %v", err)
				return
			}
		}
	}()

	wg.Wait()
}
