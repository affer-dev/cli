package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/compact"
	"github.com/affer-dev/affer/internal/schema"
	storepkg "github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

func TestSessionTurnLimitRecoveryRotatesKeyAndPreservesActiveTurn(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(map[bool]string{false: "streamed", true: "returned"}[direct], func(t *testing.T) {
			env, _ := newEnv(t)
			var requests []ai.ChatRequest
			p := &recoveryProvider{onRequest: func(req ai.ChatRequest) (chan schema.AiEvent, error) {
				requests = append(requests, req)
				if len(requests) == 1 {
					if direct {
						return nil, errors.New("session_turn_limit_exceeded: reached 100 model turns")
					}
					return recoveryStream(schema.AiEvent{Type: "error", Status: 400, Message: "session_turn_limit_exceeded"}), nil
				}
				return recoveryStream(textScript("continued")...), nil
			}}
			env.ag.opts.Hooks.ResolveProvider = resolver(p)
			env.ag.opts.Hooks.CompactSummarizer = func(context.Context, string) (string, error) { return "older context", nil }
			ch, err := env.ag.RunSession(context.Background(), "s1", "finish my task", nil)
			if err != nil {
				t.Fatal(err)
			}
			events := drain(t, ch)
			if done := findEvent(events, "complete"); done == nil || done.Reason != schema.CompleteDone {
				t.Fatalf("recovery failed: %+v", events)
			}
			if findEvent(events, "compact") == nil || len(requests) != 2 {
				t.Fatalf("expected compaction and one retry: %+v", events)
			}
			if requests[0].CacheKey == requests[1].CacheKey || len(requests[1].CacheKey) > 64 {
				t.Fatalf("cache key was not rotated within provider limit: %q -> %q", requests[0].CacheKey, requests[1].CacheKey)
			}
			var activePrompt, summary bool
			for _, msg := range requests[1].Messages {
				for _, part := range msg.Parts {
					activePrompt = activePrompt || part.Text == "finish my task"
					summary = summary || strings.HasPrefix(part.Text, compact.SummaryMarker)
				}
			}
			if !activePrompt || !summary {
				t.Fatalf("retry lost summary or active turn: %+v", requests[1].Messages)
			}
		})
	}
}

func TestSessionTurnLimitRecoveryStopsAfterOneRetry(t *testing.T) {
	env, _ := newEnv(t)
	for range 4 {
		env.fp.scripts = append(env.fp.scripts, []schema.AiEvent{{Type: "error", Status: 400, Message: "session_turn_limit_exceeded"}})
	}
	ch, err := env.ag.RunSession(context.Background(), "s1", "continue", nil)
	if err != nil {
		t.Fatal(err)
	}
	events := drain(t, ch)
	if env.fp.call != 2 {
		t.Fatalf("provider calls=%d, want 2", env.fp.call)
	}
	if done := findEvent(events, "complete"); done == nil || done.Reason != schema.CompleteError || !strings.Contains(done.Message, "/new") {
		t.Fatalf("unexpected completion: %+v", done)
	}
}

func TestTurnLimitCompactsActiveToolExchange(t *testing.T) {
	env, _ := newEnv(t)
	var requests []ai.ChatRequest
	p := &repoMapScriptedProvider{
		onReq: func(req ai.ChatRequest) { requests = append(requests, req) },
		rounds: [][]schema.AiEvent{
			{{Type: "tool_call", CallID: "read1", Tool: "read", Args: map[string]any{"path": "missing.txt"}}, {Type: "end", StopReason: schema.StopToolUse}},
			{{Type: "error", Status: 400, Message: "session_turn_limit_exceeded"}},
			textScript("continued"),
		},
	}
	env.ag.opts.Hooks.ResolveProvider = resolver(p)
	env.ag.opts.Hooks.CompactSummarizer = func(_ context.Context, transcript string) (string, error) {
		if !strings.Contains(transcript, "read") {
			t.Error("active tool exchange was not summarized")
		}
		return "Keep working on the request; previous read failed.", nil
	}
	ch, err := env.ag.RunSession(context.Background(), "s1", "finish the request", nil)
	if err != nil {
		t.Fatal(err)
	}
	events := drain(t, ch)
	if done := findEvent(events, "complete"); done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("recovery failed: %+v", events)
	}
	if len(requests) != 3 {
		t.Fatalf("requests=%d, want 3", len(requests))
	}
	var prompt bool
	for _, msg := range requests[2].Messages {
		for _, part := range msg.Parts {
			if part.Type == schema.PartToolCall || part.Type == schema.PartToolResult {
				t.Fatal("turn-limit retry retained the active tool rounds")
			}
			prompt = prompt || part.Text == "finish the request"
		}
	}
	if !prompt {
		t.Fatal("turn-limit retry lost the current user request")
	}
}

