package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/compact"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/hooks"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/telemetry"
	"github.com/affer-dev/affer/internal/tools"
)

// fakeProvider replays scripted event slices per Chat call.
type fakeProvider struct {
	mu        sync.Mutex
	scripts   [][]schema.AiEvent
	call      int
	chatDelay time.Duration
}

func (f *fakeProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	f.mu.Lock()
	i := f.call
	f.call++
	script := [][]schema.AiEvent{}
	script = append(script, f.scripts...)
	f.mu.Unlock()
	ch := make(chan schema.AiEvent, len(script)+8)
	if ctx.Err() != nil {
		close(ch)
		return ch, context.Canceled
	}
	if i >= len(script) {
		// Script exhausted: end politely.
		ch <- schema.AiEvent{Type: "end", StopReason: schema.StopEndTurn}
		close(ch)
		return ch, nil
	}
	if f.chatDelay > 0 {
		select {
		case <-ctx.Done():
			close(ch)
			return ch, context.Canceled
		case <-time.After(f.chatDelay):
		}
	}
	for _, ev := range script[i] {
		select {
		case ch <- ev:
		case <-ctx.Done():
			close(ch)
			return ch, context.Canceled
		}
	}
	close(ch)
	return ch, nil
}

func (f *fakeProvider) Close() error { return nil }

func fakePrice() schema.ModelPrice {
	return schema.ModelPrice{Input: 3, Output: 15, ContextWindow: 200000, DefaultMaxTokens: 4096}
}

func resolver(p ai.Provider) func(string) (ai.Provider, schema.ModelPrice, error) {
	return func(ref string) (ai.Provider, schema.ModelPrice, error) {
		return p, fakePrice(), nil
	}
}

func textScript(text string) []schema.AiEvent {
	return []schema.AiEvent{
		{Type: "text_delta", Text: text},
		{Type: "usage", Usage: &schema.Usage{Input: 100, Output: 10}},
		{Type: "end", StopReason: schema.StopEndTurn},
	}
}

func drain(t *testing.T, ch <-chan schema.AgentEvent) []schema.AgentEvent {
	t.Helper()
	var out []schema.AgentEvent
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func findEvent(evs []schema.AgentEvent, typ string) *schema.AgentEvent {
	for i := range evs {
		if evs[i].Type == typ {
			return &evs[i]
		}
	}
	return nil
}

type testEnv struct {
	dir string
	st  *store.Store
	fp  *fakeProvider
	ag  *Agent
}

func newEnv(t *testing.T) (*testEnv, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.CreateSession(&schema.Session{ID: "s1", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})
	fp := &fakeProvider{}
	ag := New(Options{
		Model: "test/model-1", ProjectDir: dir, Store: st,
		Hooks: Hooks{ResolveProvider: resolver(fp)},
	})
	return &testEnv{dir: dir, st: st, fp: fp, ag: ag}, dir
}

func TestHappyTextRound(t *testing.T) {
	env, _ := newEnv(t)
	env.fp.scripts = [][]schema.AiEvent{textScript("Hello there")}
	ch, err := env.ag.RunSession(context.Background(), "s1", "hi", nil)
	if err != nil {
		t.Fatal(err)
	}
	evs := drain(t, ch)

	um := findEvent(evs, "user_message")
	if um == nil || um.Text != "hi" {
		t.Fatalf("missing user_message: %+v", um)
	}
	var deltas string
	for _, e := range evs {
		if e.Type == "text_delta" {
			deltas += e.Text
		}
	}
	if deltas != "Hello there" {
		t.Fatalf("deltas = %q", deltas)
	}
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("expected complete done, got %+v", done)
	}
	sess, _ := env.st.GetSession("s1")
	if sess.FinishedAt == 0 {
		t.Fatalf("session not marked finished")
	}
	// Assistant text persisted.
	msgs, _ := env.st.History("s1", true)
	last := msgs[len(msgs)-1]
	if last.Role != schema.RoleAssistant || last.Parts[0].Text != "Hello there" {
		t.Fatalf("assistant not persisted: %+v", last)
	}
	// Usage recorded.
	if sess.PromptTokens != 100 || sess.CompletionTokens != 10 {
		t.Fatalf("usage not recorded: %+v", sess)
	}
}

