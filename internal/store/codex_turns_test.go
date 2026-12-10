package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/schema"
)

func TestTrimPreviewUTF8Safe(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"cjk", strings.Repeat("日本語テスト", 20)},
		{"emoji", strings.Repeat("🚀✨👩‍💻", 30)},
		{"mixed-boundary", strings.Repeat("a", 155) + "éééé"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := trimPreview(tc.in)
			if !utf8.ValidString(got) {
				t.Fatalf("trimPreview produced invalid UTF-8: %q", got)
			}
			if !strings.HasSuffix(got, "...") {
				t.Fatalf("trimPreview(%s) = %q, want trailing ...", tc.name, got)
			}
			if len(got) > 160 {
				t.Fatalf("len(trimPreview(%s)) = %d, want <= 160", tc.name, len(got))
			}
		})
	}
}

func TestBeginTurnConcurrentDistinctMonotonicOrdinals(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "turns-race.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-turns-race"
	now := time.Now().UnixMilli()
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		Title:       "turns-race",
		ProjectDir:  t.TempDir(),
		TimeCreated: now,
		TimeUpdated: now,
		RecencyAt:   now,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	const total = 24
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if err := st.BeginTurnWithContext(sessID, TurnOptions{
				TurnID:    fmt.Sprintf("turn-%02d", idx),
				UserInput: fmt.Sprintf("input %d", idx),
				Model:     "m",
				Provider:  "p",
			}); err != nil {
				t.Errorf("BeginTurnWithContext(%d): %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	page, err := st.ListTurns(sessID, total+10, 0)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if len(page.Turns) != total {
		t.Fatalf("len(turns) = %d, want %d", len(page.Turns), total)
	}
	for i, tr := range page.Turns {
		wantOrd := int64(i + 1)
		if tr.Ordinal != wantOrd {
			t.Fatalf("turn[%d] (%s) ordinal = %d, want %d", i, tr.TurnID, tr.Ordinal, wantOrd)
		}
	}
}

func TestCompleteOlderTurnDoesNotClobberNewerAndFailedBeginLeavesNoStaleActiveTurn(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "turns-active.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-active"
	now := time.Now().UnixMilli()
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		Title:       "active-turn",
		ProjectDir:  t.TempDir(),
		TimeCreated: now,
		TimeUpdated: now,
		RecencyAt:   now,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	if err := st.BeginTurnWithContext(sessID, TurnOptions{TurnID: "turn-1", UserInput: "one"}); err != nil {
		t.Fatalf("BeginTurn turn-1: %v", err)
	}
	if err := st.BeginTurnWithContext(sessID, TurnOptions{TurnID: "turn-2", UserInput: "two"}); err != nil {
		t.Fatalf("BeginTurn turn-2: %v", err)
	}
	if got := st.ActiveTurnID(sessID); got != "turn-2" {
		t.Fatalf("ActiveTurnID = %q, want turn-2", got)
	}

	// Completing older turn-1 must not clobber active turn-2.
	if err := st.CompleteTurn(sessID, "turn-1", "completed"); err != nil {
		t.Fatalf("CompleteTurn(turn-1): %v", err)
	}
	if got := st.ActiveTurnID(sessID); got != "turn-2" {
		t.Fatalf("ActiveTurnID after completing turn-1 = %q, want turn-2", got)
	}

	// Completing turn-2 clears it.
	if err := st.CompleteTurn(sessID, "turn-2", "completed"); err != nil {
		t.Fatalf("CompleteTurn(turn-2): %v", err)
	}
	if got := st.ActiveTurnID(sessID); got != "" {
		t.Fatalf("ActiveTurnID after completing turn-2 = %q, want empty", got)
	}

	// Force a DB failure on BeginTurnWithContext by closing the store and verify no stale active turn is recorded.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := st.BeginTurnWithContext(sessID, TurnOptions{TurnID: "turn-fail", UserInput: "fail"}); err == nil {
		t.Fatal("expected BeginTurnWithContext on closed store to fail")
	}
	st.activeTurnsMu.Lock()
	stale := st.activeTurns[sessID]
	st.activeTurnsMu.Unlock()
	if stale != "" {
		t.Fatalf("failed BeginTurnWithContext left stale active turn %q", stale)
	}
}
