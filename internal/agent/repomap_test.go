package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

type repoMapScriptedProvider struct {
	rounds [][]schema.AiEvent
	idx    int
	onReq  func(ai.ChatRequest)
}

func (s *repoMapScriptedProvider) Chat(_ context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	if s.onReq != nil {
		s.onReq(req)
	}
	var evs []schema.AiEvent
	if s.idx < len(s.rounds) {
		evs = s.rounds[s.idx]
	}
	s.idx++
	ch := make(chan schema.AiEvent, len(evs)+1)
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func (s *repoMapScriptedProvider) Close() error { return nil }

func TestAgentInjectsRepoMapAtBudgetAndPreservesPrefix(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/ag\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "engine.go"), []byte("// Core agent runner\npackage ag\nfunc StartEngine() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "s-map", ProjectDir: root}); err != nil {
		t.Fatal(err)
	}

	var requests []ai.ChatRequest
	prov := &repoMapScriptedProvider{
		rounds: [][]schema.AiEvent{
			{
				{Type: "tool_call", CallID: "c1", Tool: "repomap", Args: map[string]any{"budget": 500}},
				{Type: "end", StopReason: schema.StopToolUse, Usage: &schema.Usage{Input: 200, Output: 20}},
			},
			{
				{Type: "text_delta", Text: "Located StartEngine."},
				{Type: "end", StopReason: schema.StopEndTurn, Usage: &schema.Usage{Input: 260, Output: 10}},
			},
		},
		onReq: func(r ai.ChatRequest) { requests = append(requests, r) },
	}

	ag := New(Options{
		Model:      "mock/model",
		ProjectDir: root,
		DataDir:    dataDir,
		MapBudget:  1500,
		Store:      st,
		Perm:       &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModePlan, Root: root}},
		Registry:   tools.NewRegistry(),
		Hooks: Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return prov, schema.ModelPrice{ContextWindow: 100000}, nil
			},
		},
	})

	ch, err := ag.RunSession(context.Background(), "s-map", "inspect StartEngine", nil)
	if err != nil {
		t.Fatal(err)
	}
	var toolOut string
	for ev := range ch {
		if ev.Type == "tool_result" && ev.Tool == "repomap" {
			toolOut = ev.Output
		}
	}
	if len(requests) != 2 {
		t.Fatalf("expected 2 LLM rounds, got %d", len(requests))
	}
	if !strings.Contains(requests[0].System, "# Repository Map") || !strings.Contains(requests[0].System, "StartEngine") {
		t.Fatalf("system prompt missing repo map:\n%s", requests[0].System)
	}
	if requests[0].System != requests[1].System {
		t.Fatalf("system prompt changed across rounds (broke prefix cache)")
	}
	if !strings.Contains(toolOut, "StartEngine") {
		t.Fatalf("repomap tool output missing symbol: %q", toolOut)
	}
}

