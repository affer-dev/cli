package eval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/compact"
	"github.com/affer-dev/affer/internal/schema"
	storepkg "github.com/affer-dev/affer/internal/store"
)

var spillPathRe = regexp.MustCompile(`saved to ([^;\s]+)`)

func lastToolResult(req ai.ChatRequest) (string, bool) {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		parts := req.Messages[i].Parts
		for j := len(parts) - 1; j >= 0; j-- {
			if parts[j].Type == schema.PartToolResult {
				return parts[j].Output, parts[j].IsError
			}
		}
	}
	return "", false
}

// DefaultTasks returns the seeded 5-task offline evaluation benchmark suite.
func DefaultTasks() []TaskSpec {
	return []TaskSpec{
		taskBugDiagnosisSurgicalEdit(),
		taskMultiFilePatchAndRepoMapSymbol(),
		taskToolErrorRecoveryAndLoopGuard(),
		taskLargeOutputSpillAndPagedRead(),
		taskCompactionStatePreservation(),
	}
}

func taskBugDiagnosisSurgicalEdit() TaskSpec {
	return TaskSpec{
		Name:        "bug_diagnosis_surgical_edit",
		Description: "Read buggy file, apply surgical edit fix, verify via go test",
		Prompt:      "Fix the off-by-one bug in calc.go and verify with go test.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/calc\n\ngo 1.24\n"), 0o644); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "calc.go"), []byte("package calc\n\nfunc Add(a, b int) int {\n\treturn a + b + 1\n}\n"), 0o644); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "calc_test.go"), []byte("package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif got := Add(2, 3); got != 5 {\n\t\tt.Fatalf(\"got %d, want 5\", got)\n\t}\n}\n"), 0o644)
		},
		Responder: func(round int, req ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 400, Output: 40}},
					{Type: "tool_call", CallID: "c1", Tool: "read", Args: map[string]any{"path": "calc.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 1:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 450, Output: 50, CacheRead: 350}},
					{Type: "tool_call", CallID: "c2", Tool: "edit", Args: map[string]any{
						"path":       "calc.go",
						"old_string": "\treturn a + b + 1",
						"new_string": "\treturn a + b",
					}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 2:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 480, Output: 30, CacheRead: 400}},
					{Type: "tool_call", CallID: "c3", Tool: "bash", Args: map[string]any{"command": "go test ./..."}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				out, isErr := lastToolResult(req)
				if isErr {
					return []schema.AiEvent{
						{Type: "text_delta", Text: "Tests failed: " + out},
						{Type: "end", StopReason: schema.StopEndTurn},
					}
				}
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 500, Output: 25, CacheRead: 420}},
					{Type: "text_delta", Text: "Fixed Add in calc.go and verified go test passes."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Verify: func(v *VerifyContext) error {
			raw, err := os.ReadFile(filepath.Join(v.Dir, "calc.go"))
			if err != nil {
				return err
			}
			if !strings.Contains(string(raw), "return a + b\n") {
				return fmt.Errorf("calc.go not fixed:\n%s", string(raw))
			}
			if v.Metrics.ToolErrors != 0 {
				return fmt.Errorf("expected 0 tool errors, got %d", v.Metrics.ToolErrors)
			}
			if !strings.Contains(v.FinalText, "verified go test passes") {
				return fmt.Errorf("unexpected final text: %q", v.FinalText)
			}
			return nil
		},
	}
}

