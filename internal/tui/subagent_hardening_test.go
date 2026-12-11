package tui

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/runtime"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestSubagentHydrateFromStoreOnResume(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "resume.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	parentID := "parent-sess-1"
	if _, err := st.CreateSession(&schema.Session{
		ID:          parentID,
		Title:       "Main work",
		ProjectDir:  "/repo",
		Model:       "openai/gpt-4o",
		TimeCreated: 1000,
		TimeUpdated: 5000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(&schema.Message{
		ID:          "m-parent-1",
		SessionID:   parentID,
		Role:        schema.RoleUser,
		TimeCreated: 1001,
		Parts:       []schema.Part{{Type: schema.PartText, Text: "Dispatch two subagents."}},
	}); err != nil {
		t.Fatal(err)
	}

	// Persist two child subagent sessions with full transcripts.
	child1 := &schema.Session{
		ID:               "sub-sess-1",
		ParentID:         parentID,
		Title:            "Audit config",
		ProjectDir:       "/repo",
		Model:            "tokenrouter/deepseek-v4.1-free",
		Source:           "subagent",
		AgentRole:        "audit",
		PromptTokens:     3000,
		CompletionTokens: 1200,
		TimeCreated:      2000,
		TimeUpdated:      4500,
	}
	child2 := &schema.Session{
		ID:               "sub-sess-2",
		ParentID:         parentID,
		Title:            "Run unit tests",
		ProjectDir:       "/repo",
		Model:            "openai/gpt-4o",
		Source:           "subagent",
		AgentRole:        "test",
		PromptTokens:     5000,
		CompletionTokens: 800,
		TimeCreated:      2500,
		TimeUpdated:      4900,
	}
	for _, cs := range []*schema.Session{child1, child2} {
		if _, err := st.CreateSession(cs); err != nil {
			t.Fatal(err)
		}
	}

	if err := st.AppendMessage(&schema.Message{
		ID:          "m-c1-u",
		SessionID:   child1.ID,
		Role:        schema.RoleUser,
		TimeCreated: 2001,
		Parts:       []schema.Part{{Type: schema.PartText, Text: "Inspect affer.json and report keys."}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(&schema.Message{
		ID:          "m-c1-a",
		SessionID:   child1.ID,
		Role:        schema.RoleAssistant,
		TimeCreated: 2100,
		Parts: []schema.Part{
			{ID: "p1", Type: schema.PartToolCall, CallID: "tc1", Tool: "read", Args: map[string]any{"path": "affer.json"}},
			{ID: "p2", Type: schema.PartToolResult, CallID: "tc1", Tool: "read", Output: "{}"},
			{ID: "p3", Type: schema.PartText, Text: "Config audit clean: 0 issues found."},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := st.AppendMessage(&schema.Message{
		ID:          "m-c2-u",
		SessionID:   child2.ID,
		Role:        schema.RoleUser,
		TimeCreated: 2501,
		Parts:       []schema.Part{{Type: schema.PartText, Text: "Execute go test ./..."}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(&schema.Message{
		ID:          "m-c2-a",
		SessionID:   child2.ID,
		Role:        schema.RoleAssistant,
		TimeCreated: 2600,
		Parts:       []schema.Part{{Type: schema.PartText, Text: "All 42 unit tests passed."}},
	}); err != nil {
		t.Fatal(err)
	}

	app := &App{
		Store:     st,
		VM:        NewViewModel(),
		Subagents: NewSubagentRegistry("/repo"),
		Theme:     GetTheme("amber"),
		Root:      "/repo",
		modelRef:  "openai/gpt-4o",
	}
	if err := app.ResumeSession(parentID); err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}

	snaps := app.Subagents.Snapshot(true)
	if len(snaps) != 2 {
		t.Fatalf("hydrated subagents = %d, want 2", len(snaps))
	}
	if snaps[0].ID != child1.ID || snaps[0].Label != "audit" || snaps[0].Model != "tokenrouter/deepseek-v4.1-free" {
		t.Fatalf("hydrated child1 metadata wrong: %+v", snaps[0])
	}
	if snaps[0].Prompt != "Inspect affer.json and report keys." {
		t.Fatalf("hydrated child1 prompt = %q", snaps[0].Prompt)
	}
	if snaps[0].Tokens != 4200 || snaps[0].ToolCalls != 1 {
		t.Fatalf("hydrated child1 tokens/calls = (%d, %d), want (4200, 1)", snaps[0].Tokens, snaps[0].ToolCalls)
	}
	if !strings.Contains(snaps[0].Summary, "Config audit clean") {
		t.Fatalf("hydrated child1 summary = %q", snaps[0].Summary)
	}

	// Verify ctrl+g inspector opens directly to hydrated subagents and renders their transcripts.
	m := newModel(app)
	m.width = 100
	m.height = 30
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlG})
	m = next.(model)
	view := ansi.Strip(m.View())
	for _, want := range []string{
		"Inspect affer.json and report keys.",
		"Config audit clean: 0 issues found.",
		"audit: Audit config",
		"test: Run unit tests",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("resumed inspector view missing %q:\n%s", want, view)
		}
	}
}

func TestMatchTaskRowsDeterministicCallIDPairing(t *testing.T) {
	reg := NewSubagentRegistry("/repo")

	// Two different turns reuse the exact same description "audit config".
	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID:   "sub-turn-1",
		CallID:      "call-turn-1",
		Kind:        "started",
		Label:       "audit",
		Description: "audit config",
		Model:       "provider-a/model-1",
	})
	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID: "sub-turn-1",
		CallID:    "call-turn-1",
		Kind:      "finished",
		Status:    SubagentDone,
		Summary:   "Turn 1 finding",
	})

	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID:   "sub-turn-2",
		CallID:      "call-turn-2",
		Kind:        "started",
		Label:       "audit",
		Description: "audit config",
		Model:       "provider-b/model-2",
	})
	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID: "sub-turn-2",
		CallID:    "call-turn-2",
		Kind:      "finished",
		Status:    SubagentDone,
		Summary:   "Turn 2 finding",
	})

	// Matching turn 1 row alone must deterministically pick sub-turn-1 (NOT sub-turn-2).
	matches1 := reg.matchTaskRows([]*ToolRow{
		{CallID: "call-turn-1", Tool: "task", TaskDesc: "audit config"},
	})
	if matches1[0] == nil || matches1[0].ID != "sub-turn-1" || matches1[0].Summary != "Turn 1 finding" {
		t.Fatalf("call-turn-1 paired with %+v, want sub-turn-1", matches1[0])
	}

	// Matching both rows in reverse order must still pair each by CallID.
	matchesBoth := reg.matchTaskRows([]*ToolRow{
		{CallID: "call-turn-2", Tool: "task", TaskDesc: "audit config"},
		{CallID: "call-turn-1", Tool: "task", TaskDesc: "audit config"},
	})
	if matchesBoth[0] == nil || matchesBoth[0].ID != "sub-turn-2" {
		t.Fatalf("matchesBoth[0] = %+v, want sub-turn-2", matchesBoth[0])
	}
	if matchesBoth[1] == nil || matchesBoth[1].ID != "sub-turn-1" {
		t.Fatalf("matchesBoth[1] = %+v, want sub-turn-1", matchesBoth[1])
	}
}

