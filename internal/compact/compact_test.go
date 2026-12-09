package compact

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

func msg(id string, role schema.Role, text string) schema.Message {
	return schema.Message{
		ID: id, SessionID: "s", Role: role, TimeCreated: time.Now().UnixMilli(),
		Parts: []schema.Part{{ID: "p_" + id, Type: schema.PartText, Text: text}},
	}
}

func TestBuildSummarizerWindowCapsAndNotice(t *testing.T) {
	var msgs []schema.Message
	// 10 messages of ~10KB each with a 12.5k-token context window → 25k char cap.
	for i := 0; i < 5; i++ {
		msgs = append(msgs, msg("m1", schema.RoleUser, strings.Repeat("u", 10000)))
		msgs = append(msgs, msg("a1", schema.RoleAssistant, strings.Repeat("a", 10000)))
	}
	w := BuildSummarizerWindow(msgs, 12500)
	if w.DroppedCount == 0 {
		t.Fatalf("expected dropped messages, got 0")
	}
	if !strings.Contains(w.Transcript, "[Omitted context notice]") {
		t.Fatalf("expected omission notice, got: %.120s", w.Transcript)
	}
	if len(w.Transcript) > 30000 {
		t.Fatalf("transcript too large: %d", len(w.Transcript))
	}
	// Dropped messages should not appear (their content is unique 'a'/'u' runs,
	// so check the count of message lines instead).
	lines := strings.Count(w.Transcript, "user: ") + strings.Count(w.Transcript, "assistant: ")
	if lines != 10-w.DroppedCount {
		t.Fatalf("kept %d message lines, dropped %d", lines, w.DroppedCount)
	}
}

func TestBuildSummarizerWindowKeepsSummary(t *testing.T) {
	big := strings.Repeat("x", 30000)
	msgs := []schema.Message{
		msg("old", schema.RoleUser, big),
		{ID: "sum", SessionID: "s", Role: schema.RoleAssistant, TimeCreated: 1,
			Parts: []schema.Part{{ID: "p", Type: schema.PartText, Text: SummaryMarker + "\nprev summary"}}},
		msg("new", schema.RoleUser, big),
	}
	w := BuildSummarizerWindow(msgs, 10000)
	if !strings.Contains(w.Transcript, "prev summary") {
		t.Fatalf("prior summary message must be retained")
	}
}

func TestBuildSummarizerWindowHeadTailCap(t *testing.T) {
	long := strings.Repeat("A", 1000) + "MIDDLE_MARKER" + strings.Repeat("B", 1000)
	w := BuildSummarizerWindow([]schema.Message{msg("m", schema.RoleUser, long)}, 1000000)
	if w.DroppedCount != 0 {
		t.Fatalf("nothing should be dropped")
	}
	// 8000 head/tail cap: message is only ~2000 chars, so uncapped.
	if !strings.Contains(w.Transcript, "MIDDLE_MARKER") {
		t.Fatalf("short message must be kept whole")
	}
	long2 := strings.Repeat("A", 20000) + "MIDDLE_MARKER" + strings.Repeat("B", 20000)
	w2 := BuildSummarizerWindow([]schema.Message{msg("m2", schema.RoleUser, long2)}, 1000000)
	if strings.Contains(w2.Transcript, "MIDDLE_MARKER") {
		t.Fatalf("middle of an oversized message must be elided")
	}
	if !strings.Contains(w2.Transcript, "[... truncated ...]") {
		t.Fatalf("expected truncation marker")
	}
}

func TestSummarizerRetainsHostContextAndTextAttachments(t *testing.T) {
	w := BuildSummarizerWindow([]schema.Message{{Role: schema.RoleUser, Parts: []schema.Part{
		{Type: schema.PartContext, Text: "Directory instruction: preserve compatibility."},
		{Type: schema.PartAttachment, Path: "requirements.txt", Mime: "text/plain", Text: "Must support offline execution."},
	}}}, 100000)
	for _, want := range []string{"preserve compatibility", "requirements.txt", "Must support offline execution"} {
		if !strings.Contains(w.Transcript, want) {
			t.Errorf("summary input lost %q", want)
		}
	}
}

