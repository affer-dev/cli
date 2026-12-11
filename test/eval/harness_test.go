package eval

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/schema"
)

func simpleTextResponder(text string) func(round int, req ai.ChatRequest) []schema.AiEvent {
	return func(round int, _ ai.ChatRequest) []schema.AiEvent {
		return []schema.AiEvent{
			{Type: "usage", Usage: &schema.Usage{Input: 100, Output: 25}},
			{Type: "text_delta", Text: text},
			{Type: "end", StopReason: schema.StopEndTurn},
		}
	}
}

func TestGranularCriteriaPartialPassAndLegacyVerify(t *testing.T) {
	var ranSecond, ranThird bool
	partialTask := TaskSpec{
		Name:      "partial_criteria_task",
		Prompt:    "Reply ok.",
		Responder: simpleTextResponder("ok"),
		Criteria: []Criterion{
			{
				Name: "first_pass",
				Check: func(v *VerifyContext) error {
					return nil
				},
			},
			{
				Name: "second_fail",
				Check: func(v *VerifyContext) error {
					ranSecond = true
					return errors.New("intentional failure")
				},
			},
			{
				Name: "third_pass_after_fail",
				Check: func(v *VerifyContext) error {
					ranThird = true
					return nil
				},
			},
		},
	}

	legacyTask := TaskSpec{
		Name:      "legacy_verify_task",
		Prompt:    "Reply ok.",
		Responder: simpleTextResponder("ok"),
		Verify: func(v *VerifyContext) error {
			if !strings.Contains(v.FinalText, "ok") {
				return errors.New("missing ok")
			}
			return nil
		},
	}

	report := RunSuiteWithOptions(context.Background(), []TaskSpec{partialTask, legacyTask}, RunOptions{
		Trials: 1,
		Model:  "test/rubric-model",
	}, "")

	if !ranSecond || !ranThird {
		t.Fatalf("expected all criteria to execute without short-circuiting; ranSecond=%v ranThird=%v", ranSecond, ranThird)
	}
	if len(report.Tasks) != 2 {
		t.Fatalf("expected 2 task results, got %d", len(report.Tasks))
	}

	pt := report.Tasks[0]
	if pt.Passed {
		t.Fatalf("expected partial task to fail overall")
	}
	if pt.PassedCriteria != 2 || pt.TotalCriteria != 3 {
		t.Fatalf("expected 2/3 criteria passed, got %d/%d", pt.PassedCriteria, pt.TotalCriteria)
	}
	if len(pt.Criteria) != 3 || !pt.Criteria[0].Passed || pt.Criteria[1].Passed || !pt.Criteria[2].Passed {
		t.Fatalf("unexpected criteria results: %+v", pt.Criteria)
	}

	lt := report.Tasks[1]
	if !lt.Passed || lt.PassedCriteria != 1 || lt.TotalCriteria != 1 {
		t.Fatalf("expected legacy verify task to pass 1/1, got passed=%v %d/%d", lt.Passed, lt.PassedCriteria, lt.TotalCriteria)
	}
	if len(lt.Criteria) != 1 || lt.Criteria[0].Name != "verify" || !lt.Criteria[0].Passed {
		t.Fatalf("expected single 'verify' criterion, got %+v", lt.Criteria)
	}

	// Pooled: (2 + 1) / (3 + 1) = 0.75
	if math.Abs(report.PooledCriterionPassRate-0.75) > 1e-9 {
		t.Fatalf("expected pooled criterion pass rate 0.75, got %v", report.PooledCriterionPassRate)
	}
	if math.Abs(report.PassRate-0.5) > 1e-9 {
		t.Fatalf("expected suite pass rate 0.5, got %v", report.PassRate)
	}
}

