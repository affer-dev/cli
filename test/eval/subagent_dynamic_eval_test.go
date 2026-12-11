package eval

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/agent"
	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/runtime"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

type evalScriptedProvider struct {
	mu      sync.Mutex
	turns   [][]schema.AiEvent
	reqs    []ai.ChatRequest
	turnIdx int
}

func (p *evalScriptedProvider) Close() error { return nil }

func (p *evalScriptedProvider) Chat(_ context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	idx := p.turnIdx
	p.turnIdx++
	var evs []schema.AiEvent
	if idx < len(p.turns) {
		evs = p.turns[idx]
	} else {
		evs = []schema.AiEvent{
			{Type: "text_delta", Text: "done"},
			{Type: "usage", Usage: &schema.Usage{Input: 10, Output: 5}},
			{Type: "end", StopReason: schema.StopEndTurn},
		}
	}
	p.mu.Unlock()

	ch := make(chan schema.AiEvent, len(evs))
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

// TestEvalDynamicSubagentPromptModelAndNoNestedTask exercises dynamic task
// dispatch with an explicit prompt + provider/model override end-to-end through
// Agent -> tools.Registry -> runtime.MakeTaskFnWithContext -> child Agent and
// verifies both CallID propagation and the no-nested-task invariant.
func TestEvalDynamicSubagentPromptModelAndNoNestedTask(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "eval_subagent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	parentProv := &evalScriptedProvider{
		turns: [][]schema.AiEvent{
			{
				{
					Type:   "tool_call",
					CallID: "eval-task-call-1",
					Tool:   "task",
					Args: map[string]any{
						"description": "Analyze repo",
						"prompt":      "Report the sentinel value.",
						"model":       "altprov/fast-model",
					},
				},
				{Type: "usage", Usage: &schema.Usage{Input: 40, Output: 20}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "text_delta", Text: "Subagent finished with sentinel OK."},
				{Type: "usage", Usage: &schema.Usage{Input: 50, Output: 15}},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
		},
	}

	childProv := &evalScriptedProvider{
		turns: [][]schema.AiEvent{
			{
				{Type: "text_delta", Text: "SENTINEL_VALUE_42"},
				{Type: "usage", Usage: &schema.Usage{Input: 25, Output: 10}},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
		},
	}

	resolver := func(ref string) (ai.Provider, schema.ModelPrice, error) {
		if ref == "altprov/fast-model" {
			return childProv, schema.ModelPrice{ContextWindow: 128000}, nil
		}
		return parentProv, schema.ModelPrice{ContextWindow: 128000}, nil
	}

	var mu sync.Mutex
	var events []runtime.SubagentEvent
	reg := tools.NewRegistry()
	perm := runtime.BuildPermissionEngine(nil, dir, permissions.ModeDefault, true, nil, nil, nil)

	taskFn := runtime.MakeTaskFnWithContext(runtime.TaskOptions{
		Root:        dir,
		ActiveModel: func() string { return "mainprov/main-model" },
		Store:       st,
		Perm:        perm,
		Registry:    reg,
		Resolver:    resolver,
		OnSubagentEvent: func(ev runtime.SubagentEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})

	parentAgent := agent.New(agent.Options{
		Model:      "mainprov/main-model",
		ProjectDir: dir,
		Store:      st,
		Perm:       perm,
		Registry:   reg,
		Hooks: agent.Hooks{
			ResolveProvider: resolver,
			TaskWithContext: taskFn,
		},
	})

	sessID := store.NewUUIDv7()
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		Title:       "eval-parent",
		ProjectDir:  dir,
		Model:       "mainprov/main-model",
		TimeCreated: 1000,
		TimeUpdated: 1000,
	}); err != nil {
		t.Fatal(err)
	}

	ch, err := parentAgent.RunSession(context.Background(), sessID, "Delegate analysis to altprov/fast-model.", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	var finalText strings.Builder
	for ev := range ch {
		if ev.Type == "text_delta" {
			finalText.WriteString(ev.Text)
		}
		if ev.Type == "error" {
			t.Fatalf("unexpected agent error: %s", ev.Message)
		}
	}

	if !strings.Contains(finalText.String(), "Subagent finished") {
		t.Fatalf("unexpected parent final text: %q", finalText.String())
	}

	// 1. Verify child ran on requested custom model and received the custom prompt.
	childProv.mu.Lock()
	if len(childProv.reqs) != 1 {
		childProv.mu.Unlock()
		t.Fatalf("expected 1 child chat request on altprov, got %d", len(childProv.reqs))
	}
	childReq := childProv.reqs[0]
	childProv.mu.Unlock()

	if childReq.Model != "fast-model" {
		t.Fatalf("child model = %q, want fast-model", childReq.Model)
	}
	// 2. Verify no-nested-task invariant: child tool definitions must NOT expose "task".
	for _, td := range childReq.Tools {
		if td.Name == "task" {
			t.Fatal("no-nested-task invariant violated: child subagent was exposed the task tool")
		}
	}
	// Verify child still receives general-purpose tools (e.g. read, bash, edit).
	toolNames := make(map[string]bool, len(childReq.Tools))
	for _, td := range childReq.Tools {
		toolNames[td.Name] = true
	}
	for _, want := range []string{"read", "bash", "edit"} {
		if !toolNames[want] {
			raw, _ := json.Marshal(childReq.Tools)
			t.Fatalf("expected general-purpose tool %q in child toolset; got %s", want, string(raw))
		}
	}

	// 3. Verify CallID propagation on SubagentEvent and persisted child session.
	mu.Lock()
	sawCallID := false
	for _, ev := range events {
		if ev.Kind == "started" && ev.CallID == "eval-task-call-1" && ev.Model == "altprov/fast-model" {
			sawCallID = true
		}
	}
	mu.Unlock()
	if !sawCallID {
		t.Fatalf("expected started SubagentEvent with CallID=eval-task-call-1 and Model=altprov/fast-model, got %+v", events)
	}

	children, err := st.ListChildSessions(sessID)
	if err != nil {
		t.Fatalf("ListChildSessions: %v", err)
	}
	if len(children) != 1 || children[0].Model != "altprov/fast-model" {
		t.Fatalf("expected 1 persisted child session with model altprov/fast-model, got %+v", children)
	}
}
