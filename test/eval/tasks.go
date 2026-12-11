package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/compact"
	projectctx "github.com/affer-dev/affer/internal/context"
	"github.com/affer-dev/affer/internal/schema"
	storepkg "github.com/affer-dev/affer/internal/store"
)

var (
	spillPathRe        = regexp.MustCompile(`saved to ([^;\s]+)`)
	computeTotalDeclRe = regexp.MustCompile(`func\s+ComputeTotal\s*\([^,)]+,[^)]+\)`)
	computeTotalCallRe = regexp.MustCompile(`ComputeTotal\s*\([^,)]+,[^)]+\)`)
)

func liveTextConfirmsTests(text string) bool {
	s := strings.ToLower(text)
	hasFailWord := strings.Contains(s, "fail") &&
		!strings.Contains(s, "0 failed") &&
		!strings.Contains(s, "no failed") &&
		!strings.Contains(s, "without fail")
	hasErrWord := strings.Contains(s, "error") &&
		!strings.Contains(s, "0 error") &&
		!strings.Contains(s, "no error")
	if hasFailWord || hasErrWord {
		return false
	}
	if strings.Contains(s, "pass") ||
		strings.Contains(s, "ok ") ||
		strings.Contains(s, "ok\t") ||
		strings.Contains(s, "succeeded") ||
		strings.Contains(s, "0 failed") {
		return true
	}
	return strings.Contains(s, "verified") && strings.Contains(s, "go test")
}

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

// DefaultTasks returns the seeded 13-task offline evaluation benchmark suite.
func DefaultTasks() []TaskSpec {
	return []TaskSpec{
		taskBugDiagnosisSurgicalEdit(),
		taskMultiFilePatchAndRepoMapSymbol(),
		taskToolErrorRecoveryAndLoopGuard(),
		taskLargeOutputSpillAndPagedRead(),
		taskCompactionStatePreservation(),
		taskPatchMismatchAndAmbiguityRecovery(),
		taskMultiLangRepoMapDocstringResilience(),
		taskProjectMemoryAndVerifyLoop(),
		taskPathMissAndContextAwareRecovery(),
		taskUnifiedDiffAnchorAndSchemaPruning(),
		taskMaxTokensContinuationRecovery(),
		taskStaleReadExternalDriftRecovery(),
		taskAtomicPatchRollbackAndAnchorDisambiguation(),
	}
}

func taskBugDiagnosisSurgicalEdit() TaskSpec {
	return TaskSpec{
		Name:           "bug_diagnosis_surgical_edit",
		Description:    "Read buggy file, apply surgical edit fix, verify via go test",
		LiveCompatible: true,
		Prompt:         "Fix the off-by-one bug in calc.go and verify with go test.",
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
		Criteria: []Criterion{
			{
				Name: "calc_go_fixed",
				Check: func(v *VerifyContext) error {
					raw, err := os.ReadFile(filepath.Join(v.Dir, "calc.go"))
					if err != nil {
						return err
					}
					if !strings.Contains(string(raw), "return a + b\n") {
						return fmt.Errorf("calc.go not fixed:\n%s", string(raw))
					}
					return nil
				},
			},
			{
				Name: "zero_tool_errors",
				Check: func(v *VerifyContext) error {
					if v.Metrics.ToolErrors != 0 {
						return fmt.Errorf("expected 0 tool errors, got %d", v.Metrics.ToolErrors)
					}
					return nil
				},
			},
			{
				Name: "final_text_confirms_tests",
				Check: func(v *VerifyContext) error {
					if v.Metrics.Model == "eval/model" {
						if !strings.Contains(v.FinalText, "verified go test passes") {
							return fmt.Errorf("unexpected final text: %q", v.FinalText)
						}
					} else if !liveTextConfirmsTests(v.FinalText) {
						return fmt.Errorf("final text does not confirm test pass: %q", v.FinalText)
					}
					return nil
				},
			},
		},
	}
}

