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

type microCaptureProvider struct {
	mu       sync.Mutex
	requests []ai.ChatRequest
}

func (p *microCaptureProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	ch := make(chan schema.AiEvent, 3)
	ch <- schema.AiEvent{Type: "text_delta", Text: "acknowledged"}
	ch <- schema.AiEvent{Type: "usage", Usage: &schema.Usage{Input: 800, Output: 20}}
	ch <- schema.AiEvent{Type: "end", StopReason: schema.StopEndTurn}
	close(ch)
	return ch, nil
}

func (p *microCaptureProvider) Close() error { return nil }

func TestAgentMicroCompactionShrinksOutboundWithoutMutatingStore(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "affer.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sess := &schema.Session{ID: "mc-sess-1", ProjectDir: dir, Model: "mock/test"}
	if _, err := st.CreateSession(sess); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Seed 2 prior turns in the store, where turn 1 has a large ~4.6 KiB read_file
	// output that pushes total history above 60% of the small test context window.
	largeOutput := strings.Repeat("package main // line of code\n", 160) // ~4640 bytes
	seed := []*schema.Message{
		{ID: "u1", SessionID: sess.ID, Role: schema.RoleUser, Parts: []schema.Part{{ID: "p1", Type: schema.PartText, Text: "read main.go"}}},
		{ID: "a1", SessionID: sess.ID, Role: schema.RoleAssistant, Parts: []schema.Part{{ID: "p2", Type: schema.PartToolCall, CallID: "call-1", Tool: "read_file", Args: map[string]any{"path": "main.go"}}}},
		{ID: "t1", SessionID: sess.ID, Role: schema.RoleUser, Parts: []schema.Part{{ID: "p3", Type: schema.PartToolResult, CallID: "call-1", Tool: "read_file", Output: largeOutput}}},
		{ID: "a1b", SessionID: sess.ID, Role: schema.RoleAssistant, Parts: []schema.Part{{ID: "p4", Type: schema.PartText, Text: "read done"}}},
		{ID: "u2", SessionID: sess.ID, Role: schema.RoleUser, Parts: []schema.Part{{ID: "p5", Type: schema.PartText, Text: "second turn"}}},
		{ID: "a2", SessionID: sess.ID, Role: schema.RoleAssistant, Parts: []schema.Part{{ID: "p6", Type: schema.PartText, Text: "second reply"}}},
	}
	for _, m := range seed {
		if err := st.AppendMessage(m); err != nil {
			t.Fatalf("append seed %s: %v", m.ID, err)
		}
	}

	prov := &microCaptureProvider{}
	ag := New(Options{
		Store:      st,
		ProjectDir: dir,
		DataDir:    dir,
		Model:      "mock/test",
		Registry:   tools.NewRegistry(),
		MaxRounds:  2,
		Hooks: Hooks{
			ResolveProvider: func(modelRef string) (ai.Provider, schema.ModelPrice, error) {
				// 60% of 1500 = 900 tokens; ~4640B read > 1100 tokens.
				return prov, schema.ModelPrice{ContextWindow: 1500}, nil
			},
		},
	})

	ch, err := ag.RunSession(context.Background(), sess.ID, "third turn prompt", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	for range ch {
	}

	prov.mu.Lock()
	if len(prov.requests) == 0 {
		prov.mu.Unlock()
		t.Fatalf("expected at least 1 provider request")
	}
	sentMsgs := prov.requests[0].Messages
	prov.mu.Unlock()

	// Verify outbound tool result for call-1 was micro-compacted.
	foundStub := false
	for _, m := range sentMsgs {
		for _, p := range m.Parts {
			if p.Type == schema.PartToolResult && p.CallID == "call-1" {
				if !strings.Contains(p.Output, "[compacted read_file output (main.go,") {
					t.Fatalf("expected micro-compacted stub in outbound request, got len=%d", len(p.Output))
				}
				foundStub = true
			}
		}
	}
	if !foundStub {
		t.Fatalf("did not find call-1 tool result in outbound request")
	}

	// Verify stored session history in SQLite remains completely untouched.
	storedMsgs, err := st.History(sess.ID, false)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	foundOrig := false
	for _, m := range storedMsgs {
		for _, p := range m.Parts {
			if p.Type == schema.PartToolResult && p.CallID == "call-1" {
				if p.Output != largeOutput {
					t.Fatalf("stored session message was mutated: len=%d, want %d", len(p.Output), len(largeOutput))
				}
				foundOrig = true
			}
		}
	}
	if !foundOrig {
		t.Fatalf("did not find call-1 tool result in store")
	}
}
