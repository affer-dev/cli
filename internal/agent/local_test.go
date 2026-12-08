package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/local"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

func TestAgentAdaptsMapBudgetAndPromptForTightLocalModel(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/tight\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("pkg_%02d.go", i)
		body := fmt.Sprintf("package tight\nfunc ServiceHandler%02dAlpha() {}\nfunc ServiceHandler%02dBeta() {}\nfunc ServiceHandler%02dGamma() {}\n", i, i, i)
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "s-local-8k", ProjectDir: root}); err != nil {
		t.Fatal(err)
	}

	var requests []ai.ChatRequest
	prov := &repoMapScriptedProvider{
		rounds: [][]schema.AiEvent{
			{
				{Type: "tool_call", CallID: "c1", Tool: "fetch", Args: map[string]any{"url": "https://example.com"}},
				{Type: "end", StopReason: schema.StopToolUse, Usage: &schema.Usage{Input: 100, Output: 10}},
			},
			{
				{Type: "text_delta", Text: "Offline handled."},
				{Type: "end", StopReason: schema.StopEndTurn, Usage: &schema.Usage{Input: 150, Output: 5}},
			},
		},
		onReq: func(r ai.ChatRequest) { requests = append(requests, r) },
	}

	prof := local.ResolveProfile("llamacpp", "qwen2.5-coder:7b", &local.DiscoveredModel{
		Provider:      "llamacpp",
		ModelID:       "qwen2.5-coder:7b",
		ContextWindow: 8192,
	}, 1500)

	ag := New(Options{
		Model:        "llamacpp/qwen2.5-coder:7b",
		ProjectDir:   root,
		DataDir:      dataDir,
		MapBudget:    1500,
		Offline:      true,
		LocalProfile: &prof,
		Store:        st,
		Perm:         &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModeBypass, Root: root}},
		Registry:     tools.NewRegistry(),
		Hooks: Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return prov, local.ToModelPrice(prof), nil
			},
		},
	})

	ch, err := ag.RunSession(context.Background(), "s-local-8k", "check offline fetch and map budget", nil)
	if err != nil {
		t.Fatal(err)
	}
	var fetchOut string
	for ev := range ch {
		if ev.Type == "tool_result" && ev.Tool == "fetch" {
			fetchOut = ev.Output
		}
	}
	if !strings.Contains(fetchOut, "blocked in offline mode") {
		t.Fatalf("expected offline fetch denial in agent session, got %q", fetchOut)
	}
	if len(requests) == 0 {
		t.Fatal("expected at least 1 model request")
	}
	sys := requests[0].System
	if !strings.Contains(sys, "[Local model profile: qwen2.5-coder:7b]") {
		t.Fatalf("expected local model profile guidance in system prompt, got:\n%s", sys)
	}
	idx := strings.Index(sys, "# Repository Map")
	if idx < 0 {
		t.Fatalf("expected Repository Map in system prompt:\n%s", sys)
	}
	mapSlice := sys[idx:]
	if len(mapSlice) > 1900 {
		t.Fatalf("expected repo-map adapted down to <=450 tokens (~1800 chars), got %d chars:\n%s", len(mapSlice), mapSlice)
	}
	if strings.Count(mapSlice, "\n") >= 30 {
		t.Fatalf("expected map trimmed below 30 lines under 8k adaptation, got %d lines", strings.Count(mapSlice, "\n"))
	}
}
