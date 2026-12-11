package eval

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// ReportDiff captures metric deltas and per-task/per-criterion regressions and
// improvements between a baseline and candidate SuiteReport.
type ReportDiff struct {
	BaselinePassRate           float64  `json:"baseline_pass_rate"`
	CandidatePassRate          float64  `json:"candidate_pass_rate"`
	PassRateDelta              float64  `json:"pass_rate_delta"`
	BaselineCriterionPassRate  float64  `json:"baseline_criterion_pass_rate"`
	CandidateCriterionPassRate float64  `json:"candidate_criterion_pass_rate"`
	CriterionPassRateDelta     float64  `json:"criterion_pass_rate_delta"`
	BaselineToolFailureRate    float64  `json:"baseline_tool_failure_rate"`
	CandidateToolFailureRate   float64  `json:"candidate_tool_failure_rate"`
	ToolFailureRateDelta       float64  `json:"tool_failure_rate_delta"`
	InputTokensDelta           int      `json:"input_tokens_delta"`
	OutputTokensDelta          int      `json:"output_tokens_delta"`
	CachedTokensDelta          int      `json:"cached_tokens_delta"`
	LatencyMsDelta             int64    `json:"latency_ms_delta"`
	ImprovedTasks              []string `json:"improved_tasks,omitempty"`
	RegressedTasks             []string `json:"regressed_tasks,omitempty"`
	ImprovedCriteria           []string `json:"improved_criteria,omitempty"`
	RegressedCriteria          []string `json:"regressed_criteria,omitempty"`
}

// LoadReport reads a previously exported SuiteReport JSON file.
func LoadReport(path string) (SuiteReport, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return SuiteReport{}, err
	}
	var report SuiteReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return SuiteReport{}, err
	}
	return report, nil
}

// CompareReports computes aggregate metric deltas and per-task / per-criterion
// improvements and regressions between baseline and candidate reports.
func CompareReports(baseline, candidate SuiteReport) ReportDiff {
	d := ReportDiff{
		BaselinePassRate:           baseline.PassRate,
		CandidatePassRate:          candidate.PassRate,
		PassRateDelta:              candidate.PassRate - baseline.PassRate,
		BaselineCriterionPassRate:  baseline.PooledCriterionPassRate,
		CandidateCriterionPassRate: candidate.PooledCriterionPassRate,
		CriterionPassRateDelta:     candidate.PooledCriterionPassRate - baseline.PooledCriterionPassRate,
		BaselineToolFailureRate:    baseline.ToolFailureRate,
		CandidateToolFailureRate:   candidate.ToolFailureRate,
		ToolFailureRateDelta:       candidate.ToolFailureRate - baseline.ToolFailureRate,
		InputTokensDelta:           candidate.TotalInputTokens - baseline.TotalInputTokens,
		OutputTokensDelta:          candidate.TotalOutputTokens - baseline.TotalOutputTokens,
		CachedTokensDelta:          candidate.TotalCachedTokens - baseline.TotalCachedTokens,
		LatencyMsDelta:             candidate.TotalLatencyMs - baseline.TotalLatencyMs,
	}

	baseTasks := taskPassRates(baseline)
	candTasks := taskPassRates(candidate)
	for name, candRate := range candTasks {
		baseRate, ok := baseTasks[name]
		if !ok {
			continue
		}
		switch {
		case candRate > baseRate:
			d.ImprovedTasks = append(d.ImprovedTasks, name)
		case candRate < baseRate:
			d.RegressedTasks = append(d.RegressedTasks, name)
		}
	}
	sort.Strings(d.ImprovedTasks)
	sort.Strings(d.RegressedTasks)

	baseCrit := criterionPassRates(baseline)
	candCrit := criterionPassRates(candidate)
	for key, candRate := range candCrit {
		baseRate, ok := baseCrit[key]
		if !ok {
			continue
		}
		switch {
		case candRate > baseRate:
			d.ImprovedCriteria = append(d.ImprovedCriteria, key)
		case candRate < baseRate:
			d.RegressedCriteria = append(d.RegressedCriteria, key)
		}
	}
	sort.Strings(d.ImprovedCriteria)
	sort.Strings(d.RegressedCriteria)

	return d
}

func taskPassRates(r SuiteReport) map[string]float64 {
	type tally struct{ passed, total int }
	m := map[string]*tally{}
	for _, tm := range r.Tasks {
		t := m[tm.Name]
		if t == nil {
			t = &tally{}
			m[tm.Name] = t
		}
		t.total++
		if tm.Passed {
			t.passed++
		}
	}
	out := make(map[string]float64, len(m))
	for k, v := range m {
		if v.total > 0 {
			out[k] = float64(v.passed) / float64(v.total)
		}
	}
	return out
}

func criterionPassRates(r SuiteReport) map[string]float64 {
	type tally struct{ passed, total int }
	m := map[string]*tally{}
	for _, tm := range r.Tasks {
		for _, cr := range tm.Criteria {
			key := tm.Name + "/" + cr.Name
			t := m[key]
			if t == nil {
				t = &tally{}
				m[key] = t
			}
			t.total++
			if cr.Passed {
				t.passed++
			}
		}
	}
	out := make(map[string]float64, len(m))
	for k, v := range m {
		if v.total > 0 {
			out[k] = float64(v.passed) / float64(v.total)
		}
	}
	return out
}

// Format returns a concise human-readable diff summary.
func (d ReportDiff) Format() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Eval Diff: pass_rate=%.1f%% -> %.1f%% (%+.1fpp) | criteria=%.1f%% -> %.1f%% (%+.1fpp) | tool_err=%.1f%% -> %.1f%% (%+.1fpp) | tokens(in=%+d out=%+d cache=%+d) | latency=%+dms",
		d.BaselinePassRate*100, d.CandidatePassRate*100, d.PassRateDelta*100,
		d.BaselineCriterionPassRate*100, d.CandidateCriterionPassRate*100, d.CriterionPassRateDelta*100,
		d.BaselineToolFailureRate*100, d.CandidateToolFailureRate*100, d.ToolFailureRateDelta*100,
		d.InputTokensDelta, d.OutputTokensDelta, d.CachedTokensDelta,
		d.LatencyMsDelta,
	)
	if len(d.ImprovedTasks) > 0 {
		fmt.Fprintf(&b, "\n  improved tasks (%d): %s", len(d.ImprovedTasks), strings.Join(d.ImprovedTasks, ", "))
	}
	if len(d.RegressedTasks) > 0 {
		fmt.Fprintf(&b, "\n  regressed tasks (%d): %s", len(d.RegressedTasks), strings.Join(d.RegressedTasks, ", "))
	}
	if len(d.ImprovedCriteria) > 0 {
		fmt.Fprintf(&b, "\n  improved criteria (%d): %s", len(d.ImprovedCriteria), strings.Join(d.ImprovedCriteria, ", "))
	}
	if len(d.RegressedCriteria) > 0 {
		fmt.Fprintf(&b, "\n  regressed criteria (%d): %s", len(d.RegressedCriteria), strings.Join(d.RegressedCriteria, ", "))
	}
	return b.String()
}
