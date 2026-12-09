package compact

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

func openTestCompactStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now().UnixMilli()
	sess := &schema.Session{
		ID:          "sess_state_test",
		Title:       "state preservation",
		ProjectDir:  t.TempDir(),
		TimeCreated: now,
		TimeUpdated: now,
		Model:       "test/model",
	}
	if _, err := st.CreateSession(sess); err != nil {
		t.Fatal(err)
	}
	return st, sess.ID
}

func seedRichSession(t *testing.T, st *store.Store, sid string) {
	t.Helper()
	if err := st.SetSessionTodos(sid, `[{"content":"Finish compaction state","status":"in_progress"},{"content":"Add tests","status":"pending"},{"content":"Read spec","status":"completed"}]`); err != nil {
		t.Fatal(err)
	}
	if err := st.SnapshotInsert(&schema.Snapshot{
		ID:          "snap_1",
		SessionID:   sid,
		Path:        "internal/compact/compact.go",
		Content:     "old",
		TimeCreated: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	msgs := []*schema.Message{
		{
			ID: "m1", SessionID: sid, Role: schema.RoleUser, TimeCreated: now,
			Parts: []schema.Part{
				{ID: "p1", Type: schema.PartText, Text: "Please harden compaction"},
				{ID: "p2", Type: schema.PartContext, Text: "[Active session goal: Ship v2 release cleanly — keep working toward it across turns; briefly note progress toward the goal in your replies.]"},
			},
		},
		{
			ID: "m2", SessionID: sid, Role: schema.RoleAssistant, TimeCreated: now + 1,
			Parts: []schema.Part{
				{ID: "p3", Type: schema.PartToolCall, CallID: "c1", Tool: "edit", Args: map[string]any{"path": "internal/agent/turn.go"}},
				{ID: "p4", Type: schema.PartToolCall, CallID: "c2", Tool: "patch", Args: map[string]any{"patch": "*** Begin Patch\n*** Update File: internal/runtime/runtime.go\n@@\n*** End Patch"}},
				{ID: "p5", Type: schema.PartToolCall, CallID: "c3", Tool: "bash", Args: map[string]any{"command": "go test ./..."}},
			},
		},
		{
			ID: "m3", SessionID: sid, Role: schema.RoleUser, TimeCreated: now + 2,
			Parts: []schema.Part{
				{ID: "p6", Type: schema.PartToolResult, CallID: "c1", Output: "edited ok", IsError: false},
				{ID: "p7", Type: schema.PartToolResult, CallID: "c2", Output: "patched ok", IsError: false},
				{ID: "p8", Type: schema.PartToolResult, CallID: "c3", Output: "FAIL: TestCompactState\nmore details", IsError: true},
			},
		},
	}
	for _, m := range msgs {
		if err := st.AppendMessage(m); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCompactPreservesStateInLLMAndFallbackModes(t *testing.T) {
	t.Run("llm_summary", func(t *testing.T) {
		st, sid := openTestCompactStore(t)
		seedRichSession(t, st, sid)

		var seenTranscript string
		_, err := Compact(context.Background(), Options{
			Store:         st,
			SessionID:     sid,
			ContextWindow: 64000,
			Summarizer: func(_ context.Context, transcript string) (string, error) {
				seenTranscript = transcript
				return "We started hardening compaction and updated turn.go.", nil
			},
		})
		if err != nil {
			t.Fatalf("Compact failed: %v", err)
		}
		if !strings.Contains(seenTranscript, PreservedStateMarker) {
			t.Fatalf("summarizer transcript missing preserved state block:\n%s", seenTranscript)
		}

		hist, err := st.History(sid, true)
		if err != nil || len(hist) == 0 {
			t.Fatalf("History failed: %v (len=%d)", err, len(hist))
		}
		summary := textOf(hist[len(hist)-1])
		for _, want := range []string{
			PreservedStateMarker,
			"Goal: Ship v2 release cleanly",
			"[in_progress] Finish compaction state",
			"[pending] Add tests",
			"internal/compact/compact.go",
			"internal/agent/turn.go",
			"internal/runtime/runtime.go",
			"bash: FAIL: TestCompactState",
			PreservedStateEndMarker,
		} {
			if !strings.Contains(summary, want) {
				t.Errorf("LLM summary missing %q:\n%s", want, summary)
			}
		}
	})

	t.Run("truncation_fallback", func(t *testing.T) {
		st, sid := openTestCompactStore(t)
		seedRichSession(t, st, sid)

		_, err := Compact(context.Background(), Options{
			Store:         st,
			SessionID:     sid,
			ContextWindow: 64000,
			Summarizer: func(_ context.Context, _ string) (string, error) {
				return "", errors.New("provider unavailable")
			},
		})
		if err != nil {
			t.Fatalf("Compact fallback failed: %v", err)
		}

		hist, err := st.History(sid, true)
		if err != nil || len(hist) == 0 {
			t.Fatalf("History failed: %v", err)
		}
		summary := textOf(hist[len(hist)-1])
		for _, want := range []string{
			"Context was truncated",
			PreservedStateMarker,
			"Goal: Ship v2 release cleanly",
			"[in_progress] Finish compaction state",
			"internal/compact/compact.go",
			"internal/runtime/runtime.go",
			"bash: FAIL: TestCompactState",
			PreservedStateEndMarker,
		} {
			if !strings.Contains(summary, want) {
				t.Errorf("fallback summary missing %q:\n%s", want, summary)
			}
		}
	})
}

func TestRepeatedCompactionsDoNotDuplicateOrBloatStateBlock(t *testing.T) {
	st, sid := openTestCompactStore(t)
	seedRichSession(t, st, sid)

	// Simulate an LLM summarizer that echoes the preserved state block back.
	echoSummarizer := func(_ context.Context, transcript string) (string, error) {
		return "Summary pass.\n\n" + PreservedStateMarker + "\nGoal: echoed\n" + PreservedStateEndMarker, nil
	}

	for i := 0; i < 3; i++ {
		if _, err := Compact(context.Background(), Options{
			Store:         st,
			SessionID:     sid,
			ContextWindow: 64000,
			Summarizer:    echoSummarizer,
		}); err != nil {
			t.Fatalf("Compact pass %d failed: %v", i+1, err)
		}
	}

	hist, err := st.History(sid, true)
	if err != nil || len(hist) == 0 {
		t.Fatalf("History failed: %v", err)
	}
	summary := textOf(hist[len(hist)-1])
	if count := strings.Count(summary, PreservedStateMarker); count != 1 {
		t.Fatalf("expected exactly 1 preserved state marker after 3 compactions, got %d:\n%s", count, summary)
	}
	if !strings.Contains(summary, "Goal: Ship v2 release cleanly") {
		t.Fatalf("expected carried-forward goal to survive repeated compactions:\n%s", summary)
	}
	if !strings.Contains(summary, "internal/agent/turn.go") {
		t.Fatalf("expected carried-forward modified files to survive repeated compactions:\n%s", summary)
	}
}

func TestFormatWorkingStateBoundedSize(t *testing.T) {
	ws := WorkingState{
		Goal: strings.Repeat("goal ", 100),
	}
	for i := 0; i < 40; i++ {
		ws.Todos = append(ws.Todos, todoEntry{
			Content: fmt.Sprintf("Task %d %s", i, strings.Repeat("x", 120)),
			Status:  "pending",
		})
		ws.ModifiedFiles = append(ws.ModifiedFiles, fmt.Sprintf("pkg/subpkg/very_long_file_name_%02d.go", i))
	}
	for i := 0; i < 10; i++ {
		ws.UnresolvedErrors = append(ws.UnresolvedErrors, fmt.Sprintf("bash: error %d %s", i, strings.Repeat("e", 140)))
	}

	out := FormatWorkingState(ws)
	if len(out) > maxPreservedStateBytes {
		t.Fatalf("FormatWorkingState len = %d, exceeds cap %d", len(out), maxPreservedStateBytes)
	}
	if !strings.HasPrefix(out, PreservedStateMarker) || !strings.HasSuffix(out, PreservedStateEndMarker) {
		t.Fatalf("FormatWorkingState missing balanced markers:\n%s", out)
	}
}