func TestMultiTrialAndTraceExport(t *testing.T) {
	var callNum atomic.Int32
	flakyTask := TaskSpec{
		Name:   "flaky_multi_trial",
		Prompt: "Say hello.",
		Responder: func(round int, req ai.ChatRequest) []schema.AiEvent {
			n := callNum.Add(1)
			text := "hello"
			if n == 2 {
				text = "oops"
			}
			return simpleTextResponder(text)(round, req)
		},
		Criteria: []Criterion{
			{
				Name: "non_empty",
				Check: func(v *VerifyContext) error {
					if strings.TrimSpace(v.FinalText) == "" {
						return errors.New("empty response")
					}
					return nil
				},
			},
			{
				Name: "contains_hello",
				Check: func(v *VerifyContext) error {
					if !strings.Contains(v.FinalText, "hello") {
						return errors.New("missing hello")
					}
					return nil
				},
			},
		},
	}

	traceDir := t.TempDir()
	jsonPath := filepath.Join(t.TempDir(), "report.json")
	report := RunSuiteWithOptions(context.Background(), []TaskSpec{flakyTask}, RunOptions{
		Trials:   3,
		Model:    "test/multi-trial",
		TraceDir: traceDir,
	}, jsonPath)

	if report.Trials != 3 || report.TotalTasks != 3 || report.PassedTasks != 2 {
		t.Fatalf("unexpected multi-trial report counts: trials=%d total=%d passed=%d", report.Trials, report.TotalTasks, report.PassedTasks)
	}
	if len(report.Summaries) != 1 {
		t.Fatalf("expected 1 summary, got %d", len(report.Summaries))
	}
	sum := report.Summaries[0]
	if sum.Trials != 3 || sum.PassedTrials != 2 || sum.PassedCriteria != 5 || sum.TotalCriteria != 6 {
		t.Fatalf("unexpected task summary: %+v", sum)
	}
	if math.Abs(sum.TrialPassRate-2.0/3.0) > 1e-9 {
		t.Fatalf("expected trial pass rate 2/3, got %v", sum.TrialPassRate)
	}
	if math.Abs(sum.PooledCriterionPassRate-5.0/6.0) > 1e-9 {
		t.Fatalf("expected pooled criterion pass rate 5/6, got %v", sum.PooledCriterionPassRate)
	}

	// Verify trace files exist and unmarshal cleanly.
	for trial := 1; trial <= 3; trial++ {
		path := filepath.Join(traceDir, "flaky_multi_trial_trial"+string(rune('0'+trial))+".json")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("missing trace file %s: %v", path, err)
		}
		var rec TraceRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatalf("unmarshal trace %s: %v", path, err)
		}
		if rec.Task != "flaky_multi_trial" || rec.Trial != trial || rec.Model != "test/multi-trial" {
			t.Fatalf("unexpected trace header in %s: %+v", path, rec)
		}
		if len(rec.Criteria) != 2 || len(rec.Requests) == 0 || len(rec.Events) == 0 {
			t.Fatalf("expected populated criteria/requests/events in trace %s", path)
		}
	}

	loaded, err := LoadReport(jsonPath)
	if err != nil {
		t.Fatalf("LoadReport failed: %v", err)
	}
	if loaded.PassedTasks != report.PassedTasks || loaded.PassedCriteria != report.PassedCriteria {
		t.Fatalf("loaded report mismatch: got %+v want %+v", loaded, report)
	}
}

func TestTaskFilterAndTimeout(t *testing.T) {
	tasks := []TaskSpec{
		{Name: "alpha_bug", Prompt: "ok", Responder: simpleTextResponder("ok")},
		{Name: "beta_patch", Prompt: "ok", Responder: simpleTextResponder("ok")},
		{Name: "gamma_memory", Prompt: "ok", Responder: simpleTextResponder("ok")},
	}

	report := RunSuiteWithOptions(context.Background(), tasks, RunOptions{
		TaskFilter: "alpha, gamma_memory",
	}, "")
	if report.TotalTasks != 2 {
		t.Fatalf("expected 2 filtered tasks, got %d", report.TotalTasks)
	}
	if report.Tasks[0].Name != "alpha_bug" || report.Tasks[1].Name != "gamma_memory" {
		t.Fatalf("unexpected filtered task names: %s, %s", report.Tasks[0].Name, report.Tasks[1].Name)
	}

	slowTask := TaskSpec{
		Name:   "slow_timeout_task",
		Prompt: "wait",
		Responder: func(round int, req ai.ChatRequest) []schema.AiEvent {
			time.Sleep(150 * time.Millisecond)
			return simpleTextResponder("too late")(round, req)
		},
		Criteria: []Criterion{
			{Name: "never_passes_on_timeout", Check: func(v *VerifyContext) error { return nil }},
		},
	}

	tm := RunTaskWithOptions(context.Background(), slowTask, 1, RunOptions{
		TaskTimeout: 40 * time.Millisecond,
	})
	if tm.Passed {
		t.Fatalf("expected timed-out task to fail")
	}
	if tm.Error == "" {
		t.Fatalf("expected timeout error message, got empty")
	}
	if tm.TotalCriteria != 1 || tm.PassedCriteria != 0 {
		t.Fatalf("expected 0/1 criteria on timeout, got %d/%d", tm.PassedCriteria, tm.TotalCriteria)
	}
}