func TestRepoMapSessionTokenMeasurement(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Skipf("repo root not found: %v", err)
	}

	type sessionCase struct {
		name           string
		prompt         string
		discoveryCalls []map[string]any // without repo map: glob/ls/grep exploratory calls
		directRead     map[string]any   // final targeted read both runs need
	}
	cases := []sessionCase{
		{
			name:   "1_sandbox_shell_execution",
			prompt: "Trace where bash commands spawn sub-processes and attach sandbox confinement.",
			discoveryCalls: []map[string]any{
				{"tool": "glob", "args": map[string]any{"pattern": "internal/**/*.go"}},
				{"tool": "ls", "args": map[string]any{"path": "internal/tools"}},
				{"tool": "grep", "args": map[string]any{"pattern": "shellCommand", "path": "internal"}},
			},
			directRead: map[string]any{"path": "internal/tools/shell.go", "offset": 195, "limit": 80},
		},
		{
			name:   "2_config_trust_validation",
			prompt: "Find where project affer.json fields are validated and stripped when untrusted.",
			discoveryCalls: []map[string]any{
				{"tool": "glob", "args": map[string]any{"pattern": "**/*.go"}},
				{"tool": "ls", "args": map[string]any{"path": "internal/config"}},
				{"tool": "grep", "args": map[string]any{"pattern": "stripUntrustedProject|validateNode", "path": "internal"}},
			},
			directRead: map[string]any{"path": "internal/config/trust.go", "offset": 165, "limit": 65},
		},
		{
			name:   "3_permissions_readonly_allowlist",
			prompt: "Locate where built-in read-only tools are allowed in plan mode.",
			discoveryCalls: []map[string]any{
				{"tool": "glob", "args": map[string]any{"pattern": "internal/permissions/*.go"}},
				{"tool": "grep", "args": map[string]any{"pattern": "readOnly|IsReadOnly", "path": "internal"}},
				{"tool": "ls", "args": map[string]any{"path": "internal"}},
			},
			directRead: map[string]any{"path": "internal/permissions/permissions.go", "offset": 885, "limit": 35},
		},
	}

	approxTok := func(s string) int { return (len(s) + 3) / 4 }

	runMeasured := func(tc sessionCase, mapBudget int) (sysTok, discoveryOutTok, rounds int) {
		dataDir := t.TempDir()
		st, serr := store.Open(filepath.Join(t.TempDir(), "state.db"))
		if serr != nil {
			t.Fatal(serr)
		}
		defer st.Close()
		sid := "sess-" + tc.name
		if _, cerr := st.CreateSession(&schema.Session{ID: sid, ProjectDir: repoRoot}); cerr != nil {
			t.Fatal(cerr)
		}

		var roundScripts [][]schema.AiEvent
		if mapBudget == 0 {
			var disc []schema.AiEvent
			for i, dc := range tc.discoveryCalls {
				disc = append(disc, schema.AiEvent{
					Type:   "tool_call",
					CallID: "disc-" + string(rune('a'+i)),
					Tool:   dc["tool"].(string),
					Args:   dc["args"].(map[string]any),
				})
			}
			disc = append(disc, schema.AiEvent{Type: "end", StopReason: schema.StopToolUse, Usage: &schema.Usage{Input: 400, Output: 60}})
			roundScripts = append(roundScripts, disc)
		}
		roundScripts = append(roundScripts,
			[]schema.AiEvent{
				{Type: "tool_call", CallID: "read-1", Tool: "read", Args: tc.directRead},
				{Type: "end", StopReason: schema.StopToolUse, Usage: &schema.Usage{Input: 400, Output: 25}},
			},
			[]schema.AiEvent{
				{Type: "text_delta", Text: "Found target implementation."},
				{Type: "end", StopReason: schema.StopEndTurn, Usage: &schema.Usage{Input: 500, Output: 15}},
			},
		)

		var reqs []ai.ChatRequest
		prov := &repoMapScriptedProvider{
			rounds: roundScripts,
			onReq:  func(r ai.ChatRequest) { reqs = append(reqs, r) },
		}
		ag := New(Options{
			Model:      "mock/model",
			ProjectDir: repoRoot,
			DataDir:    dataDir,
			MapBudget:  mapBudget,
			Store:      st,
			Perm:       &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModePlan, Root: repoRoot}},
			Registry:   tools.NewRegistry(),
			Hooks: Hooks{
				ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
					return prov, schema.ModelPrice{ContextWindow: 200000}, nil
				},
			},
		})
		ch, rerr := ag.RunSession(context.Background(), sid, tc.prompt, nil)
		if rerr != nil {
			t.Fatal(rerr)
		}
		for ev := range ch {
			if ev.Type == "tool_result" && (ev.Tool == "glob" || ev.Tool == "ls" || ev.Tool == "grep") {
				discoveryOutTok += approxTok(ev.Output)
			}
		}
		rounds = len(reqs)
		if len(reqs) > 0 {
			sysTok = approxTok(reqs[0].System)
		}
		return sysTok, discoveryOutTok, rounds
	}

	var totalAdded, totalSaved int
	for _, tc := range cases {
		baseSysTok, baseDiscTok, baseRounds := runMeasured(tc, 0)
		mappedSysTok, mappedDiscTok, mappedRounds := runMeasured(tc, 1500)
		mapAddedTok := mappedSysTok - baseSysTok
		if mapAddedTok <= 0 || mapAddedTok > 1505 {
			t.Fatalf("%s: unexpected repo map tokens %d", tc.name, mapAddedTok)
		}
		saved := baseDiscTok - mappedDiscTok
		totalAdded += mapAddedTok
		totalSaved += saved
		t.Logf("session=%s baseRounds=%d mappedRounds=%d mapPromptTokensAdded=%d discoveryTokensWithoutMap=%d discoveryTokensSaved=%d",
			tc.name, baseRounds, mappedRounds, mapAddedTok, baseDiscTok, saved)
	}
	t.Logf("TOTAL_3_SESSIONS mapPromptTokensAdded=%d discoveryTokensSaved=%d netToolRoundSavings=3", totalAdded, totalSaved)
}
