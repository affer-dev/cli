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

// TaskSpec defines one repeatable offline evaluation task against the real
// agent, tools, and store pipeline.
type TaskSpec struct {
	Name          string
	Description   string
	Prompt        string
	ContextWindow int
	Setup         func(dir string, st *storepkg.Store, sessionID string) error
	Responder     func(round int, req ai.ChatRequest) []schema.AiEvent
	Verify        func(v *VerifyContext) error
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

// TaskMetrics captures structured telemetry for a single eval task run.
type TaskMetrics struct {
	Name            string  `json:"name"`
	Passed          bool    `json:"passed"`
	Error           string  `json:"error,omitempty"`
	Rounds          int     `json:"rounds"`
	ToolCalls       int     `json:"tool_calls"`
	ToolErrors      int     `json:"tool_errors"`
	ToolFailureRate float64 `json:"tool_failure_rate"`
	InputTokens     int     `json:"input_tokens"`
	OutputTokens    int     `json:"output_tokens"`
	CachedTokens    int     `json:"cached_tokens"`
	Compactions     int     `json:"compactions"`
	LoopGuards      int     `json:"loop_guards"`
	LatencyMs       int64   `json:"latency_ms"`
}

// SuiteReport aggregates results across all tasks in an evaluation run.
type SuiteReport struct {
	TotalTasks        int           `json:"total_tasks"`
	PassedTasks       int           `json:"passed_tasks"`
	PassRate          float64       `json:"pass_rate"`
	TotalRounds       int           `json:"total_rounds"`
	TotalToolCalls    int           `json:"total_tool_calls"`
	TotalToolErrors   int           `json:"total_tool_errors"`
	ToolFailureRate   float64       `json:"tool_failure_rate"`
	TotalInputTokens  int           `json:"total_input_tokens"`
	TotalOutputTokens int           `json:"total_output_tokens"`
	TotalCachedTokens int           `json:"total_cached_tokens"`
	TotalCompactions  int           `json:"total_compactions"`
	TotalLoopGuards   int           `json:"total_loop_guards"`
	TotalLatencyMs    int64         `json:"total_latency_ms"`
	Tasks             []TaskMetrics `json:"tasks"`
}

type evalProvider struct {
	mu        sync.Mutex
	responder func(round int, req ai.ChatRequest) []schema.AiEvent
	requests  []ai.ChatRequest
}

func (p *evalProvider) Name() string { return "eval" }
func (p *evalProvider) Close() error { return nil }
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
	start := time.Now()
	m := TaskMetrics{Name: spec.Name}

	root, err := os.MkdirTemp("", "affer-eval-*")
	if err != nil {
		m.Error = fmt.Sprintf("mkdirtemp: %v", err)
		return m
	}
	defer os.RemoveAll(root)

	workDir := filepath.Join(root, "workspace")
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		m.Error = fmt.Sprintf("mkdir workspace: %v", err)
		return m
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		m.Error = fmt.Sprintf("mkdir data: %v", err)
		return m
	}

	st, err := storepkg.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		m.Error = fmt.Sprintf("open store: %v", err)
		return m
	}
	defer st.Close()

	sid := "eval_" + spec.Name
	if _, err := st.CreateSession(&schema.Session{
		ID:         sid,
		Title:      spec.Name,
		ProjectDir: workDir,
		Model:      "eval/model",
	}); err != nil {
		m.Error = fmt.Sprintf("create session: %v", err)
		return m
	}

	if spec.Setup != nil {
		if err := spec.Setup(workDir, st, sid); err != nil {
			m.Error = fmt.Sprintf("setup: %v", err)
			return m
		}
	}

	ctxWin := spec.ContextWindow
	if ctxWin <= 0 {
		ctxWin = 64_000
	}
	prov := &evalProvider{responder: spec.Responder}
	ag := agent.New(agent.Options{
		Store:      st,
		Registry:   tools.NewRegistry(),
		ProjectDir: workDir,
		DataDir:    dataDir,
		Model:      "eval/model",
		Hooks: agent.Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return prov, schema.ModelPrice{ContextWindow: ctxWin, DefaultMaxTokens: 4096}, nil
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

	var events []schema.AgentEvent
	var finalText strings.Builder
	ch, err := ag.RunSession(ctx, sid, spec.Prompt, nil)
	if err != nil {
		m.Error = fmt.Sprintf("run session: %v", err)
		m.LatencyMs = time.Since(start).Milliseconds()
		return m
	}
	for ev := range ch {
		events = append(events, ev)
		switch ev.Type {
		case "text_delta":
			finalText.WriteString(ev.Text)
		case "tool_start":
			m.ToolCalls++
		case "tool_result":
			if ev.IsError {
				m.ToolErrors++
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

	prov.mu.Lock()
	reqs := append([]ai.ChatRequest(nil), prov.requests...)
	prov.mu.Unlock()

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

	if m.Error == "" && spec.Verify != nil {
		vctx := &VerifyContext{
			Dir:       workDir,
			Store:     st,
			SessionID: sid,
			FinalText: finalText.String(),
			Requests:  reqs,
			Events:    events,
			Metrics:   m,
		}
		if err := spec.Verify(vctx); err != nil {
			m.Error = fmt.Sprintf("verify: %v", err)
		}
	}
	m.Passed = m.Error == ""
	return m
}

// RunSuite executes all tasks, aggregates metrics, and optionally writes JSON
// to jsonOutPath when non-empty.
func RunSuite(ctx context.Context, tasks []TaskSpec, jsonOutPath string) SuiteReport {
	report := SuiteReport{
		TotalTasks: len(tasks),
		Tasks:      make([]TaskMetrics, 0, len(tasks)),
	}
	for _, task := range tasks {
		tm := RunTask(ctx, task)
		report.Tasks = append(report.Tasks, tm)
		if tm.Passed {
			report.PassedTasks++
		}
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
	if report.TotalTasks > 0 {
		report.PassRate = float64(report.PassedTasks) / float64(report.TotalTasks)
	}
	if report.TotalToolCalls > 0 {
		report.ToolFailureRate = float64(report.TotalToolErrors) / float64(report.TotalToolCalls)
	}
	if strings.TrimSpace(jsonOutPath) != "" {
		if raw, err := json.MarshalIndent(report, "", "  "); err == nil {
			_ = os.WriteFile(jsonOutPath, append(raw, '\n'), 0o644)
		}
	}
	return report
}
