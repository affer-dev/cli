package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/tools"
)

func TestEnforceRoundToolBudgetWaterFilling(t *testing.T) {
	t.Run("small_outputs_donate_unused_budget_to_large_output", func(t *testing.T) {
		outDir := filepath.Join(t.TempDir(), "tool-output")
		small := strings.Repeat("s", 100)
		large := strings.Repeat("0123456789abcdef\n", 4200) // ~71,400 bytes

		results := []execResult{
			{callID: "c1", tool: "read", output: small},
			{callID: "c2", tool: "read", output: small},
			{callID: "c3", tool: "read", output: small},
			{callID: "c4", tool: "read", output: large},
		}

		// Context window 64,000 => aggregate budget 64,000 bytes.
		enforceRoundToolBudget(results, 64_000, outDir)

		for i := 0; i < 3; i++ {
			if results[i].output != small {
				t.Fatalf("small result %d was modified: len=%d", i, len(results[i].output))
			}
		}
		if len(results[3].output) < 55_000 || len(results[3].output) > 63_700 {
			t.Fatalf("large result len = %d, want near 63700 (not 16000)", len(results[3].output))
		}
		if !strings.Contains(results[3].output, "saved to ") {
			t.Fatalf("expected spill pointer in large result")
		}
		total := 0
		for _, r := range results {
			total += len(r.output)
		}
		if total > 64_000 {
			t.Fatalf("total round output = %d, want <= 64000", total)
		}
	})

	t.Run("equal_large_outputs_split_evenly", func(t *testing.T) {
		outDir := filepath.Join(t.TempDir(), "tool-output")
		large := strings.Repeat("line of text here\n", 1500) // ~27,000 bytes each
		results := make([]execResult, 4)
		for i := range results {
			results[i] = execResult{callID: "c", tool: "read", output: large}
		}
		enforceRoundToolBudget(results, 64_000, outDir)
		for i, r := range results {
			if len(r.output) > 16_000 || len(r.output) < 12_000 {
				t.Fatalf("result %d len = %d, want ~16000", i, len(r.output))
			}
		}
	})

	t.Run("many_large_outputs_honor_min_per_result_cap", func(t *testing.T) {
		outDir := filepath.Join(t.TempDir(), "tool-output")
		large := strings.Repeat("abcdefghij\n", 1000) // ~11,000 bytes each
		results := make([]execResult, 50)
		for i := range results {
			results[i] = execResult{callID: "c", tool: "read", output: large}
		}
		enforceRoundToolBudget(results, 32_000, outDir)
		for i, r := range results {
			if len(r.output) > minPerResultCapBytes {
				t.Fatalf("result %d len = %d exceeded minPerResultCapBytes (%d)", i, len(r.output), minPerResultCapBytes)
			}
			if len(r.output) < minPerResultCapBytes/2 {
				t.Fatalf("result %d len = %d unexpectedly tiny below minPerResultCapBytes (%d)", i, len(r.output), minPerResultCapBytes)
			}
		}
	})
}

func TestExecuteOneRoundDeniedFailClass(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      permissions.Mode
		wantClass string
	}{
		{name: "normal_mode", mode: permissions.ModeDefault, wantClass: "permission_denial"},
		{name: "plan_mode", mode: permissions.ModePlan, wantClass: "plan_mode_denial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			perm := &permissions.Engine{Cfg: permissions.Config{Root: root, Mode: tc.mode}}
			a := New(Options{
				ProjectDir: root,
				Registry:   tools.NewRegistry(),
				Perm:       perm,
			})
			st := &sessionRunState{
				opts: a.opts,
				ev:   func(schema.AgentEvent) {},
			}
			st.setRoundDenied()

			res := a.executeOne(context.Background(), st, schema.ToolCallData{
				CallID: "call_sibling",
				Tool:   "read",
				Args:   map[string]any{"path": "a.txt"},
			})
			if !res.denied || !res.isError || res.failClass != tc.wantClass {
				t.Fatalf("mode %s: res=(denied=%v isError=%v failClass=%q), want failClass=%q",
					tc.name, res.denied, res.isError, res.failClass, tc.wantClass)
			}
		})
	}
}