func TestToolRoundFeedsResultsBack(t *testing.T) {
	env, dir := newEnv(t)
	os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("file body"), 0644)
	env.fp.scripts = [][]schema.AiEvent{
		{
			{Type: "tool_call", CallID: "c1", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
			{Type: "usage", Usage: &schema.Usage{Input: 50, Output: 5}},
			{Type: "end", StopReason: schema.StopToolUse},
		},
		textScript("got it"),
	}
	ch, _ := env.ag.RunSession(context.Background(), "s1", "read the file", nil)
	evs := drain(t, ch)

	ts := findEvent(evs, "tool_start")
	if ts == nil || ts.Tool != "read" || ts.CallID != "c1" {
		t.Fatalf("missing tool_start: %+v", ts)
	}
	tr := findEvent(evs, "tool_result")
	if tr == nil || !strings.Contains(tr.Output, "file body") || tr.IsError {
		t.Fatalf("missing tool_result: %+v", tr)
	}
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("expected done, got %+v", done)
	}
	// Tool results persisted as a user message with tool_result parts.
	msgs, _ := env.st.History("s1", true)
	found := false
	for _, m := range msgs {
		if m.Role == schema.RoleUser {
			for _, p := range m.Parts {
				if p.Type == schema.PartToolResult && p.CallID == "c1" && strings.Contains(p.Output, "file body") {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatalf("tool_result part not persisted as user message")
	}
	// Usage recorded with updateLastInput=true.
	sess, _ := env.st.GetSession("s1")
	if sess.LastInputTokens != 100 {
		t.Fatalf("last_input_tokens = %d, want 100", sess.LastInputTokens)
	}
}

func TestParallelReadBatchConcurrent(t *testing.T) {
	env, _ := newEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	env.ag.opts.Hooks.Task = func(req tools.TaskRequest) (string, error) {
		desc := req.Description
		started <- struct{}{}
		select {
		case <-release:
			return "done " + desc, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	env.fp.scripts = [][]schema.AiEvent{
		{
			{Type: "tool_call", CallID: "t1", Tool: "task", Args: map[string]any{"description": "a", "prompt": "p"}},
			{Type: "tool_call", CallID: "t2", Tool: "task", Args: map[string]any{"description": "b", "prompt": "p"}},
			{Type: "end", StopReason: schema.StopToolUse},
		},
		textScript("ok"),
	}
	ch, err := env.ag.RunSession(ctx, "s1", "go", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Both callbacks must enter before either is allowed to finish.
	concurrent := true
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			concurrent = false
		}
	}
	close(release)
	evs := drain(t, ch)
	if !concurrent {
		t.Fatal("both tasks must start before either finishes")
	}
	results := 0
	for _, e := range evs {
		if e.Type == "tool_result" && !e.IsError {
			results++
		}
	}
	if results != 2 {
		t.Fatalf("expected 2 tool results, got %d", results)
	}
}

func TestPermissionDenial(t *testing.T) {
	env, _ := newEnv(t)
	perm := &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModeDefault}}
	env.ag.opts.Perm = perm
	env.ag.opts.Hooks.AskPermission = func(call permissions.ToolCall, preview string) (permissions.Tier, error) {
		return permissions.TierDeny, nil
	}
	env.fp.scripts = [][]schema.AiEvent{
		{
			{Type: "tool_call", CallID: "c1", Tool: "bash", Args: map[string]any{"command": "echo hi"}},
			{Type: "end", StopReason: schema.StopToolUse},
		},
	}
	ch, _ := env.ag.RunSession(context.Background(), "s1", "run it", nil)
	evs := drain(t, ch)

	tr := findEvent(evs, "tool_result")
	if tr == nil || !tr.IsError || !strings.Contains(tr.Output, "[permission denied]") {
		t.Fatalf("expected denied tool_result, got %+v", tr)
	}
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompletionReason("permission_denied") {
		t.Fatalf("expected permission_denied, got %+v", done)
	}
}

func TestOutsideWorkspaceApprovalReachesOnlyCurrentCall(t *testing.T) {
	env, root := newEnv(t)
	outside := t.TempDir()
	approved := filepath.Join(outside, "approved.txt")
	denied := filepath.Join(outside, "denied.txt")
	asks := 0
	perm := &permissions.Engine{Cfg: permissions.Config{Root: root, Mode: permissions.ModeAcceptEdits}}
	perm.AskFn = func(permissions.ToolCall, string) (permissions.Tier, error) {
		asks++
		if asks == 1 {
			return permissions.TierAllowOnce, nil
		}
		return permissions.TierDeny, nil
	}
	env.ag.opts.Perm = perm
	for i, path := range []string{approved, denied} {
		env.fp.scripts = append(env.fp.scripts, []schema.AiEvent{
			{Type: "tool_call", CallID: fmt.Sprintf("write-%d", i), Tool: "write", Args: map[string]any{"path": path, "content": "approved"}},
			{Type: "end", StopReason: schema.StopToolUse},
		})
	}
	stream, err := env.ag.RunSession(context.Background(), "s1", "write the selected files", nil)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, stream)
	if data, err := os.ReadFile(approved); err != nil || string(data) != "approved" {
		t.Fatalf("approved call did not reach the filesystem: %q, %v", data, err)
	}
	if _, err := os.Stat(denied); !os.IsNotExist(err) {
		t.Fatalf("denied sibling path was created: %v", err)
	}
	if asks != 2 || len(perm.AdditionalDirsList()) != 0 {
		t.Fatalf("approval leaked: asks=%d directories=%v", asks, perm.AdditionalDirsList())
	}
}

