package store

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

func TestLedgerCrashWindowPartialWriteAndReopen(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "state.db")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(&schema.Session{
		ID:          "crash-sess",
		Title:       "initial",
		ProjectDir:  dataDir,
		TimeCreated: 100,
		TimeUpdated: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sess.RolloutPath == "" {
		t.Fatal("expected durable RolloutPath")
	}

	if err := st.AppendMessage(&schema.Message{
		ID: "m1", SessionID: sess.ID, Role: schema.RoleUser, TimeCreated: 101,
		Parts: []schema.Part{{ID: "p1", Type: schema.PartText, Text: "first message", Time: 101}},
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate crash window #1: a complete ledger record reached the rollout JSONL
	// before SQLite committed, followed by crash window #2: a torn trailing line.
	proj, err := st.GetProjectionState(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := rollout.AppendRecordDetail(sess.RolloutPath, proj.NextRolloutOrdinal, rollout.TypeResponseItem, rollout.ResponseItemPayload{
		MessageID: "m2",
		ItemID:    "p2",
		Role:      string(schema.RoleAssistant),
		ItemType:  "message",
		Content:   "recovered after crash",
	}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(sess.RolloutPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"response_item","payload":{"item_id":"torn-partial`)
	_ = f.Close()
	_ = st.Close()

	// Reopen and reconcile.
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	if _, err := st2.ReconcileSession(sess.ID); err != nil {
		t.Fatalf("ReconcileSession after crash failed: %v", err)
	}
	hist, err := st2.History(sess.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 2 || hist[1].ID != "m2" || len(hist[1].Parts) != 1 || hist[1].Parts[0].Text != "recovered after crash" {
		t.Fatalf("crash-window message m2 not recovered cleanly into History: %+v", hist)
	}
	items, err := st2.ListItems(sess.ID, "", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(items.Items) < 2 {
		t.Fatalf("expected >= 2 projected items after reconcile, got %d", len(items.Items))
	}
}

func TestLedgerRoundTripExistingFixtureSession(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "state.db")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(&schema.Session{
		ID:          "fixture-sess",
		Title:       "old title",
		ProjectDir:  dataDir,
		TimeCreated: 200,
		TimeUpdated: 200,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetTitle(sess.ID, "renamed fixture", 205); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(&schema.Message{
		ID: "fm1", SessionID: sess.ID, Role: schema.RoleUser, TimeCreated: 210,
		Parts: []schema.Part{
			{ID: "fp1", Type: schema.PartText, Text: "hello", Time: 210},
			{ID: "fp2", Type: schema.PartContext, Text: "[runtime ctx]", Time: 210},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(&schema.Message{
		ID: "fm2", SessionID: sess.ID, Role: schema.RoleAssistant, TimeCreated: 220,
		Parts: []schema.Part{
			{ID: "fp3", Type: schema.PartToolCall, CallID: "call-1", Tool: "read", Args: map[string]any{"path": "a.go"}, Time: 220},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Repair trailing tool call must also land in the unified ledger.
	if err := st.RepairTrailingToolCalls(sess.ID, 230); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// Backfill from the existing rollout JSONL into a fresh database and verify full parity.
	freshDB := filepath.Join(dataDir, "fresh.db")
	stFresh, err := Open(freshDB)
	if err != nil {
		t.Fatal(err)
	}
	defer stFresh.Close()

	if _, err := stFresh.BackfillFromRollouts(); err != nil {
		t.Fatalf("BackfillFromRollouts: %v", err)
	}
	gotSess, err := stFresh.GetSession(sess.ID)
	if err != nil {
		t.Fatalf("GetSession after backfill: %v", err)
	}
	if gotSess.Title != "renamed fixture" {
		t.Fatalf("title lost on rollout replay: got %q, want %q", gotSess.Title, "renamed fixture")
	}
	hist, err := stFresh.History(sess.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 3 {
		t.Fatalf("expected 3 messages (user + assistant tool_call + repair tool_result), got %d", len(hist))
	}
	if len(hist[0].Parts) != 2 || hist[0].Parts[1].Type != schema.PartContext {
		t.Fatalf("PartContext was not preserved on rollout rebuild: %+v", hist[0].Parts)
	}
	if hist[2].Role != schema.RoleUser || len(hist[2].Parts) != 1 || hist[2].Parts[0].Type != schema.PartToolResult {
		t.Fatalf("RepairTrailingToolCalls message missing from rollout ledger: %+v", hist[2])
	}
}

func TestLedgerConcurrentAppendsAndCheckpointing(t *testing.T) {
	dataDir := t.TempDir()
	st, err := Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sess, err := st.CreateSession(&schema.Session{
		ID:          "conc-sess",
		Title:       "concurrent",
		ProjectDir:  dataDir,
		TimeCreated: 1,
		TimeUpdated: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	const n = 20
	var wg sync.WaitGroup
	errCh := make(chan error, n*2)

	for i := 0; i < n; i++ {
		i := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			msg := &schema.Message{
				ID:          fmt.Sprintf("cm-%02d", i),
				SessionID:   sess.ID,
				Role:        schema.RoleUser,
				TimeCreated: int64(100 + i),
				Parts:       []schema.Part{{ID: fmt.Sprintf("cp-%02d", i), Type: schema.PartText, Text: fmt.Sprintf("msg %d", i), Time: int64(100 + i)}},
			}
			if err := st.AppendMessage(msg); err != nil {
				errCh <- err
			}
		}()
		go func() {
			defer wg.Done()
			snap := &schema.Snapshot{
				ID:          fmt.Sprintf("snap-%02d", i),
				SessionID:   sess.ID,
				MessageID:   fmt.Sprintf("cm-%02d", i),
				Path:        "a.go",
				Content:     fmt.Sprintf("v%d", i),
				Version:     fmt.Sprintf("v%d", i),
				TimeCreated: int64(100 + i),
			}
			if err := st.SnapshotInsert(snap); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent ledger/checkpoint error: %v", err)
	}

	hist, err := st.History(sess.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != n {
		t.Fatalf("expected %d messages, got %d", n, len(hist))
	}
	snaps, err := st.AllSessionSnapshots(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != n {
		t.Fatalf("expected %d snapshots, got %d", n, len(snaps))
	}
	items, err := st.ListItems(sess.ID, "", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(items.Items) != n {
		t.Fatalf("expected %d projected session items, got %d", n, len(items.Items))
	}
}
