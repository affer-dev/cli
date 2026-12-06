package rsi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/agent"
	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

// EvalOptions controls one offline benchmark / gate execution.
type EvalOptions struct {
	Spec          *harness.Spec
	BaselineSpec  *harness.Spec // optional spec to compare candidate against offline
	Cases         []EvalCase
	Category      string // optional filter
	CaseID        string // optional id/prefix filter
	HistoryPath   string // optional eval-history.jsonl path for baseline & append
	RecordHistory bool
}

// EvalCaseResult captures the outcome of executing one offline EvalCase.
type EvalCaseResult struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	Category        string         `json:"category,omitempty"`
	Source          string         `json:"source,omitempty"`
	SIMID           string         `json:"simID,omitempty"`
	Model           string         `json:"model"`
	Passed          bool           `json:"passed"`
	DurationMs      int64          `json:"durationMs"`
	HarnessVersion  string         `json:"harnessVersion,omitempty"`
	CompleteReason  string         `json:"completeReason,omitempty"`
	SignalsObserved []FailureClass `json:"signalsObserved,omitempty"`
	Failures        []string       `json:"failures,omitempty"`
}

// EvalReport summarizes an entire offline harness gate run.
type EvalReport struct {
	Timestamp        int64            `json:"timestamp"`
	HarnessVersion   string           `json:"harnessVersion"`
	TotalCases       int              `json:"totalCases"`
	PassedCases      int              `json:"passedCases"`
	FailedCases      int              `json:"failedCases"`
	PassRate         float64          `json:"passRate"`
	SignalCount      int              `json:"signalCount"`
	GatePassed       bool             `json:"gatePassed"`
	DurationMs       int64            `json:"durationMs"`
	BaselineVersion  string           `json:"baselineVersion,omitempty"`
	BaselinePassRate float64          `json:"baselinePassRate,omitempty"`
	DeltaPassRate    float64          `json:"deltaPassRate,omitempty"`
	HasBaseline      bool             `json:"hasBaseline,omitempty"`
	ImprovedCases    []string         `json:"improvedCases,omitempty"`
	RegressedCases   []string         `json:"regressedCases,omitempty"`
	Results          []EvalCaseResult `json:"results"`
}

// RunEvalSuite runs all matching EvalCases offline against opts.Spec using the
// real agent loop, tool registry, permission engine, and SIM analyzer.
func RunEvalSuite(opts EvalOptions) (*EvalReport, error) {
	spec := opts.Spec
	if spec == nil {
		spec = harness.DefaultSpec()
	}
	cases := filterEvalCases(opts.Cases, opts.Category, opts.CaseID)
	if len(opts.Cases) == 0 && opts.Category == "" && opts.CaseID == "" {
		cases = BuiltinEvalCases()
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("rsi eval: no matching eval cases")
	}

	start := time.Now()
	report := &EvalReport{
		Timestamp:      start.UnixMilli(),
		HarnessVersion: spec.Version,
		TotalCases:     len(cases),
		Results:        make([]EvalCaseResult, 0, len(cases)),
	}

	passedMap := make(map[string]bool, len(cases))
	for _, ec := range cases {
		res := runSingleEvalCase(ec, spec)
		report.Results = append(report.Results, res)
		passedMap[res.ID] = res.Passed
		report.SignalCount += len(res.SignalsObserved)
		if res.Passed {
			report.PassedCases++
		} else {
			report.FailedCases++
		}
	}
	if report.TotalCases > 0 {
		report.PassRate = float64(report.PassedCases) / float64(report.TotalCases)
	}
	report.GatePassed = report.FailedCases == 0
	report.DurationMs = time.Since(start).Milliseconds()

	if opts.BaselineSpec != nil {
		baseRep, err := RunEvalSuite(EvalOptions{
			Spec:  opts.BaselineSpec,
			Cases: cases,
		})
		if err == nil && baseRep != nil {
			report.HasBaseline = true
			report.BaselineVersion = baseRep.HarnessVersion
			report.BaselinePassRate = baseRep.PassRate
			report.DeltaPassRate = report.PassRate - baseRep.PassRate
			for _, br := range baseRep.Results {
				candPass := passedMap[br.ID]
				if !br.Passed && candPass {
					report.ImprovedCases = append(report.ImprovedCases, br.ID)
				} else if br.Passed && !candPass {
					report.RegressedCases = append(report.RegressedCases, br.ID)
				}
			}
		}
	} else if opts.HistoryPath != "" {
		if hist, err := LoadEvalHistory(opts.HistoryPath); err == nil && len(hist) > 0 {
			prev := hist[len(hist)-1]
			report.HasBaseline = true
			report.BaselineVersion = prev.HarnessVersion
			report.BaselinePassRate = prev.PassRate
			report.DeltaPassRate = report.PassRate - prev.PassRate
		}
	}

	if opts.RecordHistory && opts.HistoryPath != "" {
		_ = AppendEvalHistory(opts.HistoryPath, EvalHistoryRecord{
			Timestamp:      report.Timestamp,
			HarnessVersion: report.HarnessVersion,
			TotalCases:     report.TotalCases,
			PassedCases:    report.PassedCases,
			FailedCases:    report.FailedCases,
			PassRate:       report.PassRate,
			SignalCount:    report.SignalCount,
			GatePassed:     report.GatePassed,
		})
	}

	return report, nil
}

