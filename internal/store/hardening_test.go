package store

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestRepairTrailingToolCallsConcurrentSameAndDifferentNow(t *testing.T) {
	for _, distinctNow := range []bool{false, true} {
		name := "same_now"
		if distinctNow {
			name = "different_now"
		}
		t.Run(name, func(t *testing.T) {
			st := openTestStore(t)
			now := time.Now().UnixMilli()
			sessID := "sess-repair-" + name
			if _, err := st.CreateSession(&schema.Session{
				ID:          sessID,
				ProjectDir:  "/proj",
				TimeCreated: now,
				TimeUpdated: now,
			}); err != nil {
				t.Fatal(err)
			}
			if err := st.AppendMessage(&schema.Message{
				ID:          "m-asst",
				SessionID:   sessID,
				Role:        schema.RoleAssistant,
				TimeCreated: now,
				Parts: []schema.Part{{
					ID:     "p-call-1",
					Type:   schema.PartToolCall,
					CallID: "call-1",
					Tool:   "bash",
					Time:   now,
				}},
			}); err != nil {
				t.Fatal(err)
			}

			const workers = 12
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					ts := now + 100
					if distinctNow {
						ts = now + 100 + int64(idx)
					}
					if err := st.RepairTrailingToolCalls(sessID, ts); err != nil {
						t.Errorf("worker %d RepairTrailingToolCalls: %v", idx, err)
					}
				}(i)
			}
			close(start)
			wg.Wait()

			hist, err := st.History(sessID, true)
			if err != nil {
				t.Fatal(err)
			}
			repairCount := 0
			for _, m := range hist {
				if strings.HasPrefix(m.ID, "repair_") {
					repairCount++
				}
			}
			if repairCount != 1 {
				t.Fatalf("repair messages = %d, want exactly 1 (total msgs=%d)", repairCount, len(hist))
			}
		})
	}
}

