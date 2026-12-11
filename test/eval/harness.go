package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/agent"
	"github.com/affer-dev/affer/internal/ai"
	projectctx "github.com/affer-dev/affer/internal/context"
	"github.com/affer-dev/affer/internal/schema"
	storepkg "github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

// Criterion defines one named post-run verification check in a task's rubric.
type Criterion struct {
	Name  string
	Check func(v *VerifyContext) error
}

// CriterionResult records the outcome of a single rubric criterion.
type CriterionResult struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Error  string `json:"error,omitempty"`
}

// TaskSpec defines one repeatable evaluation task against the real
// agent, tools, and store pipeline.
type TaskSpec struct {
	Name           string
	Description    string
	Prompt         string
	ContextWindow  int
	LiveCompatible bool
	Setup          func(dir string, st *storepkg.Store, sessionID string) error
	Responder      func(round int, req ai.ChatRequest) []schema.AiEvent
	Verify         func(v *VerifyContext) error
	Criteria       []Criterion
}

// VerifyContext carries full execution outputs for post-run task assertions.
type VerifyContext struct {
	Dir       string
	Store     *storepkg.Store
	SessionID string
	FinalText string
	Requests  []ai.ChatRequest
	Events    []schema.AgentEvent
	Metrics   TaskMetrics
}

// TaskMetrics captures structured telemetry for a single eval task trial.
type TaskMetrics struct {
	Name            string            `json:"name"`
	Trial           int               `json:"trial,omitempty"`
	Model           string            `json:"model,omitempty"`
	Passed          bool              `json:"passed"`
	Error           string            `json:"error,omitempty"`
	Rounds          int               `json:"rounds"`
	ToolCalls       int               `json:"tool_calls"`
	ToolErrors      int               `json:"tool_errors"`
	ToolFailureRate float64           `json:"tool_failure_rate"`
	InputTokens     int               `json:"input_tokens"`
	OutputTokens    int               `json:"output_tokens"`
	CachedTokens    int               `json:"cached_tokens"`
	Compactions     int               `json:"compactions"`
	LoopGuards      int               `json:"loop_guards"`
	LatencyMs       int64             `json:"latency_ms"`
	PassedCriteria  int               `json:"passed_criteria"`
	TotalCriteria   int               `json:"total_criteria"`
	Criteria        []CriterionResult `json:"criteria,omitempty"`
}

// TaskSummary aggregates multi-trial results for a single task.
type TaskSummary struct {
	Name                    string  `json:"name"`
	Trials                  int     `json:"trials"`
	PassedTrials            int     `json:"passed_trials"`
	TrialPassRate           float64 `json:"trial_pass_rate"`
	PassedCriteria          int     `json:"passed_criteria"`
	TotalCriteria           int     `json:"total_criteria"`
	PooledCriterionPassRate float64 `json:"pooled_criterion_pass_rate"`
}

// SuiteReport aggregates results across all tasks and trials in an evaluation run.
type SuiteReport struct {
	Model                   string        `json:"model,omitempty"`
	Trials                  int           `json:"trials,omitempty"`
	TotalTasks              int           `json:"total_tasks"`
	PassedTasks             int           `json:"passed_tasks"`
	PassRate                float64       `json:"pass_rate"`
	TotalCriteria           int           `json:"total_criteria"`
	PassedCriteria          int           `json:"passed_criteria"`
	PooledCriterionPassRate float64       `json:"pooled_criterion_pass_rate"`
	TotalRounds             int           `json:"total_rounds"`
	TotalToolCalls          int           `json:"total_tool_calls"`
	TotalToolErrors         int           `json:"total_tool_errors"`
	ToolFailureRate         float64       `json:"tool_failure_rate"`
	TotalInputTokens        int           `json:"total_input_tokens"`
	TotalOutputTokens       int           `json:"total_output_tokens"`
	TotalCachedTokens       int           `json:"total_cached_tokens"`
	TotalCompactions        int           `json:"total_compactions"`
	TotalLoopGuards         int           `json:"total_loop_guards"`
	TotalLatencyMs          int64         `json:"total_latency_ms"`
	Tasks                   []TaskMetrics `json:"tasks"`
	Summaries               []TaskSummary `json:"summaries,omitempty"`
}