func TestCompareReports(t *testing.T) {
	baseline := SuiteReport{
		PassRate:                0.5,
		PooledCriterionPassRate: 0.5,
		ToolFailureRate:         0.25,
		TotalInputTokens:        1000,
		TotalOutputTokens:       200,
		TotalCachedTokens:       100,
		TotalLatencyMs:          500,
		Tasks: []TaskMetrics{
			{
				Name:   "task_a",
				Passed: false,
				Criteria: []CriterionResult{
					{Name: "c1", Passed: true},
					{Name: "c2", Passed: false},
				},
			},
			{
				Name:   "task_b",
				Passed: true,
				Criteria: []CriterionResult{
					{Name: "c1", Passed: true},
					{Name: "c2", Passed: true},
				},
			},
		},
	}

	candidate := SuiteReport{
		PassRate:                0.5,
		PooledCriterionPassRate: 0.75,
		ToolFailureRate:         0.10,
		TotalInputTokens:        900,
		TotalOutputTokens:       250,
		TotalCachedTokens:       150,
		TotalLatencyMs:          420,
		Tasks: []TaskMetrics{
			{
				Name:   "task_a",
				Passed: true,
				Criteria: []CriterionResult{
					{Name: "c1", Passed: true},
					{Name: "c2", Passed: true},
				},
			},
			{
				Name:   "task_b",
				Passed: false,
				Criteria: []CriterionResult{
					{Name: "c1", Passed: true},
					{Name: "c2", Passed: false},
				},
			},
		},
	}

	diff := CompareReports(baseline, candidate)
	if math.Abs(diff.CriterionPassRateDelta-0.25) > 1e-9 {
		t.Fatalf("expected criterion pass rate delta +0.25, got %v", diff.CriterionPassRateDelta)
	}
	if diff.InputTokensDelta != -100 || diff.OutputTokensDelta != 50 || diff.CachedTokensDelta != 50 || diff.LatencyMsDelta != -80 {
		t.Fatalf("unexpected resource deltas: %+v", diff)
	}
	if len(diff.ImprovedTasks) != 1 || diff.ImprovedTasks[0] != "task_a" {
		t.Fatalf("expected improved task [task_a], got %v", diff.ImprovedTasks)
	}
	if len(diff.RegressedTasks) != 1 || diff.RegressedTasks[0] != "task_b" {
		t.Fatalf("expected regressed task [task_b], got %v", diff.RegressedTasks)
	}
	if len(diff.ImprovedCriteria) != 1 || diff.ImprovedCriteria[0] != "task_a/c2" {
		t.Fatalf("expected improved criteria [task_a/c2], got %v", diff.ImprovedCriteria)
	}
	if len(diff.RegressedCriteria) != 1 || diff.RegressedCriteria[0] != "task_b/c2" {
		t.Fatalf("expected regressed criteria [task_b/c2], got %v", diff.RegressedCriteria)
	}

	formatted := diff.Format()
	for _, substr := range []string{"Eval Diff:", "improved tasks (1): task_a", "regressed tasks (1): task_b", "improved criteria (1): task_a/c2", "regressed criteria (1): task_b/c2"} {
		if !strings.Contains(formatted, substr) {
			t.Fatalf("formatted diff missing %q:\n%s", substr, formatted)
		}
	}
}

type mockLiveProvider struct {
	closeCount *atomic.Int32
	chatFn     func(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error)
}

func (m *mockLiveProvider) Name() string { return "mock-live" }
func (m *mockLiveProvider) Close() error {
	if m.closeCount != nil {
		m.closeCount.Add(1)
	}
	return nil
}
func (m *mockLiveProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	return m.chatFn(ctx, req)
}

