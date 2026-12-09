package eval

import (
	"context"
	"os"
	"testing"
)

func TestEvalSuite(t *testing.T) {
	report := RunSuite(context.Background(), DefaultTasks(), os.Getenv("AFFER_EVAL_JSON"))

	t.Logf("Eval Suite Summary: %d/%d passed (%.0f%%) | rounds=%d tools=%d tool_err=%.1f%% tokens(in=%d out=%d cache=%d) compactions=%d loop_guards=%d latency=%dms",
		report.PassedTasks, report.TotalTasks, report.PassRate*100,
		report.TotalRounds, report.TotalToolCalls, report.ToolFailureRate*100,
		report.TotalInputTokens, report.TotalOutputTokens, report.TotalCachedTokens,
		report.TotalCompactions, report.TotalLoopGuards, report.TotalLatencyMs)

	for _, tm := range report.Tasks {
		status := "PASS"
		if !tm.Passed {
			status = "FAIL"
		}
		t.Logf("  [%s] %-36s rounds=%d tools=%d errs=%d guards=%d %dms %s",
			status, tm.Name, tm.Rounds, tm.ToolCalls, tm.ToolErrors, tm.LoopGuards, tm.LatencyMs, tm.Error)
		if !tm.Passed {
			t.Errorf("eval task %s failed: %s", tm.Name, tm.Error)
		}
	}
}
