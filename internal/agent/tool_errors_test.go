package agent

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/schema"
	storepkg "github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

func TestClassifyToolErrorCategories(t *testing.T) {
	cases := []struct {
		name        string
		tool        string
		output      string
		denied      bool
		invalidArgs bool
		wantKind    toolErrorKind
		wantHint    bool
	}{
		{"invalid_json", "read", "invalid JSON arguments for read", false, true, errKindInvalidArgs, true},
		{"perm_denied", "bash", "[permission denied]: blocked", true, false, errKindPermissionDenied, true},
		{"not_found", "read", "open missing.go: no such file or directory", false, false, errKindNotFound, true},
		{"edit_file_not_found", "edit", "file not found: missing.go", false, false, errKindNotFound, true},
		{"patch_no_such_file", "patch", "open missing.go: no such file or directory", false, false, errKindNotFound, true},
		{"edit_mismatch", "edit", "old_string not found in main.go", false, false, errKindEditMismatch, true},
		{"patch_stale", "patch", "file modified since last read (stale)", false, false, errKindEditMismatch, true},
		{"timeout", "bash", "command timed out after 120s", false, false, errKindTimeout, true},
		{"generic", "bash", "exit status 1", false, false, errKindOther, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, hint := classifyToolError(tc.tool, tc.output, tc.denied, tc.invalidArgs)
			if kind != tc.wantKind {
				t.Fatalf("kind = %q, want %q", kind, tc.wantKind)
			}
			if (hint != "") != tc.wantHint {
				t.Fatalf("hint = %q, wantHint=%v", hint, tc.wantHint)
			}
		})
	}
}

func TestAnnotateToolFailureLoopGuardAndResets(t *testing.T) {
	st := &sessionRunState{}
	call1 := execResult{
		tool:          "read",
		canonicalArgs: `{"path":"missing.go"}`,
		output:        "open missing.go: no such file or directory",
		isError:       true,
	}

	// 1st failure: recovery hint, no loop guard.
	out1 := annotateToolFailure(st, call1)
	if !strings.Contains(out1, "[recovery hint:") {
		t.Fatalf("1st failure missing recovery hint: %q", out1)
	}
	if strings.Contains(out1, "[loop guard:") {
		t.Fatalf("1st failure unexpectedly triggered loop guard: %q", out1)
	}

	// 2nd identical failure: loop guard fires.
	out2 := annotateToolFailure(st, call1)
	if !strings.Contains(out2, "[loop guard:") || !strings.Contains(out2, "repeated 2 times") {
		t.Fatalf("2nd identical failure missing loop guard: %q", out2)
	}

	// Changed args: resets streak to 1.
	callOther := execResult{
		tool:          "read",
		canonicalArgs: `{"path":"other_missing.go"}`,
		output:        "open other_missing.go: no such file or directory",
		isError:       true,
	}
	out3 := annotateToolFailure(st, callOther)
	if strings.Contains(out3, "[loop guard:") {
		t.Fatalf("changed args should reset streak, got: %q", out3)
	}
	if st.sameFailStreak != 1 {
		t.Fatalf("sameFailStreak = %d, want 1", st.sameFailStreak)
	}

	// Success resets streak completely.
	_ = annotateToolFailure(st, execResult{tool: "read", canonicalArgs: `{"path":"ok.go"}`, output: "ok", isError: false})
	if st.sameFailStreak != 0 || st.lastFailKey != "" {
		t.Fatalf("success did not reset fail state: streak=%d key=%q", st.sameFailStreak, st.lastFailKey)
	}

	// Repeating callOther after success starts at streak 1 (no loop guard).
	out4 := annotateToolFailure(st, callOther)
	if strings.Contains(out4, "[loop guard:") {
		t.Fatalf("failure after success should not trigger loop guard: %q", out4)
	}
}

type scriptedLoopProvider struct {
	mu       sync.Mutex
	requests []ai.ChatRequest
}

func (p *scriptedLoopProvider) Name() string { return "scripted" }
func (p *scriptedLoopProvider) Close() error { return nil }
func (p *scriptedLoopProvider) Chat(_ context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	p.mu.Lock()
	round := len(p.requests)
	p.requests = append(p.requests, req)
	p.mu.Unlock()

	ch := make(chan schema.AiEvent, 8)
	switch round {
	case 0, 1:
		ch <- schema.AiEvent{
			Type:   "tool_call",
			CallID: "call_" + string(rune('a'+round)),
			Tool:   "read",
			Args:   map[string]any{"path": "does_not_exist.go"},
		}
		ch <- schema.AiEvent{Type: "done", StopReason: schema.StopToolUse}
	default:
		ch <- schema.AiEvent{Type: "text_delta", Text: "Changed approach."}
		ch <- schema.AiEvent{Type: "done", StopReason: schema.StopEndTurn}
	}
	close(ch)
	return ch, nil
}