func TestRecordingProviderAndLiveTasks(t *testing.T) {
	liveTasks := LiveTasks(DefaultTasks())
	if len(liveTasks) != 6 {
		t.Fatalf("expected 6 live-compatible default tasks, got %d", len(liveTasks))
	}
	for _, task := range liveTasks {
		if !task.LiveCompatible {
			t.Fatalf("LiveTasks returned non-live-compatible task %q", task.Name)
		}
	}

	var closeCount atomic.Int32
	var factoryCalls atomic.Int32
	traceDir := t.TempDir()

	task := TaskSpec{
		Name:           "live_recording_check",
		Prompt:         "Confirm ready.",
		LiveCompatible: true,
		Criteria: []Criterion{
			{
				Name: "recorded_request_present",
				Check: func(v *VerifyContext) error {
					if len(v.Requests) != 1 {
						return errors.New("expected 1 recorded request")
					}
					return nil
				},
			},
			{
				Name: "contains_ready",
				Check: func(v *VerifyContext) error {
					if !strings.Contains(v.FinalText, "ready") {
						return errors.New("missing ready in final text")
					}
					return nil
				},
			},
		},
	}

	report := RunSuiteWithOptions(context.Background(), []TaskSpec{task}, RunOptions{
		Trials:   3,
		Model:    "mock/live-v1",
		TraceDir: traceDir,
		ProviderFactory: func(model string, ctxWin int) (ai.Provider, schema.ModelPrice, error) {
			factoryCalls.Add(1)
			inner := &mockLiveProvider{
				closeCount: &closeCount,
				chatFn: func(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
					ch := make(chan schema.AiEvent, 3)
					ch <- schema.AiEvent{Type: "usage", Usage: &schema.Usage{Input: 75, Output: 15}}
					ch <- schema.AiEvent{Type: "text_delta", Text: "ready"}
					ch <- schema.AiEvent{Type: "end", StopReason: schema.StopEndTurn}
					close(ch)
					return ch, nil
				},
			}
			return newRecordingProvider(inner), schema.ModelPrice{ContextWindow: ctxWin, DefaultMaxTokens: 2048}, nil
		},
	}, "")

	if factoryCalls.Load() != 3 {
		t.Fatalf("expected ProviderFactory called 3 times, got %d", factoryCalls.Load())
	}
	if closeCount.Load() != 3 {
		t.Fatalf("expected inner provider closed 3 times, got %d", closeCount.Load())
	}
	if report.PassedTasks != 3 || report.TotalTasks != 3 || report.TotalRounds != 3 {
		t.Fatalf("unexpected report: passed=%d total=%d rounds=%d", report.PassedTasks, report.TotalTasks, report.TotalRounds)
	}
	if report.TotalInputTokens != 225 || report.TotalOutputTokens != 45 {
		t.Fatalf("unexpected tokens: in=%d out=%d", report.TotalInputTokens, report.TotalOutputTokens)
	}

	// Verify trace file captured requests from recordingProvider.
	raw, err := os.ReadFile(filepath.Join(traceDir, "live_recording_check_trial1.json"))
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var rec TraceRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("unmarshal trace: %v", err)
	}
	if len(rec.Requests) != 1 || rec.Model != "mock/live-v1" {
		t.Fatalf("unexpected trace record: model=%q requests=%d", rec.Model, len(rec.Requests))
	}

	// Verify context cancellation closes recordingProvider output channel cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	blockCh := make(chan schema.AiEvent)
	rp := newRecordingProvider(&mockLiveProvider{
		chatFn: func(context.Context, ai.ChatRequest) (chan schema.AiEvent, error) {
			return blockCh, nil
		},
	})
	out, err := rp.Chat(ctx, ai.ChatRequest{Model: "mock/cancel"})
	if err != nil {
		t.Fatalf("recordingProvider.Chat error: %v", err)
	}
	cancel()
	select {
	case _, ok := <-out:
		if ok {
			t.Fatalf("expected closed channel on cancel")
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for recordingProvider channel to close on cancel")
	}
	if len(rp.RecordedRequests()) != 1 {
		t.Fatalf("expected 1 recorded request on canceled chat, got %d", len(rp.RecordedRequests()))
	}
}

func TestLiveTextConfirmsTests(t *testing.T) {
	yes := []string{
		"Verified with go test ./...: ok example.com/calc 0.002s",
		"go test ./... passed",
		"All tests succeeded (0 failed)",
		"ok\texample.com/calc\t0.004s",
		"Verified via go test ./...",
	}
	for _, s := range yes {
		if !liveTextConfirmsTests(s) {
			t.Errorf("liveTextConfirmsTests(%q) = false, want true", s)
		}
	}
	no := []string{
		"go test ./... failed: FAIL example.com/calc",
		"Error running go test",
		"Updated calc.go.",
	}
	for _, s := range no {
		if liveTextConfirmsTests(s) {
			t.Errorf("liveTextConfirmsTests(%q) = true, want false", s)
		}
	}
}
