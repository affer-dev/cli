package agent

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/tools"
)

type auditCaptureProvider struct {
	fakeProvider
	requests []ai.ChatRequest
}

func (p *auditCaptureProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	p.requests = append(p.requests, req)
	return p.fakeProvider.Chat(ctx, req)
}

func TestAgentSendsRuntimeContextAndConfiguredEffort(t *testing.T) {
	env, dir := newEnv(t)
	capture := &auditCaptureProvider{fakeProvider: fakeProvider{scripts: [][]schema.AiEvent{textScript("done")}}}
	env.ag.opts.Hooks.ResolveProvider = resolver(capture)
	env.ag.opts.MaxTokens = 16384
	env.ag.opts.ReasoningEffort = "high"
	env.ag.opts.System = "Custom instructions remain in force."
	ch, err := env.ag.RunSession(context.Background(), "s1", "do the work", nil)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, ch)
	if len(capture.requests) != 1 {
		t.Fatalf("requests=%d", len(capture.requests))
	}
	req := capture.requests[0]
	contextText := req.System
	for _, message := range req.Messages {
		for _, part := range message.Parts {
			if part.Type == schema.PartContext {
				contextText += "\n" + part.Text
			}
		}
	}
	if req.ReasoningEffort != "high" || req.ThinkingBudget != 8192 || req.MaxTokens != 16384 {
		t.Fatalf("agent dropped configured tuning: effort=%q, budget=%d, max=%d", req.ReasoningEffort, req.ThinkingBudget, req.MaxTokens)
	}
	for _, expected := range []string{"Custom instructions remain in force.", "OS: " + runtime.GOOS,
		fmt.Sprintf("%q", dir), time.Now().Format("2006-01-02"), "Git status"} {
		if !strings.Contains(contextText, expected) {
			t.Errorf("runtime prompt missing %q", expected)
		}
	}
}

func TestDefaultAgentContinuesBeyond25Rounds(t *testing.T) {
	env, _ := newEnv(t)
	for i := 0; i < 30; i++ {
		env.fp.scripts = append(env.fp.scripts, []schema.AiEvent{
			{Type: "tool_call", CallID: fmt.Sprintf("call-%d", i), Tool: "ls", Args: map[string]any{"path": "."}},
			{Type: "end", StopReason: schema.StopToolUse},
		})
	}
	env.fp.scripts = append(env.fp.scripts, textScript("Finished the long task."))
	ch, err := env.ag.RunSession(context.Background(), "s1", "long task", nil)
	if err != nil {
		t.Fatal(err)
	}
	evs := drain(t, ch)
	complete := findEvent(evs, "complete")
	if complete == nil || complete.Reason != schema.CompleteDone || env.fp.call != 31 {
		t.Fatalf("task stopped early: completion=%+v, rounds=%d", complete, env.fp.call)
	}
}

func TestExplicitAgentRoundLimitReportsIncomplete(t *testing.T) {
	env, _ := newEnv(t)
	env.ag.opts.MaxRounds = 1
	env.fp.scripts = [][]schema.AiEvent{{
		{Type: "tool_call", CallID: "call", Tool: "ls", Args: map[string]any{"path": "."}},
		{Type: "end", StopReason: schema.StopToolUse},
	}}
	ch, err := env.ag.RunSession(context.Background(), "s1", "work", nil)
	if err != nil {
		t.Fatal(err)
	}
	done := findEvent(drain(t, ch), "complete")
	if done == nil || done.Reason != schema.CompleteMaxRounds ||
		!strings.Contains(done.Message, "1 model rounds") || !strings.Contains(done.Message, "incomplete") {
		t.Fatalf("limit must be explicit and actionable: %+v", done)
	}
}

func taskEventStream(events ...schema.AgentEvent) <-chan schema.AgentEvent {
	ch := make(chan schema.AgentEvent, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch
}

func TestCollectTaskResultReturnsOnlyFinalAnswer(t *testing.T) {
	text, err := CollectTaskResult(taskEventStream(
		schema.AgentEvent{Type: "text_delta", Text: "I will investigate the parser."},
		schema.AgentEvent{Type: "round_end"},
		schema.AgentEvent{Type: "reasoning_delta", Text: "private reasoning"},
		schema.AgentEvent{Type: "text_delta", Text: "<think>private scratch</think>Found "},
		schema.AgentEvent{Type: "text_delta", Text: "the parser in parser.go."},
		schema.AgentEvent{Type: "round_end"},
		schema.AgentEvent{Type: "complete", Reason: schema.CompleteDone},
	))
	if err != nil || text != "Found the parser in parser.go." {
		t.Fatalf("unexpected helper result: %q, %v", text, err)
	}
}

func TestCollectTaskResultSurfacesIncompleteRuns(t *testing.T) {
	for _, reason := range []schema.CompletionReason{
		schema.CompleteMaxRounds, schema.CompleteMaxTokens, schema.CompleteAborted,
		schema.CompletePermissionDenied, schema.CompleteError,
	} {
		t.Run(string(reason), func(t *testing.T) {
			text, err := CollectTaskResult(taskEventStream(
				schema.AgentEvent{Type: "text_delta", Text: "Partial finding"},
				schema.AgentEvent{Type: "round_end"},
				schema.AgentEvent{Type: "complete", Reason: reason, Message: "limit or error"},
			))
			if text != "Partial finding" || err == nil || !strings.Contains(err.Error(), string(reason)) {
				t.Fatalf("hidden helper failure: %q, %v", text, err)
			}
		})
	}
	if _, err := CollectTaskResult(taskEventStream()); err == nil {
		t.Fatal("missing completion was treated as success")
	}
	if _, err := CollectTaskResult(taskEventStream(schema.AgentEvent{Type: "complete", Reason: schema.CompleteDone})); err == nil {
		t.Fatal("empty helper answer was treated as success")
	}
}

func TestCollectTaskResultBoundsUnicodeFinalAnswer(t *testing.T) {
	text, err := CollectTaskResult(taskEventStream(
		schema.AgentEvent{Type: "text_delta", Text: strings.Repeat("界", 100000)},
		schema.AgentEvent{Type: "round_end"},
		schema.AgentEvent{Type: "complete", Reason: schema.CompleteDone},
	))
	if err != nil || len(text) > tools.MaxOutputBytes || !utf8.ValidString(text) ||
		!strings.Contains(text, "truncated") {
		t.Fatalf("invalid bounded helper answer: bytes=%d, valid=%v, err=%v", len(text), utf8.ValidString(text), err)
	}
}

func TestCollectTaskResultOmitsUnclosedThinking(t *testing.T) {
	text, err := CollectTaskResult(taskEventStream(
		schema.AgentEvent{Type: "text_delta", Text: "Partial finding.<think>private scratch"},
		schema.AgentEvent{Type: "complete", Reason: schema.CompleteAborted},
	))
	if err == nil || text != "Partial finding." {
		t.Fatalf("unclosed scratch block leaked: %q, %v", text, err)
	}
}