func TestAgentLoopGuardEndToEnd(t *testing.T) {
	dir := t.TempDir()
	st, err := storepkg.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sid := "sess_loop_guard"
	if _, err := st.CreateSession(&schema.Session{
		ID:         sid,
		Title:      "loop guard test",
		ProjectDir: dir,
		Model:      "scripted/model",
	}); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedLoopProvider{}
	ag := New(Options{
		Store:      st,
		Registry:   tools.NewRegistry(),
		ProjectDir: dir,
		Model:      "scripted/model",
		Hooks: Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return prov, schema.ModelPrice{ContextWindow: 64000, DefaultMaxTokens: 4096}, nil
			},
		},
	})

	ch, err := ag.RunSession(context.Background(), sid, "read does_not_exist.go", nil)
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}

	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.requests) < 3 {
		t.Fatalf("expected 3 provider rounds, got %d", len(prov.requests))
	}

	// Collect all tool_result outputs sent to the model on the final round.
	var toolOutputs []string
	for _, msg := range prov.requests[2].Messages {
		for _, part := range msg.Parts {
			if part.Type == schema.PartToolResult {
				toolOutputs = append(toolOutputs, part.Output)
			}
		}
	}
	if len(toolOutputs) != 2 {
		t.Fatalf("expected 2 tool_result parts in history, got %d: %v", len(toolOutputs), toolOutputs)
	}
	if !strings.Contains(toolOutputs[0], "[recovery hint:") {
		t.Errorf("round 1 tool_result missing recovery hint: %q", toolOutputs[0])
	}
	if !strings.Contains(toolOutputs[1], "[loop guard:") {
		t.Errorf("round 2 tool_result missing loop guard: %q", toolOutputs[1])
	}
}

func TestClassifyToolErrorContextAwareHints(t *testing.T) {
	cases := []struct {
		name         string
		tool         string
		output       string
		wantKind     toolErrorKind
		wantContains string
	}{
		{
			name:         "not_found_without_suggestions",
			tool:         "read",
			output:       "open missing.go: no such file or directory",
			wantKind:     errKindNotFound,
			wantContains: "Verify the path with ls or glob",
		},
		{
			name:         "not_found_with_did_you_mean",
			tool:         "read",
			output:       "open src/calc.go: no such file or directory\nDid you mean: pkg/math/calc.go?",
			wantKind:     errKindNotFound,
			wantContains: "Retry directly with one of the suggested paths above",
		},
		{
			name:         "not_found_with_available_in",
			tool:         "ls",
			output:       "stat src/missing: no such file or directory\nAvailable in .: README.md, pkg/",
			wantKind:     errKindNotFound,
			wantContains: "Retry directly with one of the suggested paths above",
		},
		{
			name:         "edit_mismatch_without_inline_lines",
			tool:         "edit",
			output:       "old_string not found in main.go",
			wantKind:     errKindEditMismatch,
			wantContains: "Re-read the target file",
		},
		{
			name:         "edit_mismatch_with_nearest_lines",
			tool:         "edit",
			output:       "old_string not found in main.go\nNearest lines in main.go:\n  10: func main() {",
			wantKind:     errKindEditMismatch,
			wantContains: "Use the exact lines shown above",
		},
		{
			name:         "patch_mismatch_with_nearest_region",
			tool:         "patch",
			output:       "patch hunk 1 context not found in calc.go\nnearest region in calc.go:\n  8: func Compute()",
			wantKind:     errKindEditMismatch,
			wantContains: "Use the exact lines shown above",
		},
		{
			name:         "edit_mismatch_with_near_match_at_line",
			tool:         "edit",
			output:       "old_string not found\nNear match at line 12: return 42",
			wantKind:     errKindEditMismatch,
			wantContains: "Use the exact lines shown above",
		},
		{
			name:         "edit_mismatch_with_closest",
			tool:         "edit",
			output:       "old_string not found\nClosest match: func Foo()",
			wantKind:     errKindEditMismatch,
			wantContains: "Use the exact lines shown above",
		},
		{
			name:         "stale_file_always_requires_reread",
			tool:         "patch",
			output:       "file modified since last read (stale)\nnearest region in calc.go:\n  8: func Compute()",
			wantKind:     errKindEditMismatch,
			wantContains: "Re-read the target file",
		},
		{
			name:         "unread_file_always_requires_reread",
			tool:         "patch",
			output:       "update file: calc.go: file has not been read in this session; read it before editing",
			wantKind:     errKindEditMismatch,
			wantContains: "Re-read the target file",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, hint := classifyToolError(tc.tool, tc.output, false, false)
			if kind != tc.wantKind {
				t.Fatalf("kind = %q, want %q", kind, tc.wantKind)
			}
			if !strings.Contains(hint, tc.wantContains) {
				t.Fatalf("hint = %q, want substring %q", hint, tc.wantContains)
			}
		})
	}
}
