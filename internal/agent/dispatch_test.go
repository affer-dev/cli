package agent

import (
	"context"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/skills"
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

func TestExecuteCallsParallelizesContiguousReadRunsWithWriteBarrier(t *testing.T) {
	root := t.TempDir()
	reg := tools.NewRegistry()

	var (
		batch1Arrived atomic.Int32
		batch1Done    atomic.Int32
		batch2Started atomic.Int32
		batch2Arrived atomic.Int32
		writeDone     atomic.Bool
		writeErr      atomic.Value
		batch2Err     atomic.Value
	)
	batch1Gate := make(chan struct{})
	batch2Gate := make(chan struct{})

	reg.Add(tools.Def{Name: "read"}, func(_ *tools.Context, args map[string]any) tools.Result {
		id, _ := args["path"].(string)
		switch id {
		case "r1", "r2":
			if batch1Arrived.Add(1) == 2 {
				close(batch1Gate)
			}
			select {
			case <-batch1Gate:
			case <-time.After(2 * time.Second):
				return tools.Result{IsErr: true, Output: "batch1 read did not run concurrently"}
			}
			batch1Done.Add(1)
			return tools.Result{Output: "ok:" + id}
		case "r3", "r4":
			batch2Started.Add(1)
			if !writeDone.Load() {
				batch2Err.Store("batch2 read started before write completed")
			}
			if batch2Arrived.Add(1) == 2 {
				close(batch2Gate)
			}
			select {
			case <-batch2Gate:
			case <-time.After(2 * time.Second):
				return tools.Result{IsErr: true, Output: "batch2 read did not run concurrently"}
			}
			return tools.Result{Output: "ok:" + id}
		default:
			return tools.Result{IsErr: true, Output: "unexpected read id: " + id}
		}
	})
	reg.Add(tools.Def{Name: "write"}, func(_ *tools.Context, args map[string]any) tools.Result {
		if batch1Done.Load() != 2 {
			writeErr.Store("write ran before batch1 reads finished")
		}
		if batch2Started.Load() != 0 {
			writeErr.Store("batch2 reads started before write ran")
		}
		writeDone.Store(true)
		id, _ := args["path"].(string)
		return tools.Result{Output: "ok:" + id}
	})

	a := New(Options{
		ProjectDir: root,
		Registry:   reg,
	})
	cwd := root
	st := &sessionRunState{
		opts: a.opts,
		ev:   func(schema.AgentEvent) {},
		tctx: &tools.Context{Root: root, Cwd: &cwd},
	}

	calls := []schema.ToolCallData{
		{CallID: "c1", Tool: "read", Args: map[string]any{"path": "r1"}},
		{CallID: "c2", Tool: "read", Args: map[string]any{"path": "r2"}},
		{CallID: "c3", Tool: "write", Args: map[string]any{"path": "w1"}},
		{CallID: "c4", Tool: "read", Args: map[string]any{"path": "r3"}},
		{CallID: "c5", Tool: "read", Args: map[string]any{"path": "r4"}},
	}

	results := a.executeCalls(context.Background(), st, calls)
	if v := writeErr.Load(); v != nil {
		t.Fatal(v)
	}
	if v := batch2Err.Load(); v != nil {
		t.Fatal(v)
	}
	wantIDs := []string{"c1", "c2", "c3", "c4", "c5"}
	wantOuts := []string{"ok:r1", "ok:r2", "ok:w1", "ok:r3", "ok:r4"}
	if len(results) != len(calls) {
		t.Fatalf("len(results) = %d, want %d", len(results), len(calls))
	}
	for i := range calls {
		if results[i].isError {
			t.Fatalf("results[%d] unexpected error: %s", i, results[i].output)
		}
		if results[i].callID != wantIDs[i] || results[i].output != wantOuts[i] {
			t.Fatalf("results[%d] = (callID=%q output=%q), want (%q, %q)",
				i, results[i].callID, results[i].output, wantIDs[i], wantOuts[i])
		}
	}
}

func TestToolDefsOmitsUnwiredAndDisabledTools(t *testing.T) {
	toolSet := func(a *Agent) (map[string]bool, []string) {
		defs := a.toolDefs()
		m := make(map[string]bool, len(defs))
		names := make([]string, 0, len(defs))
		for _, d := range defs {
			m[d.Name] = true
			names = append(names, d.Name)
		}
		return m, names
	}

	// Headless / offline agent with no hooks or skills omits ask, diagnostics, task, skill, fetch, web_search.
	headless := New(Options{
		Registry: tools.NewRegistry(),
		Offline:  true,
	})
	m, names := toolSet(headless)
	if !sort.StringsAreSorted(names) {
		t.Fatalf("toolDefs not sorted: %v", names)
	}
	for _, omitted := range []string{"ask", "diagnostics", "task", "skill", "fetch", "web_search", "tool_search"} {
		if m[omitted] {
			t.Errorf("expected %q to be omitted when unwired/offline, got %v", omitted, names)
		}
	}
	for _, kept := range []string{"read", "write", "edit", "patch", "bash", "ls", "glob", "grep"} {
		if !m[kept] {
			t.Errorf("expected core tool %q to remain present, got %v", kept, names)
		}
	}

	// Wiring each hook / option exposes the corresponding tool in sorted order.
	wired := New(Options{
		Registry: tools.NewRegistry(),
		Offline:  false,
		Hooks: Hooks{
			Ask:         func([]tools.AskQuestion) ([]tools.AskAnswer, error) { return nil, nil },
			Diagnostics: func(string) (string, error) { return "", nil },
			Task:        func(tools.TaskRequest) (string, error) { return "", nil },
		},
	})
	wired.SetSkills([]skills.Skill{{Name: "demo", Description: "demo skill"}})
	wm, wnames := toolSet(wired)
	if !sort.StringsAreSorted(wnames) {
		t.Fatalf("wired toolDefs not sorted: %v", wnames)
	}
	for _, expected := range []string{"ask", "diagnostics", "task", "skill", "fetch", "web_search"} {
		if !wm[expected] {
			t.Errorf("expected wired tool %q to be present, got %v", expected, wnames)
		}
	}

	// Subagent omits task even when TaskWithContext is wired.
	sub := New(Options{
		Registry:   tools.NewRegistry(),
		IsSubagent: true,
		Hooks: Hooks{
			TaskWithContext: func(context.Context, string, string, tools.TaskRequest) (string, error) { return "", nil },
		},
	})
	sm, _ := toolSet(sub)
	if sm["task"] {
		t.Errorf("expected subagent to omit task tool")
	}

	// TaskWithParent alone also enables task for non-subagents.
	parentTask := New(Options{
		Registry: tools.NewRegistry(),
		Hooks: Hooks{
			TaskWithParent: func(string, string, tools.TaskRequest) (string, error) { return "", nil },
		},
	})
	pm, _ := toolSet(parentTask)
	if !pm["task"] {
		t.Errorf("expected TaskWithParent to expose task tool")
	}
}