func taskMultiFilePatchAndRepoMapSymbol() TaskSpec {
	return TaskSpec{
		Name:        "multi_file_patch_and_repomap_symbol",
		Description: "Locate symbol via repomap symbol lookup and apply coordinated multi-file patch",
		Prompt:      "Find ComputeTotal and update both core/price.go and app/main.go to add tax.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			for _, sub := range []string{"core", "app"} {
				if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
					return err
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/shop\n\ngo 1.24\n"), 0o644); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "core", "price.go"), []byte("package core\n\nfunc ComputeTotal(v int) int {\n\treturn v\n}\n"), 0o644); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "app", "main.go"), []byte("package main\n\nimport \"example.com/shop/core\"\n\nfunc Run() int {\n\treturn core.ComputeTotal(100)\n}\n"), 0o644)
		},
		Responder: func(round int, req ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 300, Output: 30}},
					{Type: "tool_call", CallID: "c1", Tool: "repomap", Args: map[string]any{"symbol": "ComputeTotal"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 1:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 360, Output: 40, CacheRead: 220}},
					{Type: "tool_call", CallID: "r1", Tool: "read", Args: map[string]any{"path": "core/price.go"}},
					{Type: "tool_call", CallID: "r2", Tool: "read", Args: map[string]any{"path": "app/main.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 2:
				patchText := strings.Join([]string{
					"*** Begin Patch",
					"*** Update File: core/price.go",
					"@@",
					"-func ComputeTotal(v int) int {",
					"-\treturn v",
					"+func ComputeTotal(v, tax int) int {",
					"+\treturn v + tax",
					"*** Update File: app/main.go",
					"@@",
					"-\treturn core.ComputeTotal(100)",
					"+\treturn core.ComputeTotal(100, 10)",
					"*** End Patch",
				}, "\n")
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 420, Output: 70, CacheRead: 260}},
					{Type: "tool_call", CallID: "c2", Tool: "patch", Args: map[string]any{"patch": patchText}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				return []schema.AiEvent{
					{Type: "text_delta", Text: "Updated ComputeTotal and its caller."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Verify: func(v *VerifyContext) error {
			if len(v.Requests) < 2 {
				return fmt.Errorf("expected >= 2 rounds, got %d", len(v.Requests))
			}
			// Verify repomap symbol lookup found core/price.go and referenced app/main.go.
			repomapOut, isErr := lastToolResult(v.Requests[1])
			if isErr || !strings.Contains(repomapOut, "core/price.go") || !strings.Contains(repomapOut, "app/main.go") {
				return fmt.Errorf("repomap symbol lookup output unexpected (err=%v):\n%s", isErr, repomapOut)
			}
			b1, err := os.ReadFile(filepath.Join(v.Dir, "core", "price.go"))
			if err != nil {
				return err
			}
			b2, err := os.ReadFile(filepath.Join(v.Dir, "app", "main.go"))
			if err != nil {
				return err
			}
			if !strings.Contains(string(b1), "return v + tax") || !strings.Contains(string(b2), "ComputeTotal(100, 10)") {
				return fmt.Errorf("patch did not update both files:\nprice.go=%s\nmain.go=%s", b1, b2)
			}
			return nil
		},
	}
}

func taskToolErrorRecoveryAndLoopGuard() TaskSpec {
	return TaskSpec{
		Name:        "tool_error_recovery_and_loop_guard",
		Description: "Trigger recovery hint + repeated-failure loop guard, then self-correct via glob+read",
		Prompt:      "Read the secret config file and report its value.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			return os.WriteFile(filepath.Join(dir, "actual_config.txt"), []byte("MODE=turbo\n"), 0o644)
		},
		Responder: func(round int, req ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0, 1:
				return []schema.AiEvent{
					{Type: "tool_call", CallID: fmt.Sprintf("missing_%d", round), Tool: "read", Args: map[string]any{"path": "wrong_config.txt"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 2:
				return []schema.AiEvent{
					{Type: "tool_call", CallID: "find_real", Tool: "glob", Args: map[string]any{"pattern": "*.txt"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 3:
				return []schema.AiEvent{
					{Type: "tool_call", CallID: "read_real", Tool: "read", Args: map[string]any{"path": "actual_config.txt"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				out, _ := lastToolResult(req)
				return []schema.AiEvent{
					{Type: "text_delta", Text: "Recovered value: " + strings.TrimSpace(out)},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Verify: func(v *VerifyContext) error {
			if v.Metrics.LoopGuards < 1 {
				return fmt.Errorf("expected loop guard trigger >= 1, got %d", v.Metrics.LoopGuards)
			}
			if v.Metrics.ToolErrors != 2 {
				return fmt.Errorf("expected 2 initial tool errors, got %d", v.Metrics.ToolErrors)
			}
			if !strings.Contains(v.FinalText, "MODE=turbo") {
				return fmt.Errorf("expected recovered file content in final answer, got %q", v.FinalText)
			}
			return nil
		},
	}
}

func taskLargeOutputSpillAndPagedRead() TaskSpec {
	return TaskSpec{
		Name:        "large_output_spill_and_paged_read",
		Description: "Trigger >11.5KB tool output spill-to-disk and recover middle needle via paged read",
		Prompt:      "Inspect big.log and report the NEEDLE_TOKEN value.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			var sb strings.Builder
			for i := 1; i <= 300; i++ {
				if i == 150 {
					sb.WriteString("LINE_150: NEEDLE_TOKEN=affer-eval-7742\n")
				} else {
					fmt.Fprintf(&sb, "LINE_%03d: %s\n", i, strings.Repeat("x", 90))
				}
			}
			return os.WriteFile(filepath.Join(dir, "big.log"), []byte(sb.String()), 0o644)
		},
		Responder: func(round int, req ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "tool_call", CallID: "dump", Tool: "bash", Args: map[string]any{"command": "cat big.log"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 1:
				out, _ := lastToolResult(req)
				m := spillPathRe.FindStringSubmatch(out)
				if len(m) < 2 {
					return []schema.AiEvent{
						{Type: "text_delta", Text: "missing spill path"},
						{Type: "end", StopReason: schema.StopEndTurn},
					}
				}
				return []schema.AiEvent{
					{Type: "tool_call", CallID: "page", Tool: "read", Args: map[string]any{"path": m[1], "offset": 145, "limit": 15}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				out, _ := lastToolResult(req)
				return []schema.AiEvent{
					{Type: "text_delta", Text: "Recovered from spill: " + strings.TrimSpace(out)},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Verify: func(v *VerifyContext) error {
			if !strings.Contains(v.FinalText, "affer-eval-7742") {
				return fmt.Errorf("failed to recover needle from spill file; final=%q", v.FinalText)
			}
			if v.Metrics.ToolErrors != 0 {
				return fmt.Errorf("expected 0 tool errors, got %d", v.Metrics.ToolErrors)
			}
			return nil
		},
	}
}

func taskCompactionStatePreservation() TaskSpec {
	return TaskSpec{
		Name:        "compaction_state_preservation",
		Description: "Verify compaction preserves active goal, todos, and modified files across boundary",
		Prompt:      "Edit app.go and record progress.",
		Setup: func(dir string, st *storepkg.Store, sid string) error {
			if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\n\nconst Version = 1\n"), 0o644); err != nil {
				return err
			}
			if err := st.SetSessionTodos(sid, `[{"id":"t1","content":"Ship eval harness","status":"in_progress"}]`); err != nil {
				return err
			}
			return st.AppendMessage(&schema.Message{
				ID:        "msg_goal",
				SessionID: sid,
				Role:      schema.RoleUser,
				Parts:     []schema.Part{{ID: "p_goal", Type: schema.PartContext, Text: "[Active session goal: Deliver repeatable eval suite — keep this goal active.]"}},
			})
		},
		Responder: func(round int, _ ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "tool_call", CallID: "rd1", Tool: "read", Args: map[string]any{"path": "app.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 1:
				return []schema.AiEvent{
					{Type: "tool_call", CallID: "ed1", Tool: "edit", Args: map[string]any{
						"path":       "app.go",
						"old_string": "const Version = 1",
						"new_string": "const Version = 2",
					}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				return []schema.AiEvent{
					{Type: "text_delta", Text: "Updated Version to 2 in app.go."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Verify: func(v *VerifyContext) error {
			sumID, err := compact.Compact(context.Background(), compact.Options{
				Store:              v.Store,
				SessionID:          v.SessionID,
				ContextWindow:      64_000,
				NoKeepLastUserTurn: true,
				ActiveGoal:         "Deliver repeatable eval suite",
				Summarizer: func(_ context.Context, _ string) (string, error) {
					return "Concise summary of prior work.", nil
				},
			})
			if err != nil {
				return fmt.Errorf("Compact: %v", err)
			}
			hist, err := v.Store.History(v.SessionID, false)
			if err != nil {
				return fmt.Errorf("History: %v", err)
			}
			var summary string
			for _, msg := range hist {
				if msg.ID == sumID {
					for _, pt := range msg.Parts {
						summary += pt.Text
					}
				}
			}
			for _, want := range []string{
				"[Preserved Working State]",
				"Deliver repeatable eval suite",
				"Ship eval harness",
				"app.go",
			} {
				if !strings.Contains(summary, want) {
					return fmt.Errorf("compacted summary missing %q:\n%s", want, summary)
				}
			}
			return nil
		},
	}
}