func TestRepairTrailingToolCallsInterleavedWithAppendMessage(t *testing.T) {
	st := openTestStore(t)
	now := time.Now().UnixMilli()
	sessID := "sess-interleave"
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		ProjectDir:  "/proj",
		TimeCreated: now,
		TimeUpdated: now,
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			_ = st.AppendMessage(&schema.Message{
				ID:          fmt.Sprintf("asst-%d", idx),
				SessionID:   sessID,
				Role:        schema.RoleAssistant,
				TimeCreated: now + int64(idx),
				Parts: []schema.Part{{
					ID:     fmt.Sprintf("call-%d", idx),
					Type:   schema.PartToolCall,
					CallID: fmt.Sprintf("cid-%d", idx),
					Tool:   "read",
					Time:   now + int64(idx),
				}},
			})
		}(i)
		go func(idx int) {
			defer wg.Done()
			if err := st.RepairTrailingToolCalls(sessID, now+1000+int64(idx)); err != nil {
				t.Errorf("RepairTrailingToolCalls(%d): %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	// Final repair must succeed and leave history readable.
	if err := st.RepairTrailingToolCalls(sessID, now+5000); err != nil {
		t.Fatalf("final RepairTrailingToolCalls: %v", err)
	}
	if _, err := st.History(sessID, true); err != nil {
		t.Fatalf("History: %v", err)
	}
}

func TestSplitStatementsCommentsAndIdentifiers(t *testing.T) {
	script := `
-- leading; comment with 'quotes' and /* fake */
CREATE TABLE "ident;with;semi" (
	"col""with;quote" TEXT DEFAULT 'string;with;--comment and ''escaped'''
);
/* block; comment
   spanning lines; with "quotes" and -- dashes */
INSERT INTO "ident;with;semi" VALUES ('a;b');
SELECT/*inline;comment*/1;
`
	stmts := splitStatements(script)
	if len(stmts) != 3 {
		t.Fatalf("splitStatements returned %d statements, want 3:\n%#v", len(stmts), stmts)
	}
	if !strings.Contains(stmts[0], `"ident;with;semi"`) || !strings.Contains(stmts[0], `'string;with;--comment and ''escaped'''`) {
		t.Errorf("stmt[0] mangled: %q", stmts[0])
	}
	if !strings.Contains(stmts[1], `VALUES ('a;b')`) {
		t.Errorf("stmt[1] mangled: %q", stmts[1])
	}
	if stmts[2] != "SELECT 1" {
		t.Errorf("stmt[2] = %q, want %q", stmts[2], "SELECT 1")
	}
}

func TestAddUsageRecordConcurrentAndStickyPricingUnknown(t *testing.T) {
	// Nil safety on Close.
	var nilStore *Store
	if err := nilStore.Close(); err != nil {
		t.Fatalf("nil Store.Close: %v", err)
	}
	if err := (&Store{}).Close(); err != nil {
		t.Fatalf("zero Store.Close: %v", err)
	}

	st := openTestStore(t)
	now := time.Now().UnixMilli()
	sessID := "sess-usage"
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		ProjectDir:  "/proj",
		TimeCreated: now,
		TimeUpdated: now,
	}); err != nil {
		t.Fatal(err)
	}

	const n = 10
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			err := st.AddUsageRecord(sessID, schema.Usage{
				Input:          100,
				Output:         50,
				CacheRead:      25,
				Cost:           0.25,
				PricingUnknown: idx == 3,
			}, true)
			if err != nil {
				t.Errorf("AddUsageRecord(%d): %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	sess, err := st.GetSession(sessID)
	if err != nil {
		t.Fatal(err)
	}
	if sess.PromptTokens != 1000 || sess.CompletionTokens != 500 || sess.CacheReadTokens != 250 {
		t.Fatalf("tokens = (%d, %d, %d), want (1000, 500, 250)", sess.PromptTokens, sess.CompletionTokens, sess.CacheReadTokens)
	}
	if math.Abs(sess.Cost-2.50) > 1e-9 {
		t.Fatalf("cost = %v, want 2.50", sess.Cost)
	}
	if !sess.PricingUnknown {
		t.Fatalf("PricingUnknown = false, want sticky true")
	}
}

func TestDeleteSnapshotsFromAtomicEdgeCases(t *testing.T) {
	st := openTestStore(t)
	now := time.Now().UnixMilli()
	for _, id := range []string{"s-main", "s-other"} {
		if _, err := st.CreateSession(&schema.Session{
			ID:          id,
			ProjectDir:  "/proj",
			TimeCreated: now,
			TimeUpdated: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{"snap-1", "snap-2", "snap-3"} {
		if err := st.SnapshotInsert(&schema.Snapshot{
			ID:          id,
			SessionID:   "s-main",
			Path:        "a.go",
			Content:     fmt.Sprintf("v%d", i+1),
			Version:     fmt.Sprintf("%d", i+1),
			TimeCreated: now + int64(i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SnapshotInsert(&schema.Snapshot{
		ID:          "snap-other",
		SessionID:   "s-other",
		Path:        "a.go",
		Content:     "keep",
		Version:     "1",
		TimeCreated: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Nonexistent snapshot ID is a no-op.
	if err := st.DeleteSnapshotsFrom("s-main", "does-not-exist"); err != nil {
		t.Fatalf("DeleteSnapshotsFrom(missing): %v", err)
	}
	snaps, err := st.AllSessionSnapshots("s-main")
	if err != nil || len(snaps) != 3 {
		t.Fatalf("after missing cutoff: len=%d err=%v, want 3", len(snaps), err)
	}

	// Valid cutoff deletes snap-2 and snap-3, keeping snap-1.
	if err := st.DeleteSnapshotsFrom("s-main", "snap-2"); err != nil {
		t.Fatalf("DeleteSnapshotsFrom(snap-2): %v", err)
	}
	snaps, err = st.AllSessionSnapshots("s-main")
	if err != nil || len(snaps) != 1 || snaps[0].ID != "snap-1" {
		t.Fatalf("after snap-2 cutoff: snaps=%+v err=%v, want [snap-1]", snaps, err)
	}

	// Empty cutoff deletes all remaining snapshots for s-main only.
	if err := st.DeleteSnapshotsFrom("s-main", ""); err != nil {
		t.Fatalf("DeleteSnapshotsFrom(empty): %v", err)
	}
	snaps, err = st.AllSessionSnapshots("s-main")
	if err != nil || len(snaps) != 0 {
		t.Fatalf("after empty cutoff: len=%d err=%v, want 0", len(snaps), err)
	}
	otherSnaps, err := st.AllSessionSnapshots("s-other")
	if err != nil || len(otherSnaps) != 1 {
		t.Fatalf("other session snapshots affected: len=%d err=%v", len(otherSnaps), err)
	}
}
