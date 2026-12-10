package compact

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

func TestMultiPassCarryoverPreservesTodosAndErrorsAndResolvesOnSuccess(t *testing.T) {
	firstSummary := FormatWorkingState(WorkingState{
		Goal: "Harden compaction state",
		Todos: []todoEntry{
			{Status: "in_progress", Content: "Carry todos across passes"},
			{Status: "pending", Content: "Add regression tests"},
		},
		ModifiedFiles: []string{"internal/compact/state.go"},
		UnresolvedErrors: []string{
			"bash: FAIL: TestAlpha",
			"edit: old_string not found",
		},
	})

	summaryMsg := schema.Message{
		ID:    "sum_1",
		Role:  schema.RoleAssistant,
		Parts: []schema.Part{{ID: "sp1", Type: schema.PartText, Text: SummaryMarker + "\nPrior summary.\n\n" + firstSummary}},
	}

	// Pass 2 without store: all 4 sections must survive without duplication.
	ws := extractWorkingState(Options{}, []schema.Message{summaryMsg})
	if ws.Goal != "Harden compaction state" {
		t.Fatalf("Goal = %q, want Harden compaction state", ws.Goal)
	}
	if len(ws.Todos) != 2 || ws.Todos[0].Status != "in_progress" || ws.Todos[0].Content != "Carry todos across passes" {
		t.Fatalf("unexpected carried Todos: %+v", ws.Todos)
	}
	if len(ws.ModifiedFiles) != 1 || ws.ModifiedFiles[0] != "internal/compact/state.go" {
		t.Fatalf("unexpected carried ModifiedFiles: %+v", ws.ModifiedFiles)
	}
	if len(ws.UnresolvedErrors) != 2 || ws.UnresolvedErrors[0] != "bash: FAIL: TestAlpha" || ws.UnresolvedErrors[1] != "edit: old_string not found" {
		t.Fatalf("unexpected carried UnresolvedErrors: %+v", ws.UnresolvedErrors)
	}

	// Subsequent successful bash tool call clears carried bash error while keeping edit error.
	msgsWithFix := []schema.Message{
		summaryMsg,
		{
			ID:   "m_call",
			Role: schema.RoleAssistant,
			Parts: []schema.Part{
				{ID: "tc1", Type: schema.PartToolCall, CallID: "c_bash", Tool: "bash", Args: map[string]any{"command": "go test ./..."}},
			},
		},
		{
			ID:   "m_res",
			Role: schema.RoleUser,
			Parts: []schema.Part{
				{ID: "tr1", Type: schema.PartToolResult, CallID: "c_bash", Output: "ok", IsError: false},
			},
		},
	}
	wsAfterFix := extractWorkingState(Options{}, msgsWithFix)
	if len(wsAfterFix.UnresolvedErrors) != 1 || wsAfterFix.UnresolvedErrors[0] != "edit: old_string not found" {
		t.Fatalf("expected carried bash error resolved and edit error retained, got %+v", wsAfterFix.UnresolvedErrors)
	}
}

func TestExtractWorkingStateParsesPatchTextHeadersWithoutStore(t *testing.T) {
	patchText := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: internal/a.go",
		"@@",
		"-old",
		"+new",
		"*** Add File: internal/b.go",
		"+package b",
		"*** Update File: internal/old.go",
		"*** Move to: internal/moved.go",
		"@@",
		"*** Delete File: internal/dead.go",
		"*** End Patch",
	}, "\n")

	msgs := []schema.Message{
		{
			ID:   "m_patch",
			Role: schema.RoleAssistant,
			Parts: []schema.Part{
				{ID: "p1", Type: schema.PartToolCall, CallID: "c1", Tool: "patch", Args: map[string]any{"patch_text": patchText}},
			},
		},
	}
	ws := extractWorkingState(Options{}, msgs)
	want := []string{"internal/a.go", "internal/b.go", "internal/dead.go", "internal/moved.go", "internal/old.go"}
	if strings.Join(ws.ModifiedFiles, ",") != strings.Join(want, ",") {
		t.Fatalf("ModifiedFiles = %v, want %v", ws.ModifiedFiles, want)
	}
}

func TestExtractWorkingStateOrphanToolResultFallback(t *testing.T) {
	msgs := []schema.Message{
		{
			ID:   "m1",
			Role: schema.RoleUser,
			Parts: []schema.Part{
				// Missing originating PartToolCall (and empty CallID), but Tool is populated.
				{ID: "p1", Type: schema.PartToolResult, CallID: "", Tool: "bash", Output: "exit status 1", IsError: true},
				{ID: "p2", Type: schema.PartToolResult, CallID: "orphan-id", Tool: "edit", Output: "permission denied", IsError: true},
			},
		},
		{
			ID:   "m2",
			Role: schema.RoleUser,
			Parts: []schema.Part{
				// Subsequent successful orphan result for edit resolves its error.
				{ID: "p3", Type: schema.PartToolResult, CallID: "orphan-id-2", Tool: "edit", Output: "ok", IsError: false},
			},
		},
	}

	ws := extractWorkingState(Options{}, msgs)
	if len(ws.UnresolvedErrors) != 1 || ws.UnresolvedErrors[0] != "bash: exit status 1" {
		t.Fatalf("UnresolvedErrors = %v, want [bash: exit status 1]", ws.UnresolvedErrors)
	}
}

func TestFormatWorkingStateCRLFNormalization(t *testing.T) {
	todos := parseTodosJSON(`[{"content":"line one\r\nline two\rline three","status":"in_progress"}]`)
	if len(todos) != 1 {
		t.Fatalf("parseTodosJSON len = %d, want 1", len(todos))
	}
	if strings.Contains(todos[0].Content, "\r") {
		t.Fatalf("parsed todo still contains CR: %q", todos[0].Content)
	}
	ws := WorkingState{
		Goal:  "Ship release\r\nwithout stray CR\rbytes",
		Todos: todos,
	}
	out := FormatWorkingState(ws)
	if strings.Contains(out, "\r") {
		t.Fatalf("FormatWorkingState contains stray CR bytes: %q", out)
	}
	if !strings.Contains(out, "Goal: Ship release without stray CR bytes") {
		t.Fatalf("normalized goal missing in:\n%s", out)
	}
	if !strings.Contains(out, "- [in_progress] line one line two line three") {
		t.Fatalf("normalized todo missing in:\n%s", out)
	}
}

func TestFormatWorkingStateOversizedUTF8MarkerOnOwnLine(t *testing.T) {
	var files []string
	for i := 0; i < 30; i++ {
		files = append(files, fmt.Sprintf("dir_%02d/%s.go", i, strings.Repeat("日本語🚀", 25)))
	}
	ws := WorkingState{
		Goal:          strings.Repeat("é日本語🚀", 60),
		ModifiedFiles: files,
	}
	out := FormatWorkingState(ws)
	if !utf8.ValidString(out) {
		t.Fatalf("FormatWorkingState produced invalid UTF-8")
	}
	if len(out) > maxPreservedStateBytes {
		t.Fatalf("len(out) = %d, want <= %d", len(out), maxPreservedStateBytes)
	}
	if !strings.HasSuffix(out, "\n"+PreservedStateEndMarker) {
		t.Fatalf("FormatWorkingState does not end with newline + end marker; tail=%q", out[max(0, len(out)-60):])
	}
}