func TestPermissionDenialCancelsParallelRound(t *testing.T) {
	env, _ := newEnv(t)
	perm := &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModeDefault}}
	env.ag.opts.Perm = perm
	var asks int
	var mu sync.Mutex
	env.ag.opts.Hooks.AskPermission = func(call permissions.ToolCall, preview string) (permissions.Tier, error) {
		mu.Lock()
		asks++
		n := asks
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		if n == 1 {
			return permissions.TierDeny, nil
		}
		return permissions.TierAllowOnce, nil
	}
	env.fp.scripts = [][]schema.AiEvent{
		{
			{Type: "tool_call", CallID: "t1", Tool: "task", Args: map[string]any{"description": "a", "prompt": "p"}},
			{Type: "tool_call", CallID: "t2", Tool: "task", Args: map[string]any{"description": "b", "prompt": "p"}},
			{Type: "end", StopReason: schema.StopToolUse},
		},
	}
	ch, _ := env.ag.RunSession(context.Background(), "s1", "go", nil)
	evs := drain(t, ch)
	denied := 0
	allowed := 0
	for _, e := range evs {
		if e.Type == "tool_result" {
			if e.IsError && strings.Contains(e.Output, "[permission denied]") {
				denied++
			} else {
				allowed++
			}
		}
	}
	if denied != 2 || allowed != 0 {
		t.Fatalf("one denial must cancel the round: denied=%d allowed=%d", denied, allowed)
	}
}

func TestPreToolUseHookBlocksReal(t *testing.T) {
	env, _ := newEnv(t)
	env.ag.opts.ShellHooks = makeHooks(hooks.PreToolUse, `exit 2`, "read")
	env.fp.scripts = [][]schema.AiEvent{
		{
			{Type: "tool_call", CallID: "c1", Tool: "read", Args: map[string]any{"path": "whatever.txt"}},
			{Type: "end", StopReason: schema.StopToolUse},
		},
		textScript("after block"),
	}
	ch, _ := env.ag.RunSession(context.Background(), "s1", "x", nil)
	evs := drain(t, ch)
	tr := findEvent(evs, "tool_result")
	if tr == nil || !tr.IsError || !strings.HasPrefix(tr.Output, "[PreToolUse Hook Blocked]") {
		t.Fatalf("expected blocked tool_result, got %+v", tr)
	}
}

func TestAutoCompactAtThreshold(t *testing.T) {
	env, _ := newEnv(t)
	env.ag.opts.AutoCompact = true
	env.ag.opts.Hooks.CompactSummarizer = func(ctx context.Context, transcript string) (string, error) {
		return "compact summary text", nil
	}
	// ContextWindow 1000; usage input 900 ≥ 0.80*1000 → triggers.
	env.ag.opts.Hooks.ResolveProvider = func(ref string) (ai.Provider, schema.ModelPrice, error) {
		p := fakePrice()
		p.ContextWindow = 1000
		return env.fp, p, nil
	}
	env.fp.scripts = [][]schema.AiEvent{{
		{Type: "text_delta", Text: "short reply"},
		{Type: "usage", Usage: &schema.Usage{Input: 900, Output: 10}},
		{Type: "end", StopReason: schema.StopEndTurn},
	}}
	ch, _ := env.ag.RunSession(context.Background(), "s1", "hi", nil)
	evs := drain(t, ch)

	if findEvent(evs, "compact") == nil {
		t.Fatalf("expected compact event: %+v", evs)
	}
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("expected done after compact, got %+v", done)
	}
	sess, _ := env.st.GetSession("s1")
	if sess.SummaryMessageID == "" {
		t.Fatalf("summary_message_id not set")
	}
	// last_input updated via SetLastInputTokens(summary estimate), not AddUsage(900).
	if sess.LastInputTokens != compact.EstimateTokens("compact summary text") {
		t.Fatalf("last_input_tokens = %d, want %d", sess.LastInputTokens, compact.EstimateTokens("compact summary text"))
	}
	// This summarizer returns no usage record; do not record the main
	// round again as if it were a separate summarizer call.
	if sess.PromptTokens != 900 {
		t.Fatalf("prompt tokens = %d, want 900 (main round recorded once)", sess.PromptTokens)
	}
}