func filterEvalCases(cases []EvalCase, category, caseID string) []EvalCase {
	cat := strings.ToLower(strings.TrimSpace(category))
	cid := strings.ToLower(strings.TrimSpace(caseID))
	if cat == "" && cid == "" {
		return cases
	}
	var out []EvalCase
	for _, ec := range cases {
		if cat != "" && strings.ToLower(ec.Category) != cat {
			continue
		}
		if cid != "" && !strings.HasPrefix(strings.ToLower(ec.ID), cid) {
			continue
		}
		out = append(out, ec)
	}
	return out
}

func runSingleEvalCase(ec EvalCase, spec *harness.Spec) EvalCaseResult {
	start := time.Now()
	res := EvalCaseResult{
		ID:             ec.ID,
		Name:           ec.Name,
		Category:       ec.Category,
		Source:         ec.Source,
		SIMID:          ec.SIMID,
		Model:          nonEmpty(ec.Model, "openrouter/eval-model"),
		HarnessVersion: spec.Version,
	}
	fail := func(msg string) {
		res.Failures = append(res.Failures, msg)
	}

	tmpDir, err := os.MkdirTemp("", "affer-rsi-eval-*")
	if err != nil {
		fail("create sandbox dir: " + err.Error())
		return res
	}
	defer os.RemoveAll(tmpDir)

	workDir := filepath.Join(tmpDir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		fail("create work dir: " + err.Error())
		return res
	}
	for rel, content := range ec.Files {
		dst, err := evalSeedPath(workDir, rel)
		if err != nil {
			fail(err.Error())
			return res
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			fail(fmt.Sprintf("seed file dir %s: %v", rel, err))
			return res
		}
		if err := os.WriteFile(dst, []byte(content), 0o644); err != nil {
			fail(fmt.Sprintf("seed file %s: %v", rel, err))
			return res
		}
	}

	st, err := store.Open(filepath.Join(tmpDir, "state.db"))
	if err != nil {
		fail("open temp store: " + err.Error())
		return res
	}
	defer st.Close()

	sid := "eval_" + ec.ID
	now := time.Now().UnixMilli()
	permMode := permissions.ModeBypass
	if strings.TrimSpace(ec.PermissionMode) != "" {
		permMode = permissions.NormalizeMode(permissions.Mode(ec.PermissionMode))
	}
	if _, err := st.CreateSession(&schema.Session{
		ID:             sid,
		SessionID:      sid,
		ProjectDir:     workDir,
		Model:          res.Model,
		PermissionMode: string(permMode),
		HarnessVersion: spec.Version,
		TimeCreated:    now,
		TimeUpdated:    now,
	}); err != nil {
		fail("create temp session: " + err.Error())
		return res
	}

	prov := &evalScriptProvider{rounds: ec.Rounds}
	ag := agent.New(agent.Options{
		Model:      res.Model,
		ProjectDir: workDir,
		Store:      st,
		Registry:   tools.NewRegistry(),
		Perm:       &permissions.Engine{Cfg: permissions.Config{Mode: permMode}, Session: &permissions.Session{Allowed: map[string]bool{}}},
		Harness:    spec,
		ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
			return prov, schema.ModelPrice{
				Input: 0, Output: 0, ContextWindow: 128000, DefaultMaxTokens: 4096,
			}, nil
		},
		AskPermission: func(permissions.ToolCall, string) (permissions.Tier, error) {
			return permissions.TierDeny, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	ch, err := ag.RunSession(ctx, sid, ec.Prompt, nil)
	if err != nil {
		fail("RunSession failed: " + err.Error())
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}

	var textOut strings.Builder
	var completeReason schema.CompletionReason
	toolResByID := map[string]schema.AgentEvent{}
	toolResByName := map[string]schema.AgentEvent{}
	for ev := range ch {
		switch ev.Type {
		case "text_delta":
			textOut.WriteString(ev.Text)
		case "tool_result":
			if ev.CallID != "" {
				toolResByID[ev.CallID] = ev
			}
			if ev.Tool != "" {
				toolResByName[strings.ToLower(ev.Tool)] = ev
			}
		case "complete":
			completeReason = ev.Reason
		}
	}
	res.CompleteReason = string(completeReason)

	reqs := prov.capturedRequests()
	if len(reqs) == 0 {
		fail("provider received zero ChatRequests")
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}
	firstReq := reqs[0]

	if ec.Expect.CompleteReason != "" && completeReason != ec.Expect.CompleteReason {
		fail(fmt.Sprintf("completeReason=%q want %q", completeReason, ec.Expect.CompleteReason))
	}
	for _, needle := range ec.Expect.PromptContains {
		if !strings.Contains(firstReq.System, needle) {
			fail(fmt.Sprintf("system prompt missing %q", needle))
		}
	}
	for _, excluded := range ec.Expect.PromptExcludes {
		if strings.Contains(firstReq.System, excluded) {
			fail(fmt.Sprintf("system prompt unexpectedly contained %q", excluded))
		}
	}

	exposedTools := make(map[string]bool, len(firstReq.Tools))
	for _, td := range firstReq.Tools {
		exposedTools[strings.ToLower(td.Name)] = true
	}
	for _, reqTool := range ec.Expect.ToolsPresent {
		if !exposedTools[strings.ToLower(reqTool)] {
			fail(fmt.Sprintf("expected tool %q in schema", reqTool))
		}
	}
	for _, banTool := range ec.Expect.ToolsAbsent {
		if exposedTools[strings.ToLower(banTool)] {
			fail(fmt.Sprintf("tool %q should be absent from schema", banTool))
		}
	}

	lookupResult := func(key string) (schema.AgentEvent, bool) {
		if ev, ok := toolResByID[key]; ok {
			return ev, true
		}
		ev, ok := toolResByName[strings.ToLower(key)]
		return ev, ok
	}
	for key, wantErr := range ec.Expect.ToolErrorExpected {
		ev, ok := lookupResult(key)
		if !ok {
			fail(fmt.Sprintf("missing tool_result for %q", key))
			continue
		}
		if ev.IsError != wantErr {
			fail(fmt.Sprintf("tool %q IsError=%v want %v (output=%q)", key, ev.IsError, wantErr, ev.Output))
		}
	}
	for key, substr := range ec.Expect.ToolOutputContains {
		ev, ok := lookupResult(key)
		if !ok {
			fail(fmt.Sprintf("missing tool_result for %q", key))
			continue
		}
		if !strings.Contains(ev.Output, substr) {
			fail(fmt.Sprintf("tool %q output missing %q (got %q)", key, substr, ev.Output))
		}
	}
	renderedText := textOut.String()
	for _, substr := range ec.Expect.TextContains {
		if !strings.Contains(renderedText, substr) {
			fail(fmt.Sprintf("assistant text missing %q (got %q)", substr, renderedText))
		}
	}

	if ec.Expect.RecordTurnVersion {
		turns, err := st.ListTurns(sid, 10, 0)
		if err != nil || len(turns.Turns) == 0 {
			fail(fmt.Sprintf("expected recorded session turn, err=%v", err))
		} else if turns.Turns[0].HarnessVersion != spec.Version {
			fail(fmt.Sprintf("turn harness_version=%q want %q", turns.Turns[0].HarnessVersion, spec.Version))
		}
	}

	// Inspect generated session history with Phase 1 SIM signal extractor.
	sess, err := st.GetSession(sid)
	if err == nil {
		if msgs, herr := st.History(sid, true); herr == nil {
			sigs := AnalyzeSession(sess, msgs)
			for _, s := range sigs {
				res.SignalsObserved = append(res.SignalsObserved, s.Class)
				if containsFailureClass(ec.Expect.ForbiddenSignalClasses, s.Class) {
					fail(fmt.Sprintf("forbidden signal observed: %s (%s)", s.Class, s.Signature))
				}
				if ec.Expect.StrictZeroSignals {
					fail(fmt.Sprintf("unexpected signal in zero-friction case: %s (%s)", s.Class, s.Signature))
				}
				if len(ec.Expect.AllowedSignalClasses) > 0 && !containsFailureClass(ec.Expect.AllowedSignalClasses, s.Class) {
					fail(fmt.Sprintf("disallowed signal %s (%s)", s.Class, s.Signature))
				}
			}
			if ec.Expect.MaxSignalCount > 0 && len(sigs) > ec.Expect.MaxSignalCount {
				fail(fmt.Sprintf("signal count %d exceeded max %d", len(sigs), ec.Expect.MaxSignalCount))
			}
		}
	}

	res.Passed = len(res.Failures) == 0
	res.DurationMs = time.Since(start).Milliseconds()
	return res
}

type evalScriptProvider struct {
	mu     sync.Mutex
	rounds []EvalScriptRound
	call   int
	reqs   []ai.ChatRequest
}

func (p *evalScriptProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	p.mu.Lock()
	idx := p.call
	p.call++
	p.reqs = append(p.reqs, req)
	var round EvalScriptRound
	hasRound := idx < len(p.rounds)
	if hasRound {
		round = p.rounds[idx]
	}
	p.mu.Unlock()

	ch := make(chan schema.AiEvent, 16)
	if !hasRound {
		ch <- schema.AiEvent{Type: "end", StopReason: schema.StopEndTurn}
		close(ch)
		return ch, nil
	}
	if round.Text != "" {
		ch <- schema.AiEvent{Type: "text_delta", Text: round.Text}
	}
	for ci, tc := range round.ToolCalls {
		cid := tc.CallID
		if cid == "" {
			cid = fmt.Sprintf("eval_%d_%d", idx+1, ci+1)
		}
		ev := schema.AiEvent{
			Type:        "tool_call",
			CallID:      cid,
			Tool:        tc.Tool,
			Args:        tc.Args,
			InvalidArgs: tc.InvalidArgs,
		}
		if ev.Args == nil && ev.InvalidArgs == "" {
			ev.Args = map[string]any{}
		}
		ch <- ev
	}
	stop := round.StopReason
	if stop == "" {
		if len(round.ToolCalls) > 0 {
			stop = schema.StopToolUse
		} else {
			stop = schema.StopEndTurn
		}
	}
	ch <- schema.AiEvent{Type: "usage", Usage: &schema.Usage{Input: 50, Output: 20}}
	ch <- schema.AiEvent{Type: "end", StopReason: stop}
	close(ch)
	return ch, nil
}

func (p *evalScriptProvider) Close() error { return nil }

func (p *evalScriptProvider) capturedRequests() []ai.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ai.ChatRequest, len(p.reqs))
	copy(out, p.reqs)
	return out
}

// evalSeedPath resolves an eval case's seed-file key inside workDir. Eval
// cases can come from a cloned repository (.affer/harness/evals), so keys that
// are absolute or climb out with ".." must not write outside the sandbox.
func evalSeedPath(workDir, rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if rel == "" || filepath.IsAbs(clean) || filepath.VolumeName(clean) != "" ||
		clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("seed file %q: path must be relative and stay inside the eval workspace", rel)
	}
	return filepath.Join(workDir, clean), nil
}