func TestContextOverflowEscalatesThenStops(t *testing.T) {
	env, _ := newEnv(t)
	for range 4 {
		env.fp.scripts = append(env.fp.scripts, []schema.AiEvent{{Type: "error", Status: 400, Message: "prompt is too long: 210000 tokens > 200000 maximum"}})
	}
	ch, err := env.ag.RunSession(context.Background(), "s1", "continue", nil)
	if err != nil {
		t.Fatal(err)
	}
	events := drain(t, ch)
	if env.fp.call != compact.RecoveryLevels+1 {
		t.Fatalf("provider calls=%d", env.fp.call)
	}
	if done := findEvent(events, "complete"); done == nil || done.Reason != schema.CompleteError {
		t.Fatalf("unexpected completion: %+v", done)
	}
}

func TestRecoveryRetriesAtFinalRound(t *testing.T) {
	for _, message := range []string{"prompt is too long", "session_turn_limit_exceeded"} {
		t.Run(message, func(t *testing.T) {
			env, _ := newEnv(t)
			env.ag.opts.MaxRounds = 1
			env.fp.scripts = [][]schema.AiEvent{
				{{Type: "error", Status: 400, Message: message}},
				textScript("recovered"),
			}
			ch, err := env.ag.RunSession(context.Background(), "s1", "finish", nil)
			if err != nil {
				t.Fatal(err)
			}
			events := drain(t, ch)
			if done := findEvent(events, "complete"); done == nil || done.Reason != schema.CompleteDone {
				t.Fatalf("recovery consumed the final round: %+v", events)
			}
			if env.fp.call != 2 {
				t.Fatalf("provider calls=%d, want 2", env.fp.call)
			}
		})
	}
}

func TestInterruptStopsUnresponsiveProviderStream(t *testing.T) {
	env, _ := newEnv(t)
	started := make(chan struct{})
	stream := make(chan schema.AiEvent)
	defer close(stream)
	env.ag.opts.Hooks.ResolveProvider = resolver(&recoveryProvider{onRequest: func(ai.ChatRequest) (chan schema.AiEvent, error) { close(started); return stream, nil }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := env.ag.RunSession(ctx, "s1", "hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	cancel()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("no aborted completion")
			}
			if ev.Type == "complete" {
				if ev.Reason != schema.CompleteAborted {
					t.Fatalf("completion=%+v", ev)
				}
				return
			}
		case <-timer.C:
			t.Fatal("interrupt waited for provider stream to close")
		}
	}
}

type recoveryProvider struct {
	onRequest func(ai.ChatRequest) (chan schema.AiEvent, error)
}