// A gateway refusing the request ("prompt is too long") must not end the turn
// with a bare error while auto-compact is on: the agent compacts on its own and
// retries, then keeps its final answer.
func TestAutoCompactRecoversFromProviderOverflow(t *testing.T) {
	env, _ := newEnv(t)
	env.ag.opts.AutoCompact = true
	env.ag.opts.Hooks.CompactSummarizer = func(ctx context.Context, transcript string) (string, error) {
		return "compact summary text", nil
	}
	env.fp.scripts = [][]schema.AiEvent{
		{
			{Type: "text_delta", Text: "first answer"},
			{Type: "usage", Usage: &schema.Usage{Input: 100, Output: 10}},
			{Type: "end", StopReason: schema.StopEndTurn},
		},
		{
			// No width is reported, so the agent compacts instead of
			// treating it as an oversized prompt.
			{Type: "error", Status: 413, Message: "ai: response does not fit the model context window"},
		},
		{
			{Type: "text_delta", Text: "second answer"},
			{Type: "usage", Usage: &schema.Usage{Input: 50, Output: 10}},
			{Type: "end", StopReason: schema.StopEndTurn},
		},
	}
	run := func(prompt string) []schema.AgentEvent {
		ch, _ := env.ag.RunSession(context.Background(), "s1", prompt, nil)
		return drain(t, ch)
	}
	if evs := run("hi"); findEvent(evs, "complete") == nil {
		t.Fatalf("first turn produced no completion: %+v", evs)
	}
	evs := run("again")
	if findEvent(evs, "error") != nil {
		t.Fatalf("overflow must be recovered, not surfaced: %+v", evs)
	}
	if findEvent(evs, "compact") == nil {
		t.Fatalf("expected an automatic compaction: %+v", evs)
	}
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("expected done after recovery, got %+v", done)
	}
	if env.fp.call != 3 {
		t.Fatalf("provider calls = %d, want 3 (overflow, compact, retry)", env.fp.call)
	}
}

func TestMaxTokensCompletion(t *testing.T) {
	env, _ := newEnv(t)
	truncScript := []schema.AiEvent{
		{Type: "text_delta", Text: "partial"},
		{Type: "usage", Usage: &schema.Usage{Input: 100, Output: 4096}},
		{Type: "end", StopReason: schema.StopMaxTokens},
	}
	// Initial attempt + 3 silent continuations all hit max_tokens -> fails cleanly.
	env.fp.scripts = [][]schema.AiEvent{truncScript, truncScript, truncScript, truncScript}
	ch, _ := env.ag.RunSession(context.Background(), "s1", "hi", nil)
	evs := drain(t, ch)
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteMaxTokens {
		t.Fatalf("expected complete max_tokens, got %+v", done)
	}
	errEv := findEvent(evs, "error")
	if errEv == nil || !strings.Contains(errEv.Message, "max_tokens") {
		t.Fatalf("expected explicit truncation error, got %+v", errEv)
	}
	for _, ev := range evs {
		if ev.Type == "notice" {
			t.Fatalf("expected silent continuations without notice events, got %+v", ev)
		}
	}
	if env.fp.call != 4 {
		t.Fatalf("provider calls = %d, want 4 (1 initial + 3 continuations)", env.fp.call)
	}
}

func TestMaxTokensAutoContinueRecovers(t *testing.T) {
	env, _ := newEnv(t)
	env.fp.scripts = [][]schema.AiEvent{
		{
			{Type: "text_delta", Text: "part 1 "},
			{Type: "usage", Usage: &schema.Usage{Input: 100, Output: 4096}},
			{Type: "end", StopReason: schema.StopMaxTokens},
		},
		{
			{Type: "text_delta", Text: "part 2"},
			{Type: "usage", Usage: &schema.Usage{Input: 120, Output: 30}},
			{Type: "end", StopReason: schema.StopEndTurn},
		},
	}
	ch, _ := env.ag.RunSession(context.Background(), "s1", "hi", nil)
	evs := drain(t, ch)
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("expected complete done after continuation, got %+v", done)
	}
	for _, ev := range evs {
		if ev.Type == "notice" || ev.Type == "error" {
			t.Fatalf("expected silent recovery with zero notice/error events, got %+v", ev)
		}
	}
}