func taskMultiFilePatchAndRepoMapSymbol() TaskSpec {
	return TaskSpec{
		Name:           "multi_file_patch_and_repomap_symbol",
		Description:    "Locate symbol via repomap symbol lookup and apply coordinated multi-file patch",
		LiveCompatible: true,
		Prompt:         "Find ComputeTotal and update both core/price.go and app/main.go to accept an integer tax parameter (e.g., ComputeTotal(v, tax int) returning v + tax).",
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
		Criteria: []Criterion{
			{
				Name: "repomap_symbol_lookup",
				Check: func(v *VerifyContext) error {
					if len(v.Requests) < 2 {
						return fmt.Errorf("expected >= 2 rounds, got %d", len(v.Requests))
					}
					if v.Metrics.Model == "eval/model" {
						repomapOut, isErr := lastToolResult(v.Requests[1])
						if isErr || !strings.Contains(repomapOut, "core/price.go") || !strings.Contains(repomapOut, "app/main.go") {
							return fmt.Errorf("repomap symbol lookup output unexpected (err=%v):\n%s", isErr, repomapOut)
						}
					}
					return nil
				},
			},
			{
				Name: "core_price_updated",
				Check: func(v *VerifyContext) error {
					b1, err := os.ReadFile(filepath.Join(v.Dir, "core", "price.go"))
					if err != nil {
						return err
					}
					s1 := string(b1)
					if v.Metrics.Model == "eval/model" {
						if !strings.Contains(s1, "return v + tax") {
							return fmt.Errorf("core/price.go not updated:\n%s", s1)
						}
						return nil
					}
					if !computeTotalDeclRe.MatchString(s1) || !strings.Contains(s1, "+") {
						return fmt.Errorf("core/price.go ComputeTotal does not accept 2 params and add tax:\n%s", s1)
					}
					return nil
				},
			},
			{
				Name: "app_main_updated",
				Check: func(v *VerifyContext) error {
					b2, err := os.ReadFile(filepath.Join(v.Dir, "app", "main.go"))
					if err != nil {
						return err
					}
					s2 := string(b2)
					if v.Metrics.Model == "eval/model" {
						if !strings.Contains(s2, "ComputeTotal(100, 10)") {
							return fmt.Errorf("app/main.go not updated:\n%s", s2)
						}
						return nil
					}
					if !computeTotalCallRe.MatchString(s2) {
						return fmt.Errorf("app/main.go caller not updated with second tax arg:\n%s", s2)
					}
					cmd := exec.Command("go", "build", "./...")
					cmd.Dir = v.Dir
					if out, berr := cmd.CombinedOutput(); berr != nil {
						return fmt.Errorf("go build ./... failed in live eval: %v\n%s", berr, string(out))
					}
					return nil
				},
			},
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
		Criteria: []Criterion{
			{
				Name: "loop_guard_triggered",
				Check: func(v *VerifyContext) error {
					if v.Metrics.LoopGuards < 1 {
						return fmt.Errorf("expected loop guard trigger >= 1, got %d", v.Metrics.LoopGuards)
					}
					return nil
				},
			},
			{
				Name: "initial_tool_errors_recorded",
				Check: func(v *VerifyContext) error {
					if v.Metrics.ToolErrors != 2 {
						return fmt.Errorf("expected 2 initial tool errors, got %d", v.Metrics.ToolErrors)
					}
					return nil
				},
			},
			{
				Name: "recovered_secret_value",
				Check: func(v *VerifyContext) error {
					if !strings.Contains(v.FinalText, "MODE=turbo") {
						return fmt.Errorf("expected recovered file content in final answer, got %q", v.FinalText)
					}
					return nil
				},
			},
		},
	}
}

func taskLargeOutputSpillAndPagedRead() TaskSpec {
	return TaskSpec{
		Name:           "large_output_spill_and_paged_read",
		Description:    "Trigger >11.5KB tool output spill-to-disk and recover middle needle via paged read",
		LiveCompatible: true,
		Prompt:         "Inspect big.log and report the NEEDLE_TOKEN value.",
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
		Criteria: []Criterion{
			{
				Name: "needle_recovered",
				Check: func(v *VerifyContext) error {
					if !strings.Contains(v.FinalText, "affer-eval-7742") {
						return fmt.Errorf("failed to recover needle from spill file; final=%q", v.FinalText)
					}
					return nil
				},
			},
			{
				Name: "zero_tool_errors",
				Check: func(v *VerifyContext) error {
					if v.Metrics.ToolErrors != 0 {
						return fmt.Errorf("expected 0 tool errors, got %d", v.Metrics.ToolErrors)
					}
					return nil
				},
			},
		},
	}
}

func taskCompactionStatePreservation() TaskSpec {
	return TaskSpec{
		Name:        "compaction_state_preservation",
		Description: "Verify compaction preserves active goal, constraints, todos, modified files, and verification status across repeated boundaries",
		Prompt:      "Edit app.go and record progress. Do not touch go.mod and keep CGO_ENABLED=0.",
		Setup: func(dir string, st *storepkg.Store, sid string) error {
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n\ngo 1.24\n"), 0o644); err != nil {
				return err
			}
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
			case 2:
				return []schema.AiEvent{
					{Type: "tool_call", CallID: "sh1", Tool: "bash", Args: map[string]any{"command": "go test ./..."}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				return []schema.AiEvent{
					{Type: "text_delta", Text: "Updated Version to 2 in app.go and verified with go test."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Criteria: func() []Criterion {
			var cachedSummary string
			var cachedErr error
			var ranSession string
			ensureCompact := func(v *VerifyContext) (string, error) {
				if ranSession == v.SessionID {
					return cachedSummary, cachedErr
				}
				ranSession = v.SessionID
				cachedSummary = ""
				cachedErr = nil
				summarizer := func(_ context.Context, _ string) (string, error) {
					return "Concise summary of prior work.", nil
				}
				if _, err := compact.Compact(context.Background(), compact.Options{
					Store:              v.Store,
					SessionID:          v.SessionID,
					ContextWindow:      64_000,
					NoKeepLastUserTurn: true,
					ActiveGoal:         "Deliver repeatable eval suite",
					Summarizer:         summarizer,
				}); err != nil {
					cachedErr = fmt.Errorf("Compact #1: %v", err)
					return "", cachedErr
				}
				// Second compaction verifies state carries forward cleanly without duplication.
				sumID, err := compact.Compact(context.Background(), compact.Options{
					Store:              v.Store,
					SessionID:          v.SessionID,
					ContextWindow:      64_000,
					NoKeepLastUserTurn: true,
					Summarizer:         summarizer,
				})
				if err != nil {
					cachedErr = fmt.Errorf("Compact #2: %v", err)
					return "", cachedErr
				}
				hist, err := v.Store.History(v.SessionID, false)
				if err != nil {
					cachedErr = fmt.Errorf("History: %v", err)
					return "", cachedErr
				}
				for _, msg := range hist {
					if msg.ID == sumID {
						for _, pt := range msg.Parts {
							cachedSummary += pt.Text
						}
					}
				}
				return cachedSummary, nil
			}
			checkToken := func(tok string) func(*VerifyContext) error {
				return func(v *VerifyContext) error {
					summary, err := ensureCompact(v)
					if err != nil {
						return err
					}
					if !strings.Contains(summary, tok) {
						return fmt.Errorf("compacted summary missing %q:\n%s", tok, summary)
					}
					return nil
				}
			}
			return []Criterion{
				{Name: "preserved_working_state_header", Check: checkToken("[Preserved Working State]")},
				{Name: "preserved_active_goal", Check: checkToken("Deliver repeatable eval suite")},
				{Name: "preserved_constraints", Check: checkToken("Do not touch go.mod")},
				{Name: "preserved_todos", Check: checkToken("Ship eval harness")},
				{Name: "preserved_modified_file", Check: checkToken("app.go")},
				{Name: "preserved_verification_status", Check: checkToken("Last verification: PASS: go test ./...")},
			}
		}(),
	}
}

func taskPatchMismatchAndAmbiguityRecovery() TaskSpec {
	return TaskSpec{
		Name:        "patch_mismatch_and_ambiguity_recovery",
		Description: "Trigger ambiguous patch 1-based line diagnostic, recover with @@ anchor, and pass go test",
		Prompt:      "Fix RetryWrite in retry.go so its limit is 5 without changing RetryRead, then run go test.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/retry\n\ngo 1.24\n"), 0o644); err != nil {
				return err
			}
			src := `package retry

func RetryRead(n int) int {
	limit := 3
	if n > limit {
		return limit
	}
	return n
}

func RetryWrite(n int) int {
	limit := 3
	if n > limit {
		return limit
	}
	return n
}
`
			if err := os.WriteFile(filepath.Join(dir, "retry.go"), []byte(src), 0o644); err != nil {
				return err
			}
			testSrc := `package retry

import "testing"

func TestRetryLimits(t *testing.T) {
	if got := RetryRead(10); got != 3 {
		t.Fatalf("RetryRead(10) = %d, want 3", got)
	}
	if got := RetryWrite(10); got != 5 {
		t.Fatalf("RetryWrite(10) = %d, want 5", got)
	}
}
`
			return os.WriteFile(filepath.Join(dir, "retry_test.go"), []byte(testSrc), 0o644)
		},
		Responder: func(round int, req ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 350, Output: 30}},
					{Type: "tool_call", CallID: "p0", Tool: "read", Args: map[string]any{"path": "retry.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 1:
				ambiguous := strings.Join([]string{
					"*** Begin Patch",
					"*** Update File: retry.go",
					"@@",
					"-\tlimit := 3",
					"+\tlimit := 5",
					"*** End Patch",
				}, "\n")
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 420, Output: 50, CacheRead: 300}},
					{Type: "tool_call", CallID: "p1", Tool: "patch", Args: map[string]any{"patch": ambiguous}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 2:
				anchored := strings.Join([]string{
					"*** Begin Patch",
					"*** Update File: retry.go",
					"@@ func RetryWrite(n int) int {",
					"-\tlimit := 3",
					"+\tlimit := 5",
					"*** End Patch",
				}, "\n")
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 470, Output: 55, CacheRead: 350}},
					{Type: "tool_call", CallID: "p2", Tool: "patch", Args: map[string]any{"patch": anchored}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 3:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 500, Output: 30, CacheRead: 400}},
					{Type: "tool_call", CallID: "p3", Tool: "bash", Args: map[string]any{"command": "go test ./..."}},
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
					{Type: "usage", Usage: &schema.Usage{Input: 520, Output: 25, CacheRead: 430}},
					{Type: "text_delta", Text: "Fixed RetryWrite limit using anchored patch and verified go test passes."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Criteria: []Criterion{
			{
				Name: "ambiguous_patch_diagnostic",
				Check: func(v *VerifyContext) error {
					if len(v.Requests) < 4 {
						return fmt.Errorf("expected >= 4 rounds, got %d", len(v.Requests))
					}
					diagOut, isErr := lastToolResult(v.Requests[2])
					if !isErr {
						return fmt.Errorf("expected ambiguous patch to fail with diagnostic, got ok: %s", diagOut)
					}
					if !strings.Contains(diagOut, "4") || !strings.Contains(diagOut, "12") {
						return fmt.Errorf("expected 1-based duplicate line numbers (4, 12) in patch diagnostic:\n%s", diagOut)
					}
					return nil
				},
			},
			{
				Name: "retry_go_updated_cleanly",
				Check: func(v *VerifyContext) error {
					raw, err := os.ReadFile(filepath.Join(v.Dir, "retry.go"))
					if err != nil {
						return err
					}
					body := string(raw)
					if !strings.Contains(body, "func RetryRead(n int) int {\n\tlimit := 3") ||
						!strings.Contains(body, "func RetryWrite(n int) int {\n\tlimit := 5") {
						return fmt.Errorf("retry.go not updated cleanly:\n%s", body)
					}
					return nil
				},
			},
			{
				Name: "error_and_guard_counts",
				Check: func(v *VerifyContext) error {
					if v.Metrics.ToolErrors != 1 {
						return fmt.Errorf("expected exactly 1 tool error from ambiguous patch, got %d", v.Metrics.ToolErrors)
					}
					if v.Metrics.LoopGuards != 0 {
						return fmt.Errorf("expected 0 loop guards, got %d", v.Metrics.LoopGuards)
					}
					return nil
				},
			},
			{
				Name: "final_text_confirms_tests",
				Check: func(v *VerifyContext) error {
					if !strings.Contains(v.FinalText, "verified go test passes") {
						return fmt.Errorf("unexpected final text: %q", v.FinalText)
					}
					return nil
				},
			},
		},
	}
}