func TestSubagentConcurrentApplyEventAndRenderTranscript(t *testing.T) {
	reg := NewSubagentRegistry("/repo")
	th := GetTheme("amber")

	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID:   "sub-race-1",
		CallID:      "call-race-1",
		Kind:        "started",
		Label:       "worker",
		Description: "concurrent stream",
		Prompt:      "Stream events concurrently.",
		Model:       "openai/gpt-4o",
	})

	var wg sync.WaitGroup
	// Writer goroutine streaming deltas and tool calls.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			reg.ApplyEvent(runtime.SubagentEvent{
				SessionID: "sub-race-1",
				CallID:    "call-race-1",
				Kind:      "event",
				Event:     schema.AgentEvent{Type: "text_delta", Text: fmt.Sprintf("chunk-%d ", i)},
			})
			if i%10 == 0 {
				cid := fmt.Sprintf("tc-%d", i)
				reg.ApplyEvent(runtime.SubagentEvent{
					SessionID: "sub-race-1",
					CallID:    "call-race-1",
					Kind:      "event",
					Event:     schema.AgentEvent{Type: "tool_start", CallID: cid, Tool: "read", Args: map[string]any{"path": "go.mod"}},
				})
				reg.ApplyEvent(runtime.SubagentEvent{
					SessionID: "sub-race-1",
					CallID:    "call-race-1",
					Kind:      "event",
					Event:     schema.AgentEvent{Type: "tool_result", CallID: cid, Tool: "read", Output: "ok"},
				})
			}
		}
		reg.ApplyEvent(runtime.SubagentEvent{
			SessionID: "sub-race-1",
			CallID:    "call-race-1",
			Kind:      "finished",
			Status:    SubagentDone,
			Summary:   "stream complete",
		})
	}()

	// Concurrent reader goroutines exercising RenderTranscript (cache writes) & Snapshot.
	for r := 0; r < 3; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				_ = reg.RenderTranscript("sub-race-1", th, 90, "⠋", false, false)
				_ = reg.Snapshot(true)
				_ = reg.Rev()
				_ = reg.matchTaskRows([]*ToolRow{{CallID: "call-race-1", Tool: "task", TaskDesc: "concurrent stream"}})
			}
		}()
	}
	wg.Wait()

	// Final render should populate and reuse the per-session RenderCache.
	lines1 := reg.RenderTranscript("sub-race-1", th, 90, "⠋", false, false)
	lines2 := reg.RenderTranscript("sub-race-1", th, 90, "⠋", false, false)
	if len(lines1) == 0 || strings.Join(lines1, "\n") != strings.Join(lines2, "\n") {
		t.Fatalf("expected non-empty deterministic cached transcript, got len=%d vs %d", len(lines1), len(lines2))
	}
	reg.mu.RLock()
	s := reg.byID["sub-race-1"]
	hasCache := s != nil && s.renderCache != nil && len(s.renderCache.entries) > 0
	reg.mu.RUnlock()
	if !hasCache {
		t.Fatal("expected per-session renderCache to be populated after RenderTranscript")
	}
}
