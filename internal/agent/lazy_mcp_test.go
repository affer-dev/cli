package agent

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

type capturingProvider struct {
	mu       sync.Mutex
	requests []ai.ChatRequest
	scripts  [][]schema.AiEvent
}

func (c *capturingProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	c.mu.Lock()
	idx := len(c.requests)
	c.requests = append(c.requests, req)
	var evs []schema.AiEvent
	if idx < len(c.scripts) {
		evs = c.scripts[idx]
	} else {
		evs = []schema.AiEvent{{Type: "end", StopReason: schema.StopEndTurn}}
	}
	c.mu.Unlock()

	ch := make(chan schema.AiEvent, len(evs)+1)
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func (c *capturingProvider) Close() error { return nil }

func hasToolDef(defs []ai.ToolDef, name string) bool {
	for _, d := range defs {
		if d.Name == name {
			return true
		}
	}
	return false
}

func TestAgentOmitsToolSearchWithoutDeferredTools(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.CreateSession(&schema.Session{ID: "s-eager", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})

	cp := &capturingProvider{scripts: [][]schema.AiEvent{textScript("ok")}}
	ag := New(Options{
		Model:      "test/model-1",
		ProjectDir: dir,
		Store:      st,
		Registry:   tools.NewRegistry(),
		Hooks:      Hooks{ResolveProvider: resolver(cp)},
	})

	ch, err := ag.RunSession(context.Background(), "s-eager", "hi", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = drain(t, ch)

	if len(cp.requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(cp.requests))
	}
	if hasToolDef(cp.requests[0].Tools, "tool_search") {
		t.Fatal("tool_search should be omitted when no deferred tools exist")
	}
	if strings.Contains(cp.requests[0].System, "Deferred tools") {
		t.Fatal("system prompt should not contain deferred tool index when none exist")
	}
}

func TestAgentLazyMCPMultiTurn(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.CreateSession(&schema.Session{ID: "s-lazy", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})

	reg := tools.NewRegistry()
	calledIssue := ""
	reg.AddDeferred(tools.Def{
		Name:        "mcp__github__create_issue",
		Server:      "github",
		Description: "Create a GitHub issue",
		Params: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title": map[string]any{"type": "string", "description": "Issue title"},
			},
			"required": []any{"title"},
		},
	}, func(_ *tools.Context, args map[string]any) tools.Result {
		calledIssue, _ = args["title"].(string)
		return tools.Result{Output: "issue #42 created"}
	})
	reg.AddDeferred(tools.Def{
		Name:        "mcp__slack__post_msg",
		Server:      "slack",
		Description: "Post message to Slack",
		Params:      map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(_ *tools.Context, _ map[string]any) tools.Result {
		return tools.Result{Output: "posted"}
	})

	cp := &capturingProvider{
		scripts: [][]schema.AiEvent{
			{
				{Type: "tool_call", CallID: "c1", Tool: "tool_search", Args: map[string]any{"query": "github issue"}},
				{Type: "usage", Usage: &schema.Usage{Input: 50, Output: 10}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "tool_call", CallID: "c2", Tool: "mcp__github__create_issue", Args: map[string]any{"title": "bug"}},
				{Type: "usage", Usage: &schema.Usage{Input: 80, Output: 15}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			textScript("Issue created"),
		},
	}

	ag := New(Options{
		Model:      "test/model-1",
		ProjectDir: dir,
		Store:      st,
		Registry:   reg,
		Hooks:      Hooks{ResolveProvider: resolver(cp)},
	})

	ch, err := ag.RunSession(context.Background(), "s-lazy", "file a bug", nil)
	if err != nil {
		t.Fatal(err)
	}
	evs := drain(t, ch)

	comp := findEvent(evs, "complete")
	if comp == nil || comp.Reason != schema.CompleteDone {
		t.Fatalf("unexpected completion: %+v", comp)
	}
	if calledIssue != "bug" {
		t.Fatalf("expected mcp__github__create_issue to run with title=bug, got %q", calledIssue)
	}
	if len(cp.requests) != 3 {
		t.Fatalf("expected 3 model rounds, got %d", len(cp.requests))
	}

	// Round 1: sees tool_search and deferred index, NOT deferred tool schemas.
	r1 := cp.requests[0]
	if !hasToolDef(r1.Tools, "tool_search") {
		t.Fatal("round 1 missing tool_search")
	}
	if hasToolDef(r1.Tools, "mcp__github__create_issue") || hasToolDef(r1.Tools, "mcp__slack__post_msg") {
		t.Fatal("round 1 should not expose deferred tool schemas")
	}
	if !strings.Contains(r1.System, "github: mcp__github__create_issue") || !strings.Contains(r1.System, "slack: mcp__slack__post_msg") {
		t.Fatalf("round 1 system missing grouped deferred tool index: %q", r1.System)
	}

	// Round 2: sees activated github tool, still hides unrequested slack tool.
	r2 := cp.requests[1]
	if !hasToolDef(r2.Tools, "mcp__github__create_issue") {
		t.Fatal("round 2 missing activated mcp__github__create_issue")
	}
	if hasToolDef(r2.Tools, "mcp__slack__post_msg") {
		t.Fatal("round 2 should not expose unrequested mcp__slack__post_msg")
	}
}