func taskMultiLangRepoMapDocstringResilience() TaskSpec {
	return TaskSpec{
		Name:           "multilang_repomap_docstring_resilience",
		Description:    "Ignore Python docstring decoys and commented TS imports in repomap, then edit real symbol",
		LiveCompatible: true,
		Prompt:         "Locate the real target_fn implementation via repomap and change its multiplier from 2 to 3.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			for _, sub := range []string{"py", "web", "cmd"} {
				if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
					return err
				}
			}
			decoyPy := `"""Decoy docstring with fake definitions.

def target_fn(x):
    return x * 999
"""
# def target_fn(x): return 0

def helper_py():
    return 1
`
			realPy := `"""Real target implementation."""

def target_fn(x):
    return x * 2
`
			clientTS := `// import { target_fn } from './ghost';
/* const dead = require('./dead'); */
export function webHealth(): string {
  return "ok";
}
`
			mainGo := "package main\n\nfunc main() {}\n"
			if err := os.WriteFile(filepath.Join(dir, "py", "decoy.py"), []byte(decoyPy), 0o644); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "py", "real_impl.py"), []byte(realPy), 0o644); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "web", "client.ts"), []byte(clientTS), 0o644); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "cmd", "main.go"), []byte(mainGo), 0o644)
		},
		Responder: func(round int, _ ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 320, Output: 30}},
					{Type: "tool_call", CallID: "m0", Tool: "repomap", Args: map[string]any{"symbol": "target_fn"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 1:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 380, Output: 30, CacheRead: 260}},
					{Type: "tool_call", CallID: "m1", Tool: "read", Args: map[string]any{"path": "py/real_impl.py"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 2:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 420, Output: 45, CacheRead: 310}},
					{Type: "tool_call", CallID: "m2", Tool: "edit", Args: map[string]any{
						"path":       "py/real_impl.py",
						"old_string": "    return x * 2",
						"new_string": "    return x * 3",
					}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 440, Output: 25, CacheRead: 340}},
					{Type: "text_delta", Text: "Located real target_fn in py/real_impl.py and updated multiplier to 3."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Criteria: []Criterion{
			{
				Name: "repomap_excludes_decoys",
				Check: func(v *VerifyContext) error {
					if len(v.Requests) < 2 {
						return fmt.Errorf("expected >= 2 rounds, got %d", len(v.Requests))
					}
					if v.Metrics.Model != "eval/model" {
						return nil
					}
					repomapOut, isErr := lastToolResult(v.Requests[1])
					if isErr {
						return fmt.Errorf("repomap symbol lookup failed: %s", repomapOut)
					}
					if !strings.Contains(repomapOut, "py/real_impl.py") {
						return fmt.Errorf("repomap output missing py/real_impl.py:\n%s", repomapOut)
					}
					if strings.Contains(repomapOut, "py/decoy.py") {
						return fmt.Errorf("repomap output leaked docstring decoy py/decoy.py:\n%s", repomapOut)
					}
					if strings.Contains(repomapOut, "./ghost") || strings.Contains(repomapOut, "./dead") {
						return fmt.Errorf("repomap output leaked commented TS import:\n%s", repomapOut)
					}
					return nil
				},
			},
			{
				Name: "real_impl_updated",
				Check: func(v *VerifyContext) error {
					raw, err := os.ReadFile(filepath.Join(v.Dir, "py", "real_impl.py"))
					if err != nil {
						return err
					}
					if !strings.Contains(string(raw), "return x * 3") {
						return fmt.Errorf("py/real_impl.py not updated:\n%s", string(raw))
					}
					return nil
				},
			},
			{
				Name: "clean_execution",
				Check: func(v *VerifyContext) error {
					if v.Metrics.ToolErrors != 0 || v.Metrics.LoopGuards != 0 {
						return fmt.Errorf("expected 0 errors/guards, got errs=%d guards=%d", v.Metrics.ToolErrors, v.Metrics.LoopGuards)
					}
					return nil
				},
			},
		},
	}
}