func TestMaxTokensAutoContinueRecoversUpToThree(t *testing.T) {
	env, _ := newEnv(t)
	trunc := func(part string) []schema.AiEvent {
		return []schema.AiEvent{
			{Type: "text_delta", Text: part},
			{Type: "usage", Usage: &schema.Usage{Input: 100, Output: 4096}},
			{Type: "end", StopReason: schema.StopMaxTokens},
		}
	}
	env.fp.scripts = [][]schema.AiEvent{
		trunc("p1 "),
		trunc("p2 "),
		trunc("p3 "),
		{
			{Type: "text_delta", Text: "p4"},
			{Type: "usage", Usage: &schema.Usage{Input: 200, Output: 25}},
			{Type: "end", StopReason: schema.StopEndTurn},
		},
	}
	ch, _ := env.ag.RunSession(context.Background(), "s1", "hi", nil)
	evs := drain(t, ch)
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("expected complete done after 3 continuations, got %+v", done)
	}
	for _, ev := range evs {
		if ev.Type == "notice" || ev.Type == "error" {
			t.Fatalf("expected zero notice/error events across 3 silent continuations, got %+v", ev)
		}
	}
	if env.fp.call != 4 {
		t.Fatalf("provider calls = %d, want 4", env.fp.call)
	}
}

func TestStopHookFeedbackContinues(t *testing.T) {
	env, dir := newEnv(t)
	// Block the first Stop, then allow.
	flag := filepath.Join(dir, "stopflag")
	env.ag.opts.ShellHooks = makeHooks(
		hooks.Stop,
		fmt.Sprintf(`if [ ! -f %q ]; then touch %q; echo '{"decision":"block","reason":"add more detail"}'; fi`, flag, flag),
		"")
	env.fp.scripts = [][]schema.AiEvent{
		textScript("first answer"),
		textScript("better answer"),
	}
	ch, _ := env.ag.RunSession(context.Background(), "s1", "hi", nil)
	evs := drain(t, ch)

	notices := 0
	for _, e := range evs {
		if e.Type == "notice" && strings.Contains(e.Message, "[Stop Hook Feedback]") {
			notices++
		}
	}
	if notices != 1 {
		t.Fatalf("expected one stop-hook feedback notice, got %d", notices)
	}
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("loop must continue after feedback, got %+v", done)
	}
	// Feedback user message persisted.
	msgs, _ := env.st.History("s1", true)
	found := false
	for _, m := range msgs {
		if m.Role == schema.RoleUser && strings.HasPrefix(m.Parts[0].Text, "[Stop Hook Feedback]") {
			found = true
		}
	}
	if !found {
		t.Fatalf("feedback user message not persisted")
	}
}

func TestThreeInvalidArgRoundsStopEarly(t *testing.T) {
	env, _ := newEnv(t)
	invalidRound := []schema.AiEvent{
		{Type: "tool_call", CallID: "c", Tool: "read", InvalidArgs: "{not json"},
		{Type: "end", StopReason: schema.StopToolUse},
	}
	env.fp.scripts = [][]schema.AiEvent{invalidRound, invalidRound, invalidRound, textScript("should not run")}
	env.ag.opts.MaxRounds = 10
	ch, _ := env.ag.RunSession(context.Background(), "s1", "x", nil)
	evs := drain(t, ch)
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteError {
		t.Fatalf("expected complete error after 3 invalid rounds, got %+v", done)
	}
	if env.fp.call != 3 {
		t.Fatalf("provider called %d times, want 3 (early stop)", env.fp.call)
	}
}

