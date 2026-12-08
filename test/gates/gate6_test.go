package gates

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/agent"
	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/hooks"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/server"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/subagents"
	"github.com/affer-dev/affer/test/mockapi"
)

// gateMockPrice gives nonzero pricing so cost math is exercised.
func gateMockPrice() schema.ModelPrice {
	return schema.ModelPrice{Input: 3, Output: 15, ContextWindow: 200000, DefaultMaxTokens: 4096}
}

// TestGate6AgentLoopEndToEnd runs the full agent loop against a real
// HTTP MockAnthropic server: tool call with args split across SSE
// chunks, tool-result feedback round, then final text; usage and cost
// must land in SQLite.
func TestGate6AgentLoopEndToEnd(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "hello.txt")
	if err := os.WriteFile(target, []byte("file body"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Round 1: tool_use with args split across two input_json_delta
	// chunks; Round 2: final text.
	argJSONBytes, err := json.Marshal(map[string]any{"path": target})
	if err != nil {
		t.Fatal(err)
	}
	argJSON := string(argJSONBytes)
	splitAt := len(`{"path":`)
	delta1, _ := json.Marshal(map[string]any{
		"type":  "content_block_delta",
		"index": 0,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": argJSON[:splitAt]},
	})
	delta2, _ := json.Marshal(map[string]any{
		"type":  "content_block_delta",
		"index": 0,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": argJSON[splitAt:]},
	})
	sc := mockapi.Scenario{Responses: []mockapi.Response{
		{Events: []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":10}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read"}}`,
			string(delta1),
			string(delta2),
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":12}}`,
			`{"type":"message_stop"}`,
		}},
		{Events: []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":25}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"The file says: file body"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`,
			`{"type":"message_stop"}`,
		}},
	}}
	mock := mockapi.MockAnthropic(sc)
	defer mock.Close()

	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "s-gate6", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1}); err != nil {
		t.Fatal(err)
	}

	provider, err := ai.NewProvider(ai.ProviderConfig{
		Type: "anthropic", Name: "mock", BaseURL: mock.URL, APIKey: "test-key",
		Models: map[string]schema.ModelPrice{"claude-test": gateMockPrice()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()

	ag := agent.New(agent.Options{
		Model:      "mock/claude-test",
		ProjectDir: dir,
		Store:      st,
		Registry:   nil, // default registry with the real read tool
		Hooks: agent.Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return provider, gateMockPrice(), nil
			},
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ch, err := ag.RunSession(ctx, "s-gate6", "read hello.txt and tell me", nil)
	if err != nil {
		t.Fatal(err)
	}
	var evs []schema.AgentEvent
	for ev := range ch {
		evs = append(evs, ev)
	}

	find := func(typ string) *schema.AgentEvent {
		for i := range evs {
			if evs[i].Type == typ {
				return &evs[i]
			}
		}
		return nil
	}
	done := find("complete")
	if done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("session did not finish with complete/done: %+v", done)
	}
	ts := find("tool_start")
	if ts == nil || ts.Tool != "read" || ts.CallID != "toolu_1" {
		t.Fatalf("missing tool_start for chunked tool call: %+v", ts)
	}
	tr := find("tool_result")
	if tr == nil || tr.IsError || !strings.Contains(tr.Output, "file body") {
		t.Fatalf("tool result wrong: %+v", tr)
	}
	var text string
	for _, e := range evs {
		if e.Type == "text_delta" {
			text += e.Text
		}
	}
	if !strings.Contains(text, "The file says: file body") {
		t.Fatalf("final round deltas = %q", text)
	}

	// Usage + cost recorded in SQLite.
	sess, err := st.GetSession("s-gate6")
	if err != nil {
		t.Fatal(err)
	}
	if sess.PromptTokens != 35 || sess.CompletionTokens != 20 {
		t.Errorf("usage rows wrong: prompt=%d completion=%d, want 35/20", sess.PromptTokens, sess.CompletionTokens)
	}
	if sess.Cost <= 0 {
		t.Errorf("cost = %v, want > 0", sess.Cost)
	}
	if sess.FinishedAt == 0 {
		t.Error("session not marked finished")
	}
	if mock.Count() != 2 {
		t.Errorf("mock received %d requests, want 2 (tool round + final round)", mock.Count())
	}
}

// fakeRunner is a scripted server.AgentRunner.
type fakeRunner struct {
	mu  sync.Mutex
	evs []schema.AgentEvent
	got []string
}

func (f *fakeRunner) RunSession(ctx context.Context, sessionID, prompt string) (<-chan schema.AgentEvent, error) {
	f.mu.Lock()
	f.got = append(f.got, sessionID+"|"+prompt)
	ch := make(chan schema.AgentEvent, len(f.evs))
	for _, e := range f.evs {
		ch <- e
	}
	close(ch)
	f.mu.Unlock()
	return ch, nil
}

// TestGate6ServerRunNDJSON exercises POST /run NDJSON streaming, auth
// and /health.
func TestGate6ServerRunNDJSON(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	fr := &fakeRunner{evs: []schema.AgentEvent{
		{Type: "user_message", Text: "hi"},
		{Type: "text_delta", Text: "hello"},
		{Type: "complete", Reason: schema.CompleteDone},
	}}
	tokenPath := filepath.Join(dir, "server-token")
	deps := server.NewServerDeps(fr, st, dir, tokenPath)
	srv := server.New(deps)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// /health needs no token.
	resp, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("/health = %d, want 200", resp.StatusCode)
	}

	// /sessions without a token → 401.
	resp, err = http.Get(ts.URL + "/sessions")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/sessions without token = %d, want 401", resp.StatusCode)
	}

	// POST /run without a token → 401.
	resp, err = http.Post(ts.URL+"/run", "application/json", strings.NewReader(`{"session_id":"s1","prompt":"p"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/run without token = %d, want 401", resp.StatusCode)
	}

	// With token: NDJSON, one JSON object per line.
	token, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	auth := "Bearer " + strings.TrimSpace(string(token))
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/run",
		strings.NewReader(`{"session_id":"sess-1","prompt":"do the thing"}`))
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("/run = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/x-ndjson" {
		t.Fatalf("Content-Type = %q, want application/x-ndjson", ct)
	}
	raw, _ := io.ReadAll(resp.Body)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d NDJSON lines, want 3: %s", len(lines), raw)
	}
	for i, l := range lines {
		var ev schema.AgentEvent
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatalf("line %d not a JSON object: %v (%s)", i, err, l)
		}
	}
	if lines[0] == "" || !strings.Contains(lines[1], "hello") {
		t.Fatalf("NDJSON content wrong: %s", raw)
	}
	if len(fr.got) != 1 || fr.got[0] != "sess-1|do the thing" {
		t.Fatalf("runner received %+v", fr.got)
	}
}

// TestGate6PlanModeBlocksEdits verifies plan mode denies mutating tools,
// both via the permissions engine directly and through the agent loop.
func TestGate6PlanModeBlocksEdits(t *testing.T) {
	// Direct engine evaluation.
	eng := &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModePlan}}
	dec := eng.Evaluate(permissions.ToolCall{
		Tool: "write_file", Args: map[string]any{"path": "x.txt", "content": "hi"},
	}, "preview")
	if dec.Tier != permissions.TierDeny {
		t.Fatalf("plan mode write_file = %v/%s, want deny", dec.Tier, dec.Reason)
	}
	decRead := eng.Evaluate(permissions.ToolCall{Tool: "read", Args: map[string]any{"path": "x.txt"}}, "")
	if decRead.Tier == permissions.TierDeny {
		t.Fatalf("plan mode must not deny read-only: %+v", decRead)
	}

	// Through the agent loop: a bash (mutating) call is denied and the
	// session completes with permission_denied.
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.CreateSession(&schema.Session{ID: "s-plan", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})

	fp := &scriptedProvider{}
	fp.scripts = [][]schema.AiEvent{{
		{Type: "tool_call", CallID: "c1", Tool: "bash", Args: map[string]any{"command": "rm -rf /tmp/nope"}},
		{Type: "end", StopReason: schema.StopToolUse},
	}}
	ag := agent.New(agent.Options{
		Model: "test/model-1", ProjectDir: dir, Store: st,
		Hooks: agent.Hooks{ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) { return fp, gateMockPrice(), nil }},
		Perm:  &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModePlan}},
	})
	ch, err := ag.RunSession(context.Background(), "s-plan", "delete things", nil)
	if err != nil {
		t.Fatal(err)
	}
	var toolResult, complete *schema.AgentEvent
	for ev := range ch {
		switch ev.Type {
		case "tool_result":
			e := ev
			toolResult = &e
		case "complete":
			e := ev
			complete = &e
		}
	}
	if toolResult == nil || !toolResult.IsError || !strings.Contains(toolResult.Output, "[permission denied]") {
		t.Fatalf("plan mode did not block tool: %+v", toolResult)
	}
	if complete == nil || complete.Reason != schema.CompletionReason("permission_denied") {
		t.Fatalf("complete reason = %+v, want permission_denied", complete)
	}
}

// scriptedProvider replays scripted AiEvent slices (mirrors the fake
// provider used in internal/agent tests).
type scriptedProvider struct {
	mu      sync.Mutex
	scripts [][]schema.AiEvent
	call    int
}

func (f *scriptedProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	f.mu.Lock()
	i := f.call
	f.call++
	scripts := append([][]schema.AiEvent(nil), f.scripts...)
	f.mu.Unlock()
	ch := make(chan schema.AiEvent, 8)
	if i >= len(scripts) {
		ch <- schema.AiEvent{Type: "end", StopReason: schema.StopEndTurn}
		close(ch)
		return ch, nil
	}
	for _, ev := range scripts[i] {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func (f *scriptedProvider) Close() error { return nil }

// TestGate6PreToolUseExit2Hook blocks a tool call via a real shell hook
// script that exits 2, both directly via hooks.Dispatch and through the
// agent loop.
func TestGate6PreToolUseExit2Hook(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "block.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'no tools for you'\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Direct dispatch.
	dec := hooks.Dispatch(context.Background(),
		[]hooks.Hook{{Event: hooks.PreToolUse, ToolName: "write_file", Command: script}},
		hooks.PreToolUse,
		hooks.Payload{Event: "PreToolUse", ToolName: "write_file", Args: map[string]any{"path": "x.txt"}},
		dir)
	if dec == nil || !dec.Blocked {
		t.Fatalf("exit-2 hook did not block: %+v", dec)
	}
	if !strings.Contains(dec.Reason, "no tools for you") {
		t.Errorf("block reason = %q, want hook stdout", dec.Reason)
	}

	// Non-matching tool name must not run the hook.
	dec2 := hooks.Dispatch(context.Background(),
		[]hooks.Hook{{Event: hooks.PreToolUse, ToolName: "^read$", Command: script}},
		hooks.PreToolUse,
		hooks.Payload{Event: "PreToolUse", ToolName: "bash"}, dir)
	if dec2 != nil && dec2.Blocked {
		t.Fatalf("hook ran for non-matching tool: %+v", dec2)
	}

	// Through the agent loop.
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.CreateSession(&schema.Session{ID: "s-hook", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})
	fp := &scriptedProvider{}
	fp.scripts = [][]schema.AiEvent{
		{
			{Type: "tool_call", CallID: "c1", Tool: "write_file", Args: map[string]any{"path": "x.txt", "content": "hi"}},
			{Type: "end", StopReason: schema.StopToolUse},
		},
		{
			{Type: "text_delta", Text: "blocked, sorry"},
			{Type: "usage", Usage: &schema.Usage{Input: 10, Output: 2}},
			{Type: "end", StopReason: schema.StopEndTurn},
		},
	}
	perm := &permissions.Engine{
		Cfg: permissions.Config{Mode: permissions.ModeBypass},
	}
	ag := agent.New(agent.Options{
		Model: "test/model-1", ProjectDir: dir, Store: st, Perm: perm,
		Hooks:      agent.Hooks{ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) { return fp, gateMockPrice(), nil }},
		ShellHooks: []hooks.Hook{{Event: hooks.PreToolUse, ToolName: "write_file", Command: script}},
	})
	ch, err := ag.RunSession(context.Background(), "s-hook", "write a file", nil)
	if err != nil {
		t.Fatal(err)
	}
	var toolResult *schema.AgentEvent
	for ev := range ch {
		if ev.Type == "tool_result" {
			e := ev
			toolResult = &e
		}
	}
	if toolResult == nil || !toolResult.IsError || !strings.Contains(toolResult.Output, "PreToolUse Hook Blocked") {
		t.Fatalf("agent loop did not surface hook block: %+v", toolResult)
	}
	if _, err := os.Stat(filepath.Join(dir, "x.txt")); !os.IsNotExist(err) {
		t.Errorf("blocked tool still wrote the file")
	}
}

// TestGate6SubagentDefinitions loads a custom .md subagent definition
// and verifies the builtin task agent restricts tools to read-only.
func TestGate6SubagentDefinitions(t *testing.T) {
	b := subagents.Builtin()
	if b.Name != "task" || b.Source != "builtin" {
		t.Fatalf("builtin = %+v", b)
	}
	banned := map[string]bool{"write_file": true, "edit": true, "patch": true, "bash": true, "write": true, "fetch": true}
	if len(b.Tools) == 0 {
		t.Fatal("builtin task agent exposes no tools")
	}
	for _, tool := range b.Tools {
		if banned[tool] {
			t.Errorf("builtin task agent exposes mutating tool %q", tool)
		}
	}

	userDir := filepath.Join(t.TempDir(), "agents")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: researcher\ndescription: deep research subagent\ntools: read, glob, grep\nmaxRounds: 7\n---\nYou are a researcher."
	if err := os.WriteFile(filepath.Join(userDir, "researcher.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}
	defs := subagents.LoadAll(userDir, t.TempDir())
	found := false
	for _, d := range defs {
		if d.Name == "researcher" {
			found = true
			if d.Description != "deep research subagent" || len(d.Tools) != 3 || d.MaxRounds != 7 || d.Source != "user" {
				t.Errorf("custom definition parsed wrong: %+v", d)
			}
			if !strings.Contains(d.System, "You are a researcher.") {
				t.Errorf("system body lost: %q", d.System)
			}
		}
	}
	if !found {
		t.Fatal("custom .md subagent definition did not load")
	}
	if d, ok := subagents.Get(userDir, t.TempDir(), "researcher"); !ok || d.Name != "researcher" {
		t.Fatal("Get(researcher) failed")
	}
	if _, ok := subagents.Get(userDir, t.TempDir(), "task"); !ok {
		t.Fatal("builtin task not returned by Get")
	}
}