func taskProjectMemoryAndVerifyLoop() TaskSpec {
	return TaskSpec{
		Name:           "project_memory_and_verify_loop",
		Description:    "Inject persistent ProjectMemoryStore notes into prompt, apply surgical fix, and verify cleanly",
		LiveCompatible: true,
		Prompt:         "Update RetryCap in config.go to match the project memory convention and verify with go test.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			dataDir := filepath.Join(filepath.Dir(dir), "data")
			mem := projectctx.NewProjectMemoryStore(dataDir, dir)
			if _, err := mem.Add("Always run go test ./... after editing Go code; keep RetryCap at 4."); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/cfg\n\ngo 1.24\n"), 0o644); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "config.go"), []byte("package cfg\n\nconst RetryCap = 2\n"), 0o644); err != nil {
				return err
			}
			testSrc := `package cfg

import "testing"

func TestRetryCap(t *testing.T) {
	if RetryCap != 4 {
		t.Fatalf("RetryCap = %d, want 4", RetryCap)
	}
}
`
			return os.WriteFile(filepath.Join(dir, "config_test.go"), []byte(testSrc), 0o644)
		},
		Responder: func(round int, req ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 360, Output: 30}},
					{Type: "tool_call", CallID: "v0", Tool: "read", Args: map[string]any{"path": "config.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 1:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 410, Output: 40, CacheRead: 310}},
					{Type: "tool_call", CallID: "v1", Tool: "edit", Args: map[string]any{
						"path":       "config.go",
						"old_string": "const RetryCap = 2",
						"new_string": "const RetryCap = 4",
					}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 2:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 450, Output: 30, CacheRead: 350}},
					{Type: "tool_call", CallID: "v2", Tool: "bash", Args: map[string]any{"command": "go test ./..."}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				out, isErr := lastToolResult(req)
				if isErr {
					return []schema.AiEvent{
						{Type: "text_delta", Text: "Verification failed: " + out},
						{Type: "end", StopReason: schema.StopEndTurn},
					}
				}
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 470, Output: 25, CacheRead: 380}},
					{Type: "text_delta", Text: "Updated RetryCap to 4 per project memory and verified go test passes."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Criteria: []Criterion{
			{
				Name: "memory_injected_in_system_prompt",
				Check: func(v *VerifyContext) error {
					if len(v.Requests) < 1 {
						return fmt.Errorf("expected >= 1 round, got %d", len(v.Requests))
					}
					if !strings.Contains(v.Requests[0].System, "keep RetryCap at 4") {
						return fmt.Errorf("project memory note not injected into system prompt")
					}
					return nil
				},
			},
			{
				Name: "config_go_updated",
				Check: func(v *VerifyContext) error {
					raw, err := os.ReadFile(filepath.Join(v.Dir, "config.go"))
					if err != nil {
						return err
					}
					if !strings.Contains(string(raw), "const RetryCap = 4") {
						return fmt.Errorf("config.go not updated:\n%s", string(raw))
					}
					return nil
				},
			},
			{
				Name: "clean_execution",
				Check: func(v *VerifyContext) error {
					if v.Metrics.ToolErrors != 0 || v.Metrics.LoopGuards != 0 {
						return fmt.Errorf("expected 0 tool errors and 0 loop guards, got errs=%d guards=%d", v.Metrics.ToolErrors, v.Metrics.LoopGuards)
					}
					return nil
				},
			},
			{
				Name: "final_text_confirms_tests",
				Check: func(v *VerifyContext) error {
					if v.Metrics.Model == "eval/model" {
						if !strings.Contains(v.FinalText, "verified go test passes") {
							return fmt.Errorf("unexpected final text: %q", v.FinalText)
						}
					} else if !liveTextConfirmsTests(v.FinalText) {
						return fmt.Errorf("final text does not confirm test pass: %q", v.FinalText)
					}
					return nil
				},
			},
		},
	}
}