func (p *recoveryProvider) Chat(_ context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	return p.onRequest(req)
}
func (*recoveryProvider) Close() error { return nil }
func recoveryStream(events ...schema.AiEvent) chan schema.AiEvent {
	ch := make(chan schema.AiEvent, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch
}

func TestSessionPreservesGoalAndHistoryAcrossErrorReloadAndResume(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "state.db")

	st1, err := storepkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sid := "sess_error_reload_resume"
	if _, err := st1.CreateSession(&schema.Session{
		ID:         sid,
		Title:      "build app",
		ProjectDir: dir,
		Model:      "mock/model",
	}); err != nil {
		t.Fatal(err)
	}

	const originalGoal = "Build a liquid-chrome WebGL shader app in this workspace"

	// Turn 1: initial build prompt -> tool call succeeds -> provider errors on round 2.
	p1 := &repoMapScriptedProvider{
		rounds: [][]schema.AiEvent{
			{
				{Type: "text_delta", Text: "Checking workspace first."},
				{Type: "tool_call", CallID: "c1", Tool: "ls", Args: map[string]any{"path": "."}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "error", Status: 500, Message: "upstream gateway error"},
			},
		},
	}
	ag1 := New(Options{
		Store:      st1,
		Registry:   tools.NewRegistry(),
		ProjectDir: dir,
		Model:      "mock/model",
		MaxRounds:  10,
		Hooks: Hooks{
			ResolveProvider: resolver(p1),
		},
	})
	ch1, err := ag1.RunSession(context.Background(), sid, originalGoal, nil)
	if err != nil {
		t.Fatal(err)
	}
	evs1 := drain(t, ch1)
	if done := findEvent(evs1, "complete"); done == nil || done.Reason != schema.CompleteError {
		t.Fatalf("expected turn 1 error completion, got: %+v", evs1)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate process restart / session reload against the same state.db.
	st2, err := storepkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	var resumedReqs []ai.ChatRequest
	p2 := &repoMapScriptedProvider{
		onReq: func(req ai.ChatRequest) { resumedReqs = append(resumedReqs, req) },
		rounds: [][]schema.AiEvent{
			// Round 1 of resumed "continue": hit turn limit to exercise compaction recovery.
			{{Type: "error", Status: 400, Message: "session_turn_limit_exceeded"}},
			// Round 2 (retry after compaction): succeeds.
			textScript("Resumed building the liquid-chrome WebGL app."),
			// Turn 3 ("uhh"): succeeds.
			textScript("Still working on the liquid-chrome WebGL app."),
		},
	}
	ag2 := New(Options{
		Store:      st2,
		Registry:   tools.NewRegistry(),
		ProjectDir: dir,
		Model:      "mock/model",
		MaxRounds:  10,
		Hooks: Hooks{
			ResolveProvider: resolver(p2),
			// Weak summarizer that omits the original goal.
			CompactSummarizer: func(context.Context, string) (string, error) {
				return "Listed workspace files.", nil
			},
		},
	})

	ch2, err := ag2.RunSession(context.Background(), sid, "continue", nil)
	if err != nil {
		t.Fatal(err)
	}
	evs2 := drain(t, ch2)
	if done := findEvent(evs2, "complete"); done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("turn 2 failed: %+v", evs2)
	}

	ch3, err := ag2.RunSession(context.Background(), sid, "uhh", nil)
	if err != nil {
		t.Fatal(err)
	}
	evs3 := drain(t, ch3)
	if done := findEvent(evs3, "complete"); done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("turn 3 failed: %+v", evs3)
	}

	if len(resumedReqs) != 3 {
		t.Fatalf("expected 3 resumed provider requests, got %d", len(resumedReqs))
	}

	containsText := func(msgs []schema.Message, needle string) bool {
		for _, m := range msgs {
			for _, part := range m.Parts {
				if strings.Contains(part.Text, needle) || strings.Contains(part.Output, needle) {
					return true
				}
			}
		}
		return false
	}

	// Request 0 ("continue" before compaction): must contain original goal AND completed ls tool result.
	if !containsText(resumedReqs[0].Messages, originalGoal) {
		t.Fatalf("resumed request 0 lost original goal: %+v", resumedReqs[0].Messages)
	}
	if !containsText(resumedReqs[0].Messages, "main.go") {
		t.Fatalf("resumed request 0 lost prior completed tool result: %+v", resumedReqs[0].Messages)
	}

	// Request 1 (retry after compaction with weak summarizer): must still carry original goal in preserved state.
	if !containsText(resumedReqs[1].Messages, "Goal: "+originalGoal) {
		t.Fatalf("post-compaction retry lost original goal: %+v", resumedReqs[1].Messages)
	}

	// Request 2 ("uhh" follow-up): must still carry original goal.
	if !containsText(resumedReqs[2].Messages, "Goal: "+originalGoal) {
		t.Fatalf("follow-up 'uhh' turn lost original goal: %+v", resumedReqs[2].Messages)
	}
}