func TestTruncateSessionContextDigest(t *testing.T) {
	dropped := []schema.Message{
		msg("u", schema.RoleUser, "please fix the login bug"),
		{ID: "a", SessionID: "s", Role: schema.RoleAssistant, TimeCreated: 1,
			Parts: []schema.Part{
				{ID: "p1", Type: schema.PartToolCall, Tool: "read", Args: map[string]any{"path": "/tmp/x.go"}},
				{ID: "p2", Type: schema.PartToolCall, Tool: "read", Args: map[string]any{"path": "/tmp/y.go"}},
				{ID: "p3", Type: schema.PartToolCall, Tool: "bash", Args: map[string]any{"command": "ls"}},
			}},
	}
	digest := TruncateSessionContext(dropped, []schema.Message{msg("r", schema.RoleAssistant, "recent turn")})
	for _, want := range []string{"please fix the login bug", "read: 2 call(s)", "bash: 1 call(s)", "/tmp/x.go", "recent turn"} {
		if !strings.Contains(digest, want) {
			t.Fatalf("digest missing %q:\n%s", want, digest)
		}
	}
}

func TestCompactStoresSummaryAndMeta(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, err := st.CreateSession(&schema.Session{ID: "s1", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})
	if err != nil {
		t.Fatal(err)
	}
	_ = sess
	for i := 0; i < 4; i++ {
		m := msg("um"+string(rune('0'+i)), schema.RoleUser, "prompt number "+string(rune('0'+i)))
		m.SessionID = "s1"
		st.AppendMessage(&m)
	}

	summarizerCalls := 0
	fake := func(ctx context.Context, transcript string) (string, error) {
		summarizerCalls++
		if !strings.Contains(transcript, "prompt number") {
			t.Errorf("transcript missing prompts")
		}
		return "the user asked four prompts", nil
	}
	id, err := Compact(context.Background(), Options{
		Store: st, SessionID: "s1", ContextWindow: 100000,
		Summarizer:      fake,
		SummarizerUsage: &schema.Usage{Input: 500, Output: 20},
		Price:           schema.ModelPrice{Input: 3, Output: 15, ContextWindow: 100000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if summarizerCalls != 1 {
		t.Fatalf("summarizer called %d times", summarizerCalls)
	}
	got, _ := st.GetSession("s1")
	if got.SummaryMessageID != id {
		t.Fatalf("summary_message_id = %q, want %q", got.SummaryMessageID, id)
	}
	wantTokens := EstimateTokens(SummaryMarker + "\nthe user asked four prompts")
	// SetLastInputTokens estimates the summary body only.
	if got.LastInputTokens != EstimateTokens("the user asked four prompts") {
		t.Fatalf("last_input_tokens = %d, want %d (summary estimate)", got.LastInputTokens, EstimateTokens("the user asked four prompts"))
	}
	_ = wantTokens
	// Usage recorded with updateLastInput=false: prompt tokens include the
	// summarizer call, but last_input_tokens was overwritten to the estimate.
	if got.PromptTokens < 500 {
		t.Fatalf("summarizer usage not recorded: %d", got.PromptTokens)
	}
	// Summary stored as assistant message with marker.
	msgs, _ := st.History("s1", true)
	found := false
	for _, m := range msgs {
		if m.ID == id {
			found = true
			if m.Role != schema.RoleAssistant || !strings.HasPrefix(m.Parts[0].Text, SummaryMarker) {
				t.Fatalf("summary message wrong: %+v", m)
			}
		}
	}
	if !found {
		t.Fatalf("summary message %q not in history", id)
	}
	// History(false) should now start at the summary.
	recent, _ := st.History("s1", false)
	if len(recent) != 1 {
		t.Fatalf("History(false) = %d messages after compaction, want 1", len(recent))
	}
}

func TestCompactFallsBackToDeterministic(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.CreateSession(&schema.Session{ID: "s1", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})
	m := msg("u1", schema.RoleUser, "important user prompt")
	m.SessionID = "s1"
	st.AppendMessage(&m)

	// Failing summarizer.
	_, err = Compact(context.Background(), Options{Store: st, SessionID: "s1", ContextWindow: 100000,
		Summarizer: func(ctx context.Context, t string) (string, error) { return "", errors.New("llm down") }})
	if err != nil {
		t.Fatal(err)
	}
	msgs, _ := st.History("s1", true)
	last := msgs[len(msgs)-1]
	if !strings.Contains(last.Parts[0].Text, "important user prompt") {
		t.Fatalf("deterministic fallback should include the user prompt")
	}

	// Empty summarizer also falls back.
	_, err = Compact(context.Background(), Options{Store: st, SessionID: "s1", ContextWindow: 100000,
		Summarizer: func(ctx context.Context, t string) (string, error) { return "   ", nil }})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCompactUsagePropagatesUnknownPricing(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err = st.CreateSession(&schema.Session{ID: "s1", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1}); err != nil {
		t.Fatal(err)
	}
	_, err = Compact(context.Background(), Options{Store: st, SessionID: "s1", ContextWindow: 100000,
		Summarizer:      func(context.Context, string) (string, error) { return "summary", nil },
		SummarizerUsage: &schema.Usage{Input: 12, Output: 3, CacheRead: 5}, Price: schema.ModelPrice{Input: 3, Output: 15, PricingUnknown: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	session, err := st.GetSession("s1")
	if err != nil {
		t.Fatal(err)
	}
	if !session.PricingUnknown || session.Cost != 0 || session.PromptTokens != 12 || session.CompletionTokens != 3 || session.CacheReadTokens != 5 {
		t.Fatalf("compaction usage/pricing lost: %+v", session)
	}
}

func TestRecoverContextKeepsLastUserTurn(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.CreateSession(&schema.Session{ID: "s1", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})
	m1 := msg("u1", schema.RoleUser, "first prompt about ancient history")
	m1.SessionID = "s1"
	st.AppendMessage(&m1)
	a1 := msg("a1", schema.RoleAssistant, "old answer")
	a1.SessionID = "s1"
	st.AppendMessage(&a1)
	m2 := msg("u2", schema.RoleUser, "current question")
	m2.SessionID = "s1"
	st.AppendMessage(&m2)

	_, err = RecoverContext(context.Background(), Options{Store: st, SessionID: "s1", ContextWindow: 100000,
		Summarizer: func(ctx context.Context, t string) (string, error) { return "summary of older turns", nil }})
	if err != nil {
		t.Fatal(err)
	}
	recent, _ := st.History("s1", false)
	if len(recent) != 2 {
		t.Fatalf("after recovery History(false) = %d msgs, want summary + last user turn", len(recent))
	}
	if recent[0].Role != schema.RoleAssistant || !strings.HasPrefix(recent[0].Parts[0].Text, SummaryMarker) {
		t.Fatalf("first message should be the summary")
	}
	if !strings.Contains(recent[1].Parts[0].Text, "current question") {
		t.Fatalf("last user turn must be preserved: %+v", recent[1])
	}
}

func TestRecoverContextSkipsContextOnlyAndToolResultMessages(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.CreateSession(&schema.Session{ID: "s1", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})
	add := func(m schema.Message) {
		m.SessionID = "s1"
		if err := st.AppendMessage(&m); err != nil {
			t.Fatal(err)
		}
	}
	add(msg("u0", schema.RoleUser, "old prompt"))
	add(msg("a0", schema.RoleAssistant, "old answer"))
	current := msg("u1", schema.RoleUser, "current question")
	current.Parts = append(current.Parts, schema.Part{ID: "p_u1_ctx", Type: schema.PartContext, Text: "[Runtime context at turn start]"})
	add(current)
	add(schema.Message{ID: "a1", Role: schema.RoleAssistant, TimeCreated: 2, Parts: []schema.Part{
		{ID: "p_a1", Type: schema.PartToolCall, CallID: "c1", Tool: "read", Args: map[string]any{"path": "x"}}}})
	add(schema.Message{ID: "r1", Role: schema.RoleUser, TimeCreated: 3, Parts: []schema.Part{
		{ID: "p_r1", Type: schema.PartToolResult, CallID: "c1", Tool: "read", Output: "body"},
		{ID: "p_r1_ctx", Type: schema.PartContext, Text: "<!-- subtree: x/AFFER.md -->\nrule"}}})
	add(schema.Message{ID: "h1", Role: schema.RoleUser, TimeCreated: 4, Parts: []schema.Part{
		{ID: "p_h1", Type: schema.PartContext, Text: "[Hook output: Stop]\nnote"}}})

	_, err = RecoverContext(context.Background(), Options{Store: st, SessionID: "s1", ContextWindow: 100000,
		Summarizer: func(ctx context.Context, t string) (string, error) { return "summary", nil }})
	if err != nil {
		t.Fatal(err)
	}
	recent, _ := st.History("s1", false)
	if len(recent) != 5 || recent[1].Parts[0].Text != "current question" {
		t.Fatalf("recovery must keep the whole active turn from the real prompt, got %d msgs: %+v", len(recent), recent)
	}
}

// A summarizer whose request no longer fits the model window must be retried
// with a narrower transcript instead of failing compaction outright.
func TestCompactShrinksTranscriptOnSummarizerOverflow(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.CreateSession(&schema.Session{ID: "s1", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})
	for i := 0; i < 30; i++ {
		m := msg("m"+strconv.Itoa(i), schema.RoleUser, strings.Repeat("long history line ", 2000))
		m.SessionID = "s1"
		if err := st.AppendMessage(&m); err != nil {
			t.Fatal(err)
		}
	}
	var widths []int
	summarizer := func(ctx context.Context, transcript string) (string, error) {
		widths = append(widths, len(transcript))
		if len(transcript) > 200000 {
			return "", errors.New("ai: openai: 400 Bad Request: prompt is too long: 210000 tokens > 200000 maximum")
		}
		return "condensed history", nil
	}
	if _, err := Compact(context.Background(), Options{Store: st, SessionID: "s1", ContextWindow: 1000000,
		Summarizer: summarizer}); err != nil {
		t.Fatal(err)
	}
	if len(widths) < 2 || widths[len(widths)-1] >= widths[0] {
		t.Fatalf("expected a narrower retry, widths = %v", widths)
	}
	recent, _ := st.History("s1", false)
	if len(recent) != 1 || !strings.Contains(recent[0].Parts[0].Text, "condensed history") {
		t.Fatalf("summary from the retried call not stored: %+v", recent)
	}
}

// Whole-thread recovery folds the active turn too, so a turn that is itself
// larger than the window can still be retried.
func TestRecoverContextFoldsWholeThread(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.CreateSession(&schema.Session{ID: "s1", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1})
	for _, m := range []schema.Message{msg("u1", schema.RoleUser, "old prompt"), msg("a1", schema.RoleAssistant, "old answer"),
		msg("u2", schema.RoleUser, "current huge question")} {
		m.SessionID = "s1"
		if err := st.AppendMessage(&m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := RecoverContext(context.Background(), Options{Store: st, SessionID: "s1", ContextWindow: 100000,
		Summarizer: func(ctx context.Context, t string) (string, error) { return "summary", nil }, NoKeepLastUserTurn: true}); err != nil {
		t.Fatal(err)
	}
	recent, _ := st.History("s1", false)
	if len(recent) != 1 || !strings.HasPrefix(recent[0].Parts[0].Text, SummaryMarker) {
		t.Fatalf("whole-thread recovery must leave only the summary, got %+v", recent)
	}
}

func TestIsUserTurn(t *testing.T) {
	cases := []struct {
		name  string
		parts []schema.Part
		want  bool
	}{
		{"prompt", []schema.Part{{Type: schema.PartText, Text: "hi"}}, true},
		{"attachment only", []schema.Part{{Type: schema.PartText}, {Type: schema.PartAttachment, Path: "a.png"}}, true},
		{"context only", []schema.Part{{Type: schema.PartContext, Text: "hook"}}, false},
		{"tool results and images", []schema.Part{{Type: schema.PartToolResult}, {Type: schema.PartAttachment}, {Type: schema.PartContext, Text: "x"}}, false},
	}
	for _, c := range cases {
		if got := isUserTurn(schema.Message{Role: schema.RoleUser, Parts: c.parts}); got != c.want {
			t.Errorf("%s: isUserTurn=%v, want %v", c.name, got, c.want)
		}
	}
}

func TestBuildSummarizerWindowTokenToCharBudget(t *testing.T) {
	// 128k-token context window → 64k tokens = 256,000 chars budget.
	// 20 messages of 10,000 chars (~200KB total) must all be retained (under the
	// old 1-char-per-token bug, 64k chars would have dropped ~14 of them).
	var msgs20 []schema.Message
	for i := 0; i < 20; i++ {
		msgs20 = append(msgs20, msg("m"+strconv.Itoa(i), schema.RoleUser, strings.Repeat("x", 10000)))
	}
	w20 := BuildSummarizerWindow(msgs20, 128000)
	if w20.DroppedCount != 0 || len(w20.Kept) != 20 {
		t.Fatalf("128k-token window prematurely dropped messages: kept=%d dropped=%d len=%d", len(w20.Kept), w20.DroppedCount, len(w20.Transcript))
	}

	// 30 messages of 10,000 chars (~300KB total) exceed the 256,000-char cap,
	// so earlier messages are dropped while keeping ~25 messages within budget.
	var msgs30 []schema.Message
	for i := 0; i < 30; i++ {
		msgs30 = append(msgs30, msg("m"+strconv.Itoa(i), schema.RoleUser, strings.Repeat("y", 10000)))
	}
	w30 := BuildSummarizerWindow(msgs30, 128000)
	if w30.DroppedCount == 0 {
		t.Fatalf("expected overflow messages to be dropped beyond 256k chars")
	}
	if len(w30.Transcript) > 256000 {
		t.Fatalf("transcript length %d exceeded 256000-char cap", len(w30.Transcript))
	}
	if len(w30.Kept) < 24 {
		t.Fatalf("kept only %d messages for 128k-token window; expected >= 24", len(w30.Kept))
	}
}

func TestBuildSummarizerWindowEdgeCases(t *testing.T) {
	for _, tc := range []struct {
		name          string
		contextWindow int
		want          int
	}{
		{"negative", -50000, minWindowChars},
		{"zero", 0, minWindowChars},
		{"small_below_min", 4000, minWindowChars},
		{"exact_min_boundary", 8000, minWindowChars},
		{"realistic_100k", 100000, 200000},
		{"realistic_128k", 128000, 256000},
		{"max_int_no_overflow", math.MaxInt, math.MaxInt},
		{"half_max_int_no_overflow", math.MaxInt / 2, (math.MaxInt / 4) * charsPerToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := summarizerWindowMaxChars(tc.contextWindow); got != tc.want {
				t.Fatalf("summarizerWindowMaxChars(%d) = %d, want %d", tc.contextWindow, got, tc.want)
			}
		})
	}

	// Verify BuildSummarizerWindow clamps zero/negative windows cleanly to minWindowChars.
	msgs := []schema.Message{
		msg("m1", schema.RoleUser, strings.Repeat("a", 10000)),
		msg("m2", schema.RoleUser, strings.Repeat("b", 10000)),
		msg("m3", schema.RoleUser, strings.Repeat("c", 10000)),
	}
	for _, cw := range []int{-100, 0, 2000} {
		w := BuildSummarizerWindow(msgs, cw)
		if len(w.Transcript) > minWindowChars {
			t.Fatalf("contextWindow=%d: transcript len %d > minWindowChars %d", cw, len(w.Transcript), minWindowChars)
		}
		if w.DroppedCount == 0 {
			t.Fatalf("contextWindow=%d: expected older messages dropped at minWindowChars clamp", cw)
		}
	}
}

func TestCompactOverflowShrinkWithCorrectedTokenBudget(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "s1", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1}); err != nil {
		t.Fatal(err)
	}
	// 24 messages of 10,000 chars (~240KB) fit inside the corrected 256k-char
	// budget for a 128k-token window, then trigger a summarizer overflow retry.
	for i := 0; i < 24; i++ {
		m := msg("m"+strconv.Itoa(i), schema.RoleUser, strings.Repeat("z", 10000))
		m.SessionID = "s1"
		if err := st.AppendMessage(&m); err != nil {
			t.Fatal(err)
		}
	}
	var widths []int
	summarizer := func(_ context.Context, transcript string) (string, error) {
		widths = append(widths, len(transcript))
		if len(transcript) > 150000 {
			return "", errors.New("prompt is too long: maximum context length exceeded")
		}
		return "shrunk summary", nil
	}
	if _, err := Compact(context.Background(), Options{
		Store:         st,
		SessionID:     "s1",
		ContextWindow: 128000,
		Summarizer:    summarizer,
	}); err != nil {
		t.Fatal(err)
	}
	if len(widths) != 2 || widths[0] <= 150000 || widths[1] > 150000 {
		t.Fatalf("expected 1 overflow shrink from >150k to <=150k, got widths=%v", widths)
	}
	recent, _ := st.History("s1", false)
	if len(recent) != 1 || !strings.Contains(recent[0].Parts[0].Text, "shrunk summary") {
		t.Fatalf("expected shrunk summary stored, got %+v", recent)
	}
}