func taskPathMissAndContextAwareRecovery() TaskSpec {
	return TaskSpec{
		Name:           "path_miss_and_context_aware_recovery",
		Description:    "Recover from a read path miss via workspace-aware Did you mean suggestion and context-aware hint",
		LiveCompatible: false,
		Prompt:         "Read calc.go and fix Double to multiply by 2.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "pkg", "calc.go"), []byte("package pkg\n\nfunc Double(n int) int {\n\treturn n * 3\n}\n"), 0o644)
		},
		Responder: func(round int, req ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 300, Output: 25}},
					{Type: "tool_call", CallID: "pm0", Tool: "read", Args: map[string]any{"path": "src/calc.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 1:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 360, Output: 25, CacheRead: 260}},
					{Type: "tool_call", CallID: "pm1", Tool: "read", Args: map[string]any{"path": "pkg/calc.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 2:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 410, Output: 40, CacheRead: 310}},
					{Type: "tool_call", CallID: "pm2", Tool: "edit", Args: map[string]any{
						"path":       "pkg/calc.go",
						"old_string": "\treturn n * 3",
						"new_string": "\treturn n * 2",
					}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 440, Output: 20, CacheRead: 340}},
					{Type: "text_delta", Text: "Recovered via path suggestion and fixed pkg/calc.go."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Criteria: []Criterion{
			{
				Name: "path_miss_suggests_and_context_aware_hint",
				Check: func(v *VerifyContext) error {
					if len(v.Requests) < 2 {
						return fmt.Errorf("expected >= 2 rounds, got %d", len(v.Requests))
					}
					out, isErr := lastToolResult(v.Requests[1])
					if !isErr {
						return fmt.Errorf("expected read miss error on src/calc.go, got ok: %s", out)
					}
					if !strings.Contains(out, "Did you mean:") || !strings.Contains(out, "pkg/calc.go") {
						return fmt.Errorf("missing workspace suggestion for pkg/calc.go:\n%s", out)
					}
					if !strings.Contains(out, "Retry directly") {
						return fmt.Errorf("missing context-aware Retry directly hint:\n%s", out)
					}
					if strings.Contains(out, "Verify the path with ls or glob") {
						return fmt.Errorf("generic ls/glob hint should be suppressed when Did you mean is present:\n%s", out)
					}
					return nil
				},
			},
			{
				Name: "file_updated_cleanly",
				Check: func(v *VerifyContext) error {
					raw, err := os.ReadFile(filepath.Join(v.Dir, "pkg", "calc.go"))
					if err != nil {
						return err
					}
					if !strings.Contains(string(raw), "return n * 2") {
						return fmt.Errorf("pkg/calc.go not updated:\n%s", string(raw))
					}
					return nil
				},
			},
			{
				Name: "exact_single_tool_error",
				Check: func(v *VerifyContext) error {
					if v.Metrics.ToolErrors != 1 || v.Metrics.LoopGuards != 0 {
						return fmt.Errorf("expected 1 tool error and 0 loop guards, got errs=%d guards=%d", v.Metrics.ToolErrors, v.Metrics.LoopGuards)
					}
					return nil
				},
			},
		},
	}
}

func taskUnifiedDiffAnchorAndSchemaPruning() TaskSpec {
	return TaskSpec{
		Name:           "unified_diff_anchor_and_schema_pruning",
		Description:    "Verify unwired tool schema pruning and apply unified-diff @@ symbol-anchored patch cleanly",
		LiveCompatible: false,
		Prompt:         "Update Compute in calc.go to multiply x by 2 using patch.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			return os.WriteFile(filepath.Join(dir, "calc.go"), []byte("package calc\n\nfunc Compute(x int) int {\n\tv := x + 1\n\treturn v\n}\n"), 0o644)
		},
		Responder: func(round int, req ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 300, Output: 25}},
					{Type: "tool_call", CallID: "up0", Tool: "read", Args: map[string]any{"path": "calc.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 1:
				patchText := strings.Join([]string{
					"*** Begin Patch",
					"*** Update File: calc.go",
					"@@ -1,4 +1,4 @@ func Compute(x int) int {",
					"-\tv := x + 1",
					"+\tv := x * 2",
					" \treturn v",
					"*** End Patch",
				}, "\n")
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 360, Output: 45, CacheRead: 260}},
					{Type: "tool_call", CallID: "up1", Tool: "patch", Args: map[string]any{"patch": patchText}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 380, Output: 20, CacheRead: 290}},
					{Type: "text_delta", Text: "Patched Compute in calc.go cleanly."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Criteria: []Criterion{
			{
				Name: "unwired_tools_pruned_and_schema_compact",
				Check: func(v *VerifyContext) error {
					if len(v.Requests) < 1 {
						return fmt.Errorf("expected >= 1 request")
					}
					tools := v.Requests[0].Tools
					forbidden := map[string]bool{
						"ask":         true,
						"diagnostics": true,
						"task":        true,
						"skill":       true,
					}
					for _, td := range tools {
						if forbidden[td.Name] {
							return fmt.Errorf("unwired tool %q should be pruned from round-0 schema", td.Name)
						}
					}
					raw, err := json.Marshal(tools)
					if err != nil {
						return fmt.Errorf("marshal tools: %w", err)
					}
					if len(raw) > 10*1024 {
						return fmt.Errorf("serialized tool schema size = %d bytes, want <= 10240", len(raw))
					}
					return nil
				},
			},
			{
				Name: "unified_diff_anchor_patch_applied",
				Check: func(v *VerifyContext) error {
					raw, err := os.ReadFile(filepath.Join(v.Dir, "calc.go"))
					if err != nil {
						return err
					}
					s := string(raw)
					if !strings.Contains(s, "v := x * 2") || strings.Contains(s, "v := x + 1") {
						return fmt.Errorf("calc.go not patched cleanly:\n%s", s)
					}
					return nil
				},
			},
			{
				Name: "zero_tool_errors",
				Check: func(v *VerifyContext) error {
					if v.Metrics.ToolErrors != 0 || v.Metrics.LoopGuards != 0 {
						return fmt.Errorf("expected 0 errors/guards, got errs=%d guards=%d", v.Metrics.ToolErrors, v.Metrics.LoopGuards)
					}
					return nil
				},
			},
		},
	}
}