func TestConcurrentRunSessionSameID(t *testing.T) {
	env, _ := newEnv(t)
	env.fp.chatDelay = 400 * time.Millisecond
	env.fp.scripts = [][]schema.AiEvent{textScript("slow")}
	ch1, err := env.ag.RunSession(context.Background(), "s1", "first", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.ag.RunSession(context.Background(), "s1", "second", nil)
	if err == nil {
		t.Fatalf("second concurrent run must error")
	}
	drain(t, ch1)
	// After completion it can run again.
	ch2, err := env.ag.RunSession(context.Background(), "s1", "third", nil)
	if err != nil {
		t.Fatalf("run after completion must succeed: %v", err)
	}
	drain(t, ch2)
}

func TestThinkTagExtraction(t *testing.T) {
	env, _ := newEnv(t)
	env.fp.scripts = [][]schema.AiEvent{
		{
			{Type: "text_delta", Text: "<think>secret plan</think>Visible answer"},
			{Type: "end", StopReason: schema.StopEndTurn},
		},
	}
	ch, _ := env.ag.RunSession(context.Background(), "s1", "x", nil)
	drain(t, ch)
	msgs, _ := env.st.History("s1", true)
	last := msgs[len(msgs)-1]
	var hasReasoning, textOK bool
	for _, p := range last.Parts {
		if p.Type == schema.PartReasoning && p.Text == "secret plan" {
			hasReasoning = true
		}
		if p.Type == schema.PartText && p.Text == "Visible answer" {
			textOK = true
		}
	}
	if !hasReasoning || !textOK {
		t.Fatalf("think tag not extracted: %+v", last.Parts)
	}
}

func TestThinkTagInsideCodeFenceNotExtracted(t *testing.T) {
	env, _ := newEnv(t)
	payload := "```\n<think>code not thoughts</think>\n```"
	env.fp.scripts = [][]schema.AiEvent{
		{
			{Type: "text_delta", Text: payload},
			{Type: "end", StopReason: schema.StopEndTurn},
		},
	}
	ch, _ := env.ag.RunSession(context.Background(), "s1", "x", nil)
	drain(t, ch)
	msgs, _ := env.st.History("s1", true)
	last := msgs[len(msgs)-1]
	for _, p := range last.Parts {
		if p.Type == schema.PartReasoning {
			t.Fatalf("tag inside code fence must not become reasoning: %+v", last.Parts)
		}
		if p.Type == schema.PartText && !strings.Contains(p.Text, "<think>code not thoughts</think>") {
			t.Fatalf("fenced content must be preserved: %q", p.Text)
		}
	}
}

func TestUserPromptSubmitHookBlocks(t *testing.T) {
	env, _ := newEnv(t)
	env.ag.opts.ShellHooks = makeHooks(hooks.UserPromptSubmit, `exit 2`, "")
	ch, _ := env.ag.RunSession(context.Background(), "s1", "bad prompt", nil)
	evs := drain(t, ch)
	if findEvent(evs, "user_message") != nil {
		t.Fatalf("blocked prompt must not be persisted/emitted")
	}
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("expected complete done after block, got %+v", done)
	}
}

func TestSessionAllowedToolsFilter(t *testing.T) {
	env, _ := newEnv(t)
	env.ag.opts.SessionAllowedTools = []string{"read"}
	// Exercise toolDefs indirectly by running a round and inspecting the
	// request the fake records is not possible (fake ignores req), so
	// assert via the internal helper.
	defs := env.ag.toolDefs()
	for _, d := range defs {
		if d.Name != "read" {
			t.Fatalf("unexpected tool %q in defs", d.Name)
		}
	}
}

func TestCtxCancelAborts(t *testing.T) {
	env, _ := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	env.fp.chatDelay = 100 * time.Millisecond
	env.fp.scripts = [][]schema.AiEvent{textScript("never fully seen")}
	ch, _ := env.ag.RunSession(ctx, "s1", "x", nil)
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	evs := drain(t, ch)
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteAborted {
		t.Fatalf("expected complete aborted, got %+v", done)
	}
}

func makeHooks(ev hooks.Event, command, toolName string) []hooks.Hook {
	return []hooks.Hook{{Event: ev, ToolName: toolName, Command: command, Timeout: 5000}}
}

type retryAndPhaseProvider struct {
	events []schema.AiEvent
	retry  *ai.RetryInfo
	status string
}

