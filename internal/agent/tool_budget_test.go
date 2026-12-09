package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/tools"
)

func TestEnforceRoundToolBudgetSpillsParallelBurst(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "tool-output")
	chunk := strings.Repeat("0123456789abcdef\n", 600) // ~10,200 bytes each

	results := make([]execResult, 10)
	for i := range results {
		results[i] = execResult{
			callID: "call_" + string(rune('a'+i)),
			tool:   "read",
			output: chunk,
		}
	}

	// On a 32k context window, aggregate budget is 32,000 bytes (~3,200 bytes per result).
	enforceRoundToolBudget(results, 32_000, outDir)

	total := 0
	for i, r := range results {
		total += len(r.output)
		if !strings.Contains(r.output, "saved to ") {
			t.Fatalf("result %d missing spill pointer after round budget enforcement:\n%s", i, r.output)
		}
	}
	if total > 32_000 {
		t.Fatalf("aggregate round tool output = %d bytes, want <= 32000", total)
	}

	entries, err := os.ReadDir(outDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected spill files in %s, got %d (err=%v)", outDir, len(entries), err)
	}
	if !tools.IsToolOutputFile(filepath.Join(outDir, entries[0].Name())) {
		t.Fatalf("spill file not registered in tools.IsToolOutputFile")
	}
}

func TestEnforceRoundToolBudgetNoOpUnderBudget(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "tool-output")
	results := []execResult{
		{callID: "c1", tool: "read", output: "small output 1"},
		{callID: "c2", tool: "grep", output: "small output 2"},
	}
	enforceRoundToolBudget(results, 32_000, outDir)
	if results[0].output != "small output 1" || results[1].output != "small output 2" {
		t.Fatalf("under-budget outputs should remain untouched: %+v", results)
	}
	if _, err := os.Stat(outDir); !os.IsNotExist(err) {
		t.Fatalf("expected no spill dir created when under budget")
	}
}
