package eval

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestEvalSuite(t *testing.T) {
	report := RunSuite(context.Background(), DefaultTasks(), os.Getenv("AFFER_EVAL_JSON"))

	t.Logf("Eval Suite Summary: %d/%d passed (%.0f%%) | criteria=%d/%d (%.1f%%) | rounds=%d tools=%d tool_err=%.1f%% tokens(in=%d out=%d cache=%d) compactions=%d loop_guards=%d latency=%dms",
		report.PassedTasks, report.TotalTasks, report.PassRate*100,
		report.PassedCriteria, report.TotalCriteria, report.PooledCriterionPassRate*100,
		report.TotalRounds, report.TotalToolCalls, report.ToolFailureRate*100,
		report.TotalInputTokens, report.TotalOutputTokens, report.TotalCachedTokens,
		report.TotalCompactions, report.TotalLoopGuards, report.TotalLatencyMs)

	for _, tm := range report.Tasks {
		status := "PASS"
		if !tm.Passed {
			status = "FAIL"
		}
		t.Logf("  [%s] %-36s criteria=%d/%d rounds=%d tools=%d errs=%d guards=%d %dms %s",
			status, tm.Name, tm.PassedCriteria, tm.TotalCriteria, tm.Rounds, tm.ToolCalls, tm.ToolErrors, tm.LoopGuards, tm.LatencyMs, tm.Error)
		if !tm.Passed {
			t.Errorf("eval task %s failed: %s", tm.Name, tm.Error)
		}
	}
}

func TestEvalLive(t *testing.T) {
	if os.Getenv("AFFER_EVAL_LIVE") != "1" {
		t.Skip("set AFFER_EVAL_LIVE=1 to run live model evaluations")
	}

	model, err := ResolveLiveModel(os.Getenv("AFFER_EVAL_MODEL"))
	if err != nil {
		t.Fatalf("resolve live model: %v", err)
	}

	trials := 3
	if raw := strings.TrimSpace(os.Getenv("AFFER_EVAL_TRIALS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			t.Fatalf("invalid AFFER_EVAL_TRIALS=%q: must be an integer >= 1", raw)
		}
		trials = n
	}

	timeout := 3 * time.Minute
	if raw := strings.TrimSpace(os.Getenv("AFFER_EVAL_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			t.Fatalf("invalid AFFER_EVAL_TIMEOUT=%q: must be a positive duration", raw)
		}
		timeout = d
	}

	opts := RunOptions{
		Trials:          trials,
		Model:           model,
		ProviderFactory: ResolveLiveProvider,
		TraceDir:        strings.TrimSpace(os.Getenv("AFFER_EVAL_TRACE_DIR")),
		TaskTimeout:     timeout,
		TaskFilter:      strings.TrimSpace(os.Getenv("AFFER_EVAL_TASK")),
	}

	tasks := LiveTasks(DefaultTasks())
	report := RunSuiteWithOptions(context.Background(), tasks, opts, strings.TrimSpace(os.Getenv("AFFER_EVAL_JSON")))
	if report.TotalTasks == 0 {
		t.Fatalf("no live-compatible eval tasks matched filter %q", opts.TaskFilter)
	}

	t.Logf("Live Eval Summary (%s, %d trials): %d/%d passed (%.1f%%) | criteria=%d/%d (%.1f%%) | rounds=%d tools=%d tool_err=%.1f%% tokens(in=%d out=%d cache=%d) latency=%dms",
		report.Model, report.Trials,
		report.PassedTasks, report.TotalTasks, report.PassRate*100,
		report.PassedCriteria, report.TotalCriteria, report.PooledCriterionPassRate*100,
		report.TotalRounds, report.TotalToolCalls, report.ToolFailureRate*100,
		report.TotalInputTokens, report.TotalOutputTokens, report.TotalCachedTokens,
		report.TotalLatencyMs)

	for _, sum := range report.Summaries {
		t.Logf("  [SUMMARY] %-36s trials=%d/%d (%.1f%%) criteria=%d/%d (%.1f%%)",
			sum.Name, sum.PassedTrials, sum.Trials, sum.TrialPassRate*100,
			sum.PassedCriteria, sum.TotalCriteria, sum.PooledCriterionPassRate*100)
	}

	if baselinePath := strings.TrimSpace(os.Getenv("AFFER_EVAL_BASELINE_JSON")); baselinePath != "" {
		baseline, err := LoadReport(baselinePath)
		if err != nil {
			t.Errorf("load baseline report %q: %v", baselinePath, err)
		} else {
			t.Logf("%s", CompareReports(baseline, report).Format())
		}
	}

	for _, tm := range report.Tasks {
		status := "PASS"
		if !tm.Passed {
			status = "FAIL"
		}
		t.Logf("  [%s] %-36s trial=%d criteria=%d/%d rounds=%d tools=%d errs=%d %dms %s",
			status, tm.Name, tm.Trial, tm.PassedCriteria, tm.TotalCriteria,
			tm.Rounds, tm.ToolCalls, tm.ToolErrors, tm.LatencyMs, tm.Error)
		if !tm.Passed {
			t.Errorf("live eval task %s (trial %d) failed: %s", tm.Name, tm.Trial, tm.Error)
		}
	}
}