func (r *retryAndPhaseProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	ch := make(chan schema.AiEvent, len(r.events)+2)
	if r.retry != nil && req.OnRetry != nil {
		req.OnRetry(*r.retry)
	}
	if r.status != "" && req.OnStatus != nil {
		req.OnStatus(r.status)
	}
	for _, ev := range r.events {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func (r *retryAndPhaseProvider) Close() error { return nil }

func TestAgentSurfacesRetryStatusAndEmptyTruncatedError(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.CreateSession(&schema.Session{ID: "s-retry", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})

	rp := &retryAndPhaseProvider{
		retry:  &ai.RetryInfo{Attempt: 1, MaxAttempts: 5, StatusCode: 503, Wait: 2 * time.Second, Reason: "HTTP 503 high demand"},
		status: "waiting on provider (OPENROUTER PROCESSING)…",
		events: []schema.AiEvent{
			{Type: "reasoning_delta", Text: "thinking step"},
			{Type: "text_delta", Text: "final reply"},
			{Type: "end", StopReason: schema.StopEndTurn},
		},
	}
	ag := New(Options{
		Model: "test/m", ProjectDir: dir, Store: st,
		Hooks: Hooks{ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) { return rp, fakePrice(), nil }},
	})
	ch, err := ag.RunSession(context.Background(), "s-retry", "hi", nil)
	if err != nil {
		t.Fatal(err)
	}
	evs := drain(t, ch)
	var sawRetry, sawStatus, sawThinking bool
	for _, ev := range evs {
		if ev.Type == "status" && strings.Contains(ev.Message, "retrying (HTTP 503 high demand)") {
			sawRetry = true
		}
		if ev.Type == "status" && strings.Contains(ev.Message, "OPENROUTER PROCESSING") {
			sawStatus = true
		}
		if ev.Type == "status" && ev.Status == schema.PhaseThinking {
			sawThinking = true
		}
	}
	if !sawRetry || !sawStatus || !sawThinking {
		t.Fatalf("missing retry=%v status=%v or thinking=%v status events: %+v", sawRetry, sawStatus, sawThinking, evs)
	}

	// Empty StopTruncated produces explicit error instead of silent success.
	st.CreateSession(&schema.Session{ID: "s-trunc", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})
	rp2 := &retryAndPhaseProvider{
		events: []schema.AiEvent{{Type: "end", StopReason: schema.StopTruncated}},
	}
	ag2 := New(Options{
		Model: "test/m", ProjectDir: dir, Store: st,
		Hooks: Hooks{ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) { return rp2, fakePrice(), nil }},
	})
	ch2, _ := ag2.RunSession(context.Background(), "s-trunc", "hi", nil)
	evs2 := drain(t, ch2)
	done := findEvent(evs2, "complete")
	errEv := findEvent(evs2, "error")
	if done == nil || done.Reason != schema.CompleteError || errEv == nil {
		t.Fatalf("expected CompleteError on empty truncated stream, got done=%+v err=%+v", done, errEv)
	}
}

type capturingPlanProvider struct {
	fakeProvider
	reqs []ai.ChatRequest
}

func (p *capturingPlanProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	return p.fakeProvider.Chat(ctx, req)
}

func TestPlanModeFiltersMutatingToolsAndContinuesWithReadOnlyCalls(t *testing.T) {
	env, dir := newEnv(t)
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("file body"), 0644); err != nil {
		t.Fatal(err)
	}
	env.ag.opts.Perm = &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModePlan}}

	cp := &capturingPlanProvider{
		fakeProvider: fakeProvider{
			scripts: [][]schema.AiEvent{
				{
					// Simulate model calling mutating bash + read-only read in the same round.
					{Type: "tool_call", CallID: "c1", Tool: "bash", Args: map[string]any{"command": "ls -la"}},
					{Type: "tool_call", CallID: "c2", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
					{Type: "end", StopReason: schema.StopToolUse},
				},
				textScript("plan ready"),
			},
		},
	}
	env.ag.opts.Hooks.ResolveProvider = resolver(cp)

	ch, err := env.ag.RunSession(context.Background(), "s1", "make a plan", nil)
	if err != nil {
		t.Fatal(err)
	}
	evs := drain(t, ch)

	if len(cp.reqs) < 2 {
		t.Fatalf("expected agent to continue after mixed bash+read round, got %d LLM rounds", len(cp.reqs))
	}
	firstReq := cp.reqs[0]
	if !strings.Contains(firstReq.System, "PLAN MODE ACTIVE") {
		t.Fatalf("expected PLAN MODE ACTIVE system directive in plan mode, got:\n%s", firstReq.System)
	}
	toolNames := map[string]bool{}
	for _, td := range firstReq.Tools {
		toolNames[td.Name] = true
	}
	for _, blocked := range []string{"bash", "write", "edit", "patch", "kill_shell"} {
		if toolNames[blocked] {
			t.Fatalf("mutating tool %q must be hidden from LLM tool schema in plan mode", blocked)
		}
	}
	for _, allowed := range []string{"read", "glob", "grep", "ls"} {
		if !toolNames[allowed] {
			t.Fatalf("read-only tool %q missing from LLM tool schema in plan mode", allowed)
		}
	}

	var bashRes, readRes, completeEv *schema.AgentEvent
	for i := range evs {
		switch evs[i].Type {
		case "tool_result":
			if evs[i].CallID == "c1" {
				bashRes = &evs[i]
			} else if evs[i].CallID == "c2" {
				readRes = &evs[i]
			}
		case "complete":
			completeEv = &evs[i]
		}
	}
	if bashRes == nil || !bashRes.IsError || !strings.Contains(bashRes.Output, "plan mode denies mutating tools") {
		t.Fatalf("expected bash to be denied in plan mode, got %+v", bashRes)
	}
	if readRes == nil || readRes.IsError || !strings.Contains(readRes.Output, "file body") {
		t.Fatalf("expected read in same round to succeed (not be poisoned by bash denial), got %+v", readRes)
	}
	if completeEv == nil || completeEv.Reason != schema.CompleteDone {
		t.Fatalf("expected normal completion after continuing round, got %+v", completeEv)
	}
}