// RunOptions configures multi-trial execution, live providers, filtering,
// timeouts, and full trace exports.
type RunOptions struct {
	Trials          int
	Model           string
	ProviderFactory func(model string, ctxWin int) (ai.Provider, schema.ModelPrice, error)
	TraceDir        string
	TaskTimeout     time.Duration
	TaskFilter      string
}

// ToolCallSummary captures a concise tool invocation outcome for trace files.
type ToolCallSummary struct {
	CallID  string `json:"call_id,omitempty"`
	Tool    string `json:"tool,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
}

// TraceRequest is the JSON-serializable subset of ai.ChatRequest (omitting
// non-serializable callback fields like OnRetry and OnStatus).
type TraceRequest struct {
	Model           string           `json:"model,omitempty"`
	System          string           `json:"system,omitempty"`
	Messages        []schema.Message `json:"messages,omitempty"`
	Tools           []ai.ToolDef     `json:"tools,omitempty"`
	MaxTokens       int              `json:"max_tokens,omitempty"`
	ThinkingBudget  int              `json:"thinking_budget,omitempty"`
	ReasoningEffort string           `json:"reasoning_effort,omitempty"`
	CacheKey        string           `json:"cache_key,omitempty"`
}

func toTraceRequests(reqs []ai.ChatRequest) []TraceRequest {
	if len(reqs) == 0 {
		return nil
	}
	out := make([]TraceRequest, len(reqs))
	for i, r := range reqs {
		out[i] = TraceRequest{
			Model:           r.Model,
			System:          r.System,
			Messages:        r.Messages,
			Tools:           r.Tools,
			MaxTokens:       r.MaxTokens,
			ThinkingBudget:  r.ThinkingBudget,
			ReasoningEffort: r.ReasoningEffort,
			CacheKey:        r.CacheKey,
		}
	}
	return out
}

// TraceRecord is the JSON artifact written to TraceDir for each task trial.
type TraceRecord struct {
	Task      string              `json:"task"`
	Trial     int                 `json:"trial"`
	Model     string              `json:"model"`
	Prompt    string              `json:"prompt"`
	Metrics   TaskMetrics         `json:"metrics"`
	Criteria  []CriterionResult   `json:"criteria,omitempty"`
	FinalText string              `json:"final_text"`
	ToolCalls []ToolCallSummary   `json:"tool_calls,omitempty"`
	Requests  []TraceRequest      `json:"requests,omitempty"`
	Events    []schema.AgentEvent `json:"events,omitempty"`
}

type requestRecorder interface {
	RecordedRequests() []ai.ChatRequest
}

type evalProvider struct {
	mu        sync.Mutex
	responder func(round int, req ai.ChatRequest) []schema.AiEvent
	requests  []ai.ChatRequest
}

func (p *evalProvider) Name() string { return "eval" }
func (p *evalProvider) Close() error { return nil }
func (p *evalProvider) RecordedRequests() []ai.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ai.ChatRequest(nil), p.requests...)
}
func (p *evalProvider) Chat(_ context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	p.mu.Lock()
	round := len(p.requests)
	p.requests = append(p.requests, req)
	p.mu.Unlock()

	evs := p.responder(round, req)
	ch := make(chan schema.AiEvent, len(evs)+2)
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

// RunTask executes one TaskSpec in an isolated temp workspace and SQLite store.
func RunTask(ctx context.Context, spec TaskSpec) TaskMetrics {
	return RunTaskWithOptions(ctx, spec, 1, RunOptions{})
}

// RunTaskWithOptions executes one trial of a TaskSpec with configurable model,
// provider factory, timeout, and trace export.
func RunTaskWithOptions(ctx context.Context, spec TaskSpec, trial int, opts RunOptions) TaskMetrics {
	if trial <= 0 {
		trial = 1
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = "eval/model"
	}
	if opts.TaskTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.TaskTimeout)
		defer cancel()
	}

	start := time.Now()
	m := TaskMetrics{
		Name:  spec.Name,
		Trial: trial,
		Model: model,
	}

	var events []schema.AgentEvent
	var finalText strings.Builder
	var reqs []ai.ChatRequest
	var toolSummaries []ToolCallSummary

	finalize := func() TaskMetrics {
		if m.LatencyMs == 0 {
			m.LatencyMs = time.Since(start).Milliseconds()
		}
		// Ensure criteria totals are populated even on pre-verify failure.
		if m.TotalCriteria == 0 {
			if len(spec.Criteria) > 0 {
				m.TotalCriteria = len(spec.Criteria)
				for _, cr := range spec.Criteria {
					m.Criteria = append(m.Criteria, CriterionResult{
						Name:   cr.Name,
						Passed: false,
						Error:  m.Error,
					})
				}
			} else if spec.Verify != nil {
				m.TotalCriteria = 1
				m.Criteria = append(m.Criteria, CriterionResult{
					Name:   "verify",
					Passed: false,
					Error:  m.Error,
				})
			}
		}
		m.Passed = m.Error == "" && m.PassedCriteria == m.TotalCriteria
		if strings.TrimSpace(opts.TraceDir) != "" {
			_ = writeTraceFile(opts.TraceDir, TraceRecord{
				Task:      spec.Name,
				Trial:     trial,
				Model:     model,
				Prompt:    spec.Prompt,
				Metrics:   m,
				Criteria:  m.Criteria,
				FinalText: finalText.String(),
				ToolCalls: toolSummaries,
				Requests:  toTraceRequests(reqs),
				Events:    events,
			})
		}
		return m
	}

	root, err := os.MkdirTemp("", "affer-eval-*")
	if err != nil {
		m.Error = fmt.Sprintf("mkdirtemp: %v", err)
		return finalize()
	}
	defer os.RemoveAll(root)

	workDir := filepath.Join(root, "workspace")
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		m.Error = fmt.Sprintf("mkdir workspace: %v", err)
		return finalize()
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		m.Error = fmt.Sprintf("mkdir data: %v", err)
		return finalize()
	}

	st, err := storepkg.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		m.Error = fmt.Sprintf("open store: %v", err)
		return finalize()
	}
	defer st.Close()

	sid := fmt.Sprintf("eval_%s_t%d", spec.Name, trial)
	if _, err := st.CreateSession(&schema.Session{
		ID:         sid,
		Title:      spec.Name,
		ProjectDir: workDir,
		Model:      model,
	}); err != nil {
		m.Error = fmt.Sprintf("create session: %v", err)
		return finalize()
	}

	if spec.Setup != nil {
		if err := spec.Setup(workDir, st, sid); err != nil {
			m.Error = fmt.Sprintf("setup: %v", err)
			return finalize()
		}
	}

	ctxWin := spec.ContextWindow
	if ctxWin <= 0 {
		ctxWin = 64_000
	}

	var prov ai.Provider
	price := schema.ModelPrice{ContextWindow: ctxWin, DefaultMaxTokens: 4096}
	if opts.ProviderFactory != nil {
		p, pr, perr := opts.ProviderFactory(model, ctxWin)
		if perr != nil {
			m.Error = fmt.Sprintf("provider: %v", perr)
			return finalize()
		}
		prov = p
		if pr.ContextWindow > 0 || pr.DefaultMaxTokens > 0 {
			price = pr
		}
		defer prov.Close()
	} else {
		if spec.Responder == nil {
			m.Error = "no responder or provider factory configured"
			return finalize()
		}
		prov = &evalProvider{responder: spec.Responder}
	}

	ag := agent.New(agent.Options{
		Store:      st,
		Registry:   tools.NewRegistry(),
		ProjectDir: workDir,
		DataDir:    dataDir,
		Model:      model,
		Hooks: agent.Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return prov, price, nil
			},
			MemoryLoader: func(root string) ([]projectctx.MemoryFile, error) {
				return projectctx.Load(projectctx.Options{
					Root:    root,
					DataDir: dataDir,
				})
			},
			CompactSummarizer: func(_ context.Context, text string) (string, error) {
				return "Compacted session summary.", nil
			},
		},
	})

	ch, err := ag.RunSession(ctx, sid, spec.Prompt, nil)
	if err != nil {
		m.Error = fmt.Sprintf("run session: %v", err)
		return finalize()
	}

	toolIdxByCallID := map[string]int{}
	for ev := range ch {
		events = append(events, ev)
		switch ev.Type {
		case "text_delta":
			finalText.WriteString(ev.Text)
		case "tool_start":
			m.ToolCalls++
			toolIdxByCallID[ev.CallID] = len(toolSummaries)
			toolSummaries = append(toolSummaries, ToolCallSummary{
				CallID: ev.CallID,
				Tool:   ev.Tool,
			})
		case "tool_result":
			if ev.IsError {
				m.ToolErrors++
				if idx, ok := toolIdxByCallID[ev.CallID]; ok {
					toolSummaries[idx].IsError = true
				}
			}
		case "round_end":
			if ev.Usage != nil {
				m.InputTokens += ev.Usage.Input
				m.OutputTokens += ev.Usage.Output
				m.CachedTokens += ev.Usage.CacheRead
			}
		case "compact":
			m.Compactions++
		case "error":
			if m.Error == "" {
				m.Error = ev.Message
			}
		}
	}

	if ctx.Err() != nil && m.Error == "" {
		m.Error = ctx.Err().Error()
	}

	if rr, ok := prov.(requestRecorder); ok {
		reqs = rr.RecordedRequests()
	}

	m.Rounds = len(reqs)
	if m.ToolCalls > 0 {
		m.ToolFailureRate = float64(m.ToolErrors) / float64(m.ToolCalls)
	}
	// Count loop-guard directives surfaced in tool results across requests.
	seenGuard := map[string]bool{}
	for _, r := range reqs {
		for _, msg := range r.Messages {
			for _, pt := range msg.Parts {
				if pt.Type == schema.PartToolResult && strings.Contains(pt.Output, "[loop guard:") && !seenGuard[pt.CallID] {
					seenGuard[pt.CallID] = true
					m.LoopGuards++
				}
			}
		}
	}
	m.LatencyMs = time.Since(start).Milliseconds()

	if m.Error == "" {
		vctx := &VerifyContext{
			Dir:       workDir,
			Store:     st,
			SessionID: sid,
			FinalText: finalText.String(),
			Requests:  reqs,
			Events:    events,
			Metrics:   m,
		}
		if len(spec.Criteria) > 0 {
			var failures []string
			for _, cr := range spec.Criteria {
				res := CriterionResult{Name: cr.Name, Passed: true}
				if cr.Check != nil {
					if cerr := cr.Check(vctx); cerr != nil {
						res.Passed = false
						res.Error = cerr.Error()
						failures = append(failures, fmt.Sprintf("%s: %v", cr.Name, cerr))
					}
				}
				m.Criteria = append(m.Criteria, res)
				m.TotalCriteria++
				if res.Passed {
					m.PassedCriteria++
				}
			}
			if spec.Verify != nil {
				if verr := spec.Verify(vctx); verr != nil {
					failures = append(failures, fmt.Sprintf("verify: %v", verr))
				}
			}
			if len(failures) > 0 {
				m.Error = strings.Join(failures, "; ")
			}
		} else if spec.Verify != nil {
			res := CriterionResult{Name: "verify", Passed: true}
			m.TotalCriteria = 1
			if verr := spec.Verify(vctx); verr != nil {
				res.Passed = false
				res.Error = verr.Error()
				m.Error = fmt.Sprintf("verify: %v", verr)
			} else {
				m.PassedCriteria = 1
			}
			m.Criteria = append(m.Criteria, res)
		}
	}

	return finalize()
}

// RunSuite executes all tasks once using their scripted Responders, aggregates
// metrics, and optionally writes JSON to jsonOutPath when non-empty.
func RunSuite(ctx context.Context, tasks []TaskSpec, jsonOutPath string) SuiteReport {
	return RunSuiteWithOptions(ctx, tasks, RunOptions{}, jsonOutPath)
}

// RunSuiteWithOptions executes filtered tasks across opts.Trials trials,
// aggregates per-task and pooled rubric metrics, and optionally writes JSON.
func RunSuiteWithOptions(ctx context.Context, tasks []TaskSpec, opts RunOptions, jsonOutPath string) SuiteReport {
	filtered := filterTasks(tasks, opts.TaskFilter)
	trials := opts.Trials
	if trials <= 0 {
		trials = 1
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = "eval/model"
	}

	report := SuiteReport{
		Model:     model,
		Trials:    trials,
		Tasks:     make([]TaskMetrics, 0, len(filtered)*trials),
		Summaries: make([]TaskSummary, 0, len(filtered)),
	}

	for _, task := range filtered {
		sum := TaskSummary{
			Name:   task.Name,
			Trials: trials,
		}
		for trial := 1; trial <= trials; trial++ {
			tm := RunTaskWithOptions(ctx, task, trial, opts)
			report.Tasks = append(report.Tasks, tm)
			report.TotalTasks++
			if tm.Passed {
				report.PassedTasks++
				sum.PassedTrials++
			}
			report.TotalCriteria += tm.TotalCriteria
			report.PassedCriteria += tm.PassedCriteria
			sum.TotalCriteria += tm.TotalCriteria
			sum.PassedCriteria += tm.PassedCriteria

			report.TotalRounds += tm.Rounds
			report.TotalToolCalls += tm.ToolCalls
			report.TotalToolErrors += tm.ToolErrors
			report.TotalInputTokens += tm.InputTokens
			report.TotalOutputTokens += tm.OutputTokens
			report.TotalCachedTokens += tm.CachedTokens
			report.TotalCompactions += tm.Compactions
			report.TotalLoopGuards += tm.LoopGuards
			report.TotalLatencyMs += tm.LatencyMs
		}
		if sum.Trials > 0 {
			sum.TrialPassRate = float64(sum.PassedTrials) / float64(sum.Trials)
		}
		if sum.TotalCriteria > 0 {
			sum.PooledCriterionPassRate = float64(sum.PassedCriteria) / float64(sum.TotalCriteria)
		}
		report.Summaries = append(report.Summaries, sum)
	}

	if report.TotalTasks > 0 {
		report.PassRate = float64(report.PassedTasks) / float64(report.TotalTasks)
	}
	if report.TotalCriteria > 0 {
		report.PooledCriterionPassRate = float64(report.PassedCriteria) / float64(report.TotalCriteria)
	}
	if report.TotalToolCalls > 0 {
		report.ToolFailureRate = float64(report.TotalToolErrors) / float64(report.TotalToolCalls)
	}
	if strings.TrimSpace(jsonOutPath) != "" {
		if dir := filepath.Dir(jsonOutPath); dir != "" && dir != "." {
			_ = os.MkdirAll(dir, 0o755)
		}
		if raw, err := json.MarshalIndent(report, "", "  "); err == nil {
			_ = os.WriteFile(jsonOutPath, append(raw, '\n'), 0o644)
		}
	}
	return report
}

func filterTasks(tasks []TaskSpec, filter string) []TaskSpec {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return tasks
	}
	rawParts := strings.Split(filter, ",")
	tokens := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		if t := strings.ToLower(strings.TrimSpace(p)); t != "" {
			tokens = append(tokens, t)
		}
	}
	if len(tokens) == 0 {
		return tasks
	}
	out := make([]TaskSpec, 0, len(tasks))
	for _, task := range tasks {
		nameLower := strings.ToLower(task.Name)
		for _, tok := range tokens {
			if nameLower == tok || strings.Contains(nameLower, tok) {
				out = append(out, task)
				break
			}
		}
	}
	return out
}

func sanitizeTraceName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "task"
	}
	return b.String()
}

func writeTraceFile(dir string, rec TraceRecord) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	name := fmt.Sprintf("%s_trial%d.json", sanitizeTraceName(rec.Task), rec.Trial)
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), append(raw, '\n'), 0o644)
}