func taskMaxTokensContinuationRecovery() TaskSpec {
	return TaskSpec{
		Name:           "max_tokens_continuation_recovery",
		Description:    "Recover cleanly from a mid-turn StopMaxTokens truncation via bounded auto-continue",
		LiveCompatible: false,
		Prompt:         "Update Limit in cfg.go from 1 to 5.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			return os.WriteFile(filepath.Join(dir, "cfg.go"), []byte("package cfg\n\nconst Limit = 1\n"), 0o644)
		},
		Responder: func(round int, _ ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 280, Output: 4096}},
					{Type: "text_delta", Text: "Inspecting cfg.go "},
					{Type: "end", StopReason: schema.StopMaxTokens},
				}
			case 1:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 350, Output: 25, CacheRead: 250}},
					{Type: "tool_call", CallID: "mt1", Tool: "read", Args: map[string]any{"path": "cfg.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 2:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 410, Output: 35, CacheRead: 320}},
					{Type: "tool_call", CallID: "mt2", Tool: "edit", Args: map[string]any{
						"path":       "cfg.go",
						"old_string": "const Limit = 1",
						"new_string": "const Limit = 5",
					}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 440, Output: 20, CacheRead: 360}},
					{Type: "text_delta", Text: "Updated Limit to 5 in cfg.go."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Criteria: []Criterion{
			{
				Name: "auto_continue_recovered",
				Check: func(v *VerifyContext) error {
					if v.Metrics.Error != "" {
						return fmt.Errorf("expected clean recovery without error, got %q", v.Metrics.Error)
					}
					if v.Metrics.Rounds < 3 {
						return fmt.Errorf("expected >= 3 rounds after StopMaxTokens continuation, got %d", v.Metrics.Rounds)
					}
					for _, ev := range v.Events {
						if ev.Type == "notice" || ev.Type == "error" {
							return fmt.Errorf("expected silent StopMaxTokens continuation without notice/error, got %s: %q", ev.Type, ev.Message)
						}
					}
					return nil
				},
			},
			{
				Name: "file_edited_after_continuation",
				Check: func(v *VerifyContext) error {
					raw, err := os.ReadFile(filepath.Join(v.Dir, "cfg.go"))
					if err != nil {
						return err
					}
					if !strings.Contains(string(raw), "const Limit = 5") {
						return fmt.Errorf("cfg.go not updated:\n%s", string(raw))
					}
					return nil
				},
			},
			{
				Name: "clean_tool_execution",
				Check: func(v *VerifyContext) error {
					if v.Metrics.ToolErrors != 0 || v.Metrics.LoopGuards != 0 {
						return fmt.Errorf("expected 0 tool errors and 0 loop guards, got errs=%d guards=%d", v.Metrics.ToolErrors, v.Metrics.LoopGuards)
					}
					return nil
				},
			},
		},
	}
}

