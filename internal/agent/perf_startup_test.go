package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	afercontext "github.com/affer-dev/affer/internal/context"
	"github.com/affer-dev/affer/internal/schema"
	storepkg "github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

func TestTurn1OverlapsRuntimeContextMemoryAndRepoMap(t *testing.T) {
	dir := t.TempDir()
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "calc.go"), []byte("package calc\n\nfunc ComputeTotal(x int) int { return x + 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := storepkg.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sid := "sess_startup_overlap"
	if _, err := st.CreateSession(&schema.Session{
		ID:         sid,
		Title:      "startup overlap test",
		ProjectDir: dir,
		Model:      "capture/model",
	}); err != nil {
		t.Fatal(err)
	}

	var memCalls atomic.Int32
	prov := &captureReqProvider{}
	ag := New(Options{
		Store:      st,
		Registry:   tools.NewRegistry(),
		ProjectDir: dir,
		DataDir:    dataDir,
		Model:      "capture/model",
		MapBudget:  1024,
		Hooks: Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return prov, schema.ModelPrice{ContextWindow: 128000, DefaultMaxTokens: 4096}, nil
			},
			MemoryLoader: func(root string) ([]afercontext.MemoryFile, error) {
				memCalls.Add(1)
				return []afercontext.MemoryFile{{
					Path:    filepath.Join(root, "AFFER.md"),
					Content: "ALWAYS_USE_SURGICAL_EDITS",
					Source:  "project",
				}}, nil
			},
		},
	})
	defer ag.Close()

	evCh, err := ag.RunSession(context.Background(), sid, "say hello", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	var completed bool
	for ev := range evCh {
		if ev.Type == "complete" && ev.Reason == schema.CompleteDone {
			completed = true
		}
	}
	if !completed {
		t.Fatal("expected turn to complete with ok")
	}
	if got := memCalls.Load(); got != 1 {
		t.Fatalf("MemoryLoader called %d times, want 1", got)
	}

	prov.mu.Lock()
	reqs := append([]ai.ChatRequest(nil), prov.requests...)
	prov.mu.Unlock()
	if len(reqs) != 1 {
		t.Fatalf("captured %d requests, want 1", len(reqs))
	}
	req := reqs[0]
	if !strings.Contains(req.System, "ALWAYS_USE_SURGICAL_EDITS") {
		t.Fatalf("system prompt missing preloaded root memory:\n%s", req.System)
	}

	// Verify persisted user message preserves PartText followed by PartContext (RuntimeContext).
	msgs, err := st.History(sid, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) < 1 || len(msgs[0].Parts) < 2 {
		t.Fatalf("unexpected persisted messages: %+v", msgs)
	}
	if msgs[0].Parts[0].Type != schema.PartText || msgs[0].Parts[0].Text != "say hello" {
		t.Fatalf("part[0] = %+v, want PartText 'say hello'", msgs[0].Parts[0])
	}
	if msgs[0].Parts[1].Type != schema.PartContext || !strings.Contains(msgs[0].Parts[1].Text, "[Runtime context at turn start]") {
		t.Fatalf("part[1] = %+v, want PartContext with [Runtime context at turn start]", msgs[0].Parts[1])
	}

	// Verify repo map was injected into the model request messages or system prompt.
	foundRepoMap := strings.Contains(req.System, "ComputeTotal")
	if !foundRepoMap {
		for _, m := range req.Messages {
			for _, pt := range m.Parts {
				if strings.Contains(pt.Text, "ComputeTotal") {
					foundRepoMap = true
					break
				}
			}
		}
	}
	if !foundRepoMap {
		t.Fatalf("preloaded repo map symbol ComputeTotal not found in request")
	}
}