func TestHarnessCompositionAndTurnVersion(t *testing.T) {
	env, dir := newEnv(t)
	hDir := filepath.Join(dir, ".affer", "harness")
	if err := os.MkdirAll(filepath.Join(hDir, "models"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(hDir, "tools.md"), []byte("TOOL RULE: prefer read before write"), 0o644)
	_ = os.WriteFile(filepath.Join(hDir, "models", "test.md"), []byte("TEST FAMILY HINT"), 0o644)

	cp := &capturingPlanProvider{
		fakeProvider: fakeProvider{
			scripts: [][]schema.AiEvent{textScript("ok")},
		},
	}
	env.ag.opts.Hooks.ResolveProvider = resolver(cp)
	env.ag.opts.Hooks.HarnessLoader = func() *harness.Spec {
		return harness.Load("", hDir)
	}

	ch, err := env.ag.RunSession(context.Background(), "s1", "hello harness", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = drain(t, ch)

	if len(cp.reqs) == 0 {
		t.Fatalf("expected captured request")
	}
	sys := cp.reqs[0].System
	if !strings.Contains(sys, "You are affer") || !strings.Contains(sys, "TOOL RULE") || !strings.Contains(sys, "TEST FAMILY HINT") {
		t.Fatalf("composed harness system prompt missing expected sections:\n%s", sys)
	}

	wantVer := harness.Load("", hDir).Version
	turns, err := env.st.ListTurns("s1", 10, 0)
	if err != nil || len(turns.Turns) != 1 {
		t.Fatalf("ListTurns err=%v turns=%+v", err, turns)
	}
	if turns.Turns[0].HarnessVersion != wantVer {
		t.Fatalf("turn HarnessVersion = %q, want %q", turns.Turns[0].HarnessVersion, wantVer)
	}
	sess, err := env.st.GetSession("s1")
	if err != nil {
		t.Fatal(err)
	}
	if sess.HarnessVersion != wantVer {
		t.Fatalf("session HarnessVersion = %q, want %q", sess.HarnessVersion, wantVer)
	}
}

func TestAgentTelemetryRecordsTurnProviderAndFailureSignals(t *testing.T) {
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("AFFER_TELEMETRY", "")
	env, _ := newEnv(t)
	dataDir := t.TempDir()
	rec := telemetry.NewRecorder(&config.TelemetryConfig{Enabled: true, Mode: telemetry.ModeLocal}, dataDir, "0.0.1")

	env.ag.opts.Telemetry = rec
	env.ag.opts.SessionKind = "run"
	env.ag.opts.Ephemeral = true
	env.ag.opts.Hooks.ResolveProvider = resolver(&fakeProvider{scripts: [][]schema.AiEvent{
		{
			{Type: "tool_call", CallID: "c1", Tool: "ls", InvalidArgs: `{"broken":`},
			{Type: "usage", Usage: &schema.Usage{Input: 100, Output: 40}},
			{Type: "end", StopReason: schema.StopToolUse},
		},
		{
			{Type: "text_delta", Text: "recovered cleanly"},
			{Type: "usage", Usage: &schema.Usage{Input: 120, Output: 20}},
			{Type: "end", StopReason: schema.StopEndTurn},
		},
	}})

	ch, err := env.ag.RunSession(context.Background(), "s1", "secret user prompt must never enter telemetry", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = drain(t, ch)

	rep, err := telemetry.Summarize(rec.EventsPath(), telemetry.StatsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.TotalTurns != 1 || rep.EphemeralTurns != 1 || rep.TotalSignals != 1 {
		t.Fatalf("unexpected agent telemetry report: %+v", rep)
	}
	if len(rep.Providers) != 1 || rep.Providers[0].Calls != 2 || rep.Providers[0].OKCount != 2 {
		t.Fatalf("expected 2 successful provider calls recorded, got %+v", rep.Providers)
	}
	if len(rep.Hotspots) != 1 || rep.Hotspots[0].FailureClass != "invalid_tool_args" || rep.Hotspots[0].Tool != "ls" {
		t.Fatalf("expected invalid_tool_args hotspot on ls, got %+v", rep.Hotspots)
	}
	evs, _ := telemetry.ReadEvents(rec.EventsPath())
	for _, ev := range evs {
		if strings.Contains(ev.Signature, "secret user prompt") {
			t.Fatalf("telemetry leaked prompt: %+v", ev)
		}
	}
}