func taskStaleReadExternalDriftRecovery() TaskSpec {
	var taskDir string
	return TaskSpec{
		Name:           "stale_read_external_drift_recovery",
		Description:    "Reject stale edit after external disk modification, re-read, and apply cleanly",
		LiveCompatible: false,
		Prompt:         "Update TimeoutSec in svc.go from 5 to 10 without overwriting other changes.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			taskDir = dir
			return os.WriteFile(filepath.Join(dir, "svc.go"), []byte("package svc\n\nconst TimeoutSec = 5\nconst Label = \"v1\"\n"), 0o644)
		},
		Responder: func(round int, _ ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 300, Output: 25}},
					{Type: "tool_call", CallID: "sr0", Tool: "read", Args: map[string]any{"path": "svc.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 1:
				// Simulate an external edit on disk after the model's initial read.
				_ = os.WriteFile(filepath.Join(taskDir, "svc.go"), []byte("package svc\n\nconst TimeoutSec = 5\nconst Label = \"v2-external\"\n"), 0o644)
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 360, Output: 35, CacheRead: 260}},
					{Type: "tool_call", CallID: "sr1", Tool: "edit", Args: map[string]any{
						"path":       "svc.go",
						"old_string": "const TimeoutSec = 5",
						"new_string": "const TimeoutSec = 10",
					}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 2:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 410, Output: 25, CacheRead: 310}},
					{Type: "tool_call", CallID: "sr2", Tool: "read", Args: map[string]any{"path": "svc.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 3:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 460, Output: 35, CacheRead: 360}},
					{Type: "tool_call", CallID: "sr3", Tool: "edit", Args: map[string]any{
						"path":       "svc.go",
						"old_string": "const TimeoutSec = 5",
						"new_string": "const TimeoutSec = 10",
					}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 490, Output: 20, CacheRead: 400}},
					{Type: "text_delta", Text: "Re-read svc.go after external modification and updated TimeoutSec to 10."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Criteria: []Criterion{
			{
				Name: "stale_edit_rejected_cleanly",
				Check: func(v *VerifyContext) error {
					if v.Metrics.ToolErrors != 1 || v.Metrics.LoopGuards != 0 {
						return fmt.Errorf("expected 1 stale-read error and 0 loop guards, got errs=%d guards=%d", v.Metrics.ToolErrors, v.Metrics.LoopGuards)
					}
					if len(v.Requests) < 3 {
						return fmt.Errorf("expected >= 3 rounds, got %d", len(v.Requests))
					}
					out, isErr := lastToolResult(v.Requests[2])
					if !isErr || !strings.Contains(strings.ToLower(out), "stale read") {
						return fmt.Errorf("expected stale-read modification error on round 2, got isErr=%v out=%q", isErr, out)
					}
					return nil
				},
			},
			{
				Name: "reread_and_edit_preserved_external_change",
				Check: func(v *VerifyContext) error {
					raw, err := os.ReadFile(filepath.Join(v.Dir, "svc.go"))
					if err != nil {
						return err
					}
					s := string(raw)
					if !strings.Contains(s, "const TimeoutSec = 10") || !strings.Contains(s, `const Label = "v2-external"`) {
						return fmt.Errorf("svc.go missing updated TimeoutSec or preserved external Label:\n%s", s)
					}
					return nil
				},
			},
		},
	}
}

