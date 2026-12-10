package store

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

func seedTurnedSession(t *testing.T, st *Store, sessID string) {
	t.Helper()
	now := time.Now().Add(-time.Minute).UnixMilli()
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		Title:       "original",
		ProjectDir:  t.TempDir(),
		TimeCreated: now,
		TimeUpdated: now,
		RecencyAt:   now,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// Clear session_id column directly to test rootID fallback when src.SessionID == "".
	if _, err := st.db.Exec(`UPDATE sessions SET session_id = '' WHERE id = ?`, sessID); err != nil {
		t.Fatalf("clear session_id: %v", err)
	}

	turns := []struct {
		turnID string
		ord    int64
		msgID  string
		text   string
	}{
		{"turn-1", 1, "msg-1", "first message"},
		{"turn-2", 2, "msg-2", "second message"},
		{"turn-3", 3, "msg-3", "third message"},
	}
	for _, tr := range turns {
		if _, err := st.db.Exec(
			`INSERT INTO session_turns (session_id, turn_id, ordinal, status, started_at, ended_at) VALUES (?, ?, ?, 'completed', ?, 0)`,
			sessID, tr.turnID, tr.ord, now+tr.ord,
		); err != nil {
			t.Fatalf("insert turn %s: %v", tr.turnID, err)
		}
		if err := st.AppendMessage(&schema.Message{
			ID:        tr.msgID,
			SessionID: sessID,
			Role:      "user",
			Parts: []schema.Part{
				{ID: "p-" + tr.msgID, Type: schema.PartText, Text: tr.text},
			},
			TimeCreated: now + tr.ord,
		}); err != nil {
			t.Fatalf("AppendMessage %s: %v", tr.msgID, err)
		}
		if _, err := st.db.Exec(
			`INSERT INTO session_items (session_id, turn_id, item_id, message_id, role, item_type, ordinal, created_at) VALUES (?, ?, ?, ?, 'user', 'message', ?, ?)`,
			sessID, tr.turnID, "item-"+tr.turnID, tr.msgID, tr.ord, now+tr.ord,
		); err != nil {
			t.Fatalf("insert item %s: %v", tr.turnID, err)
		}
	}
}

func TestRevertSessionUpdatesTimestampsAndMissingTurnNoOp(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	seedTurnedSession(t, st, "sess-rev")
	// Force old timestamps so we can assert RevertSession advances them.
	oldTS := int64(1000)
	if _, err := st.db.Exec(`UPDATE sessions SET time_updated = ?, recency_at = ? WHERE id = ?`, oldTS, oldTS, "sess-rev"); err != nil {
		t.Fatal(err)
	}

	if _, err := st.RevertSession("sess-rev", "missing-turn"); err == nil {
		t.Fatal("expected error for missing turn")
	}
	before, err := st.GetSession("sess-rev")
	if err != nil {
		t.Fatal(err)
	}
	if before.TimeUpdated != oldTS || before.RecencyAt != oldTS {
		t.Fatalf("failed revert should not update timestamps: %+v", before)
	}

	removed, err := st.RevertSession("sess-rev", "turn-2")
	if err != nil {
		t.Fatalf("RevertSession: %v", err)
	}
	if removed != 2 {
		t.Fatalf("removed turns = %d, want 2", removed)
	}
	after, err := st.GetSession("sess-rev")
	if err != nil {
		t.Fatal(err)
	}
	if after.TimeUpdated <= oldTS || after.RecencyAt <= oldTS {
		t.Fatalf("expected time_updated and recency_at updated (> %d), got updated=%d recency=%d", oldTS, after.TimeUpdated, after.RecencyAt)
	}
	msgs, err := st.History("sess-rev", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].ID != "msg-1" {
		t.Fatalf("expected only msg-1 remaining after revert, got %+v", msgs)
	}
}

func TestForkSessionAtAtomicAndRootIDFallback(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	seedTurnedSession(t, st, "sess-src")

	// Fork strictly before turn-3: copies msg-1 and msg-2, sets rootID fallback to sess-src.
	forked, err := st.ForkSessionAt("sess-src", "sess-fork-1", "turn-3", "custom fork")
	if err != nil {
		t.Fatalf("ForkSessionAt: %v", err)
	}
	if forked.SessionID != "sess-src" {
		t.Fatalf("forked.SessionID = %q, want %q", forked.SessionID, "sess-src")
	}
	if forked.ForkedFromID != "sess-src" || forked.Title != "custom fork" {
		t.Fatalf("unexpected forked metadata: %+v", forked)
	}
	msgs, err := st.History("sess-fork-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 copied messages strictly before turn-3, got %d", len(msgs))
	}

	// Duplicate newID must fail cleanly without corrupting existing fork or adding duplicate messages.
	if _, err := st.ForkSessionAt("sess-src", "sess-fork-1", "turn-2", ""); err == nil {
		t.Fatal("expected error for duplicate newID")
	}
	msgsAfterDup, _ := st.History("sess-fork-1", true)
	if len(msgsAfterDup) != 2 {
		t.Fatalf("duplicate fork altered existing fork messages: got %d", len(msgsAfterDup))
	}

	// Missing cutoff turn must fail cleanly with zero orphaned session/message/part rows.
	if _, err := st.ForkSessionAt("sess-src", "sess-orphan", "no-such-turn", ""); err == nil {
		t.Fatal("expected error for missing cutoff turn")
	}
	if _, err := st.GetSession("sess-orphan"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for rolled-back fork, got %v", err)
	}
	var msgCount, partCount int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id = 'sess-orphan'`).Scan(&msgCount)
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM parts WHERE session_id = 'sess-orphan'`).Scan(&partCount)
	if msgCount != 0 || partCount != 0 {
		t.Fatalf("orphaned rows left behind: messages=%d parts=%d", msgCount, partCount)
	}
}

func TestForkSessionAtAndRevertConcurrentRaceSafe(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	seedTurnedSession(t, st, "sess-conc")

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = st.ForkSessionAt("sess-conc", "", "turn-3", "")
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = st.RevertSession("sess-conc", "turn-3")
	}()
	wg.Wait()
}