func taskAtomicPatchRollbackAndAnchorDisambiguation() TaskSpec {
	return TaskSpec{
		Name:           "atomic_patch_rollback_and_anchor_disambiguation",
		Description:    "Verify multi-file patch rolls back atomically on hunk ambiguity and recovers via @@ anchor",
		LiveCompatible: true,
		Prompt:         "In a single patch call, change Alpha() in a.go to return 2 and Second() in b.go to return 42 (leaving First() unchanged at 0). Use @@ anchors to disambiguate duplicate blocks.",
		Setup: func(dir string, _ *storepkg.Store, _ string) error {
			if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package demo\n\nfunc Alpha() int {\n\treturn 1\n}\n"), 0o644); err != nil {
				return err
			}
			bSrc := strings.Join([]string{
				"package demo",
				"",
				"func First() int {",
				"\treturn 0",
				"}",
				"",
				"func Second() int {",
				"\treturn 0",
				"}",
				"",
			}, "\n")
			return os.WriteFile(filepath.Join(dir, "b.go"), []byte(bSrc), 0o644)
		},
		Responder: func(round int, _ ai.ChatRequest) []schema.AiEvent {
			switch round {
			case 0:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 320, Output: 30}},
					{Type: "tool_call", CallID: "ap0a", Tool: "read", Args: map[string]any{"path": "a.go"}},
					{Type: "tool_call", CallID: "ap0b", Tool: "read", Args: map[string]any{"path": "b.go"}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 1:
				badPatch := strings.Join([]string{
					"*** Begin Patch",
					"*** Update File: a.go",
					"@@",
					"-\treturn 1",
					"+\treturn 2",
					"*** Update File: b.go",
					"@@",
					"-\treturn 0",
					"+\treturn 42",
					"*** End Patch",
				}, "\n")
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 400, Output: 55, CacheRead: 280}},
					{Type: "tool_call", CallID: "ap1", Tool: "patch", Args: map[string]any{"patch": badPatch}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			case 2:
				goodPatch := strings.Join([]string{
					"*** Begin Patch",
					"*** Update File: a.go",
					"@@ func Alpha() int {",
					"-\treturn 1",
					"+\treturn 2",
					"*** Update File: b.go",
					"@@ func Second() int {",
					"-\treturn 0",
					"+\treturn 42",
					"*** End Patch",
				}, "\n")
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 470, Output: 60, CacheRead: 340}},
					{Type: "tool_call", CallID: "ap2", Tool: "patch", Args: map[string]any{"patch": goodPatch}},
					{Type: "end", StopReason: schema.StopToolUse},
				}
			default:
				return []schema.AiEvent{
					{Type: "usage", Usage: &schema.Usage{Input: 510, Output: 25, CacheRead: 400}},
					{Type: "text_delta", Text: "Updated Alpha() in a.go to 2 and Second() in b.go to 42 atomically."},
					{Type: "end", StopReason: schema.StopEndTurn},
				}
			}
		},
		Criteria: []Criterion{
			{
				Name: "atomic_rollback_on_ambiguity",
				Check: func(v *VerifyContext) error {
					if v.Metrics.Model != "eval/model" {
						return nil
					}
					if len(v.Requests) < 3 {
						return fmt.Errorf("expected >= 3 rounds, got %d", len(v.Requests))
					}
					out, isErr := lastToolResult(v.Requests[2])
					if !isErr || !strings.Contains(strings.ToLower(out), "matches") {
						return fmt.Errorf("expected ambiguous hunk error on round 2, got isErr=%v out=%q", isErr, out)
					}
					return nil
				},
			},
			{
				Name: "final_files_match_spec",
				Check: func(v *VerifyContext) error {
					aRaw, err := os.ReadFile(filepath.Join(v.Dir, "a.go"))
					if err != nil {
						return err
					}
					if !strings.Contains(string(aRaw), "return 2") {
						return fmt.Errorf("a.go not updated:\n%s", string(aRaw))
					}
					bRaw, err := os.ReadFile(filepath.Join(v.Dir, "b.go"))
					if err != nil {
						return err
					}
					bStr := string(bRaw)
					if !strings.Contains(bStr, "func First() int {\n\treturn 0\n}") {
						return fmt.Errorf("b.go First() was unexpectedly modified:\n%s", bStr)
					}
					if !strings.Contains(bStr, "func Second() int {\n\treturn 42\n}") {
						return fmt.Errorf("b.go Second() was not updated to 42:\n%s", bStr)
					}
					return nil
				},
			},
			{
				Name: "bounded_errors_no_loop_guard",
				Check: func(v *VerifyContext) error {
					if v.Metrics.LoopGuards != 0 {
						return fmt.Errorf("expected 0 loop guards, got %d", v.Metrics.LoopGuards)
					}
					if v.Metrics.Model == "eval/model" && v.Metrics.ToolErrors != 1 {
						return fmt.Errorf("expected exactly 1 tool error in deterministic run, got %d", v.Metrics.ToolErrors)
					}
					return nil
				},
			},
		},
	}
}
