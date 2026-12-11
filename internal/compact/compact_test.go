package compact

import (
	"context"
	"errors"
	"math"
	"path/filepath"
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
	// Usage recorded with updateLastInput=false: prompt tokens include the
	// summarizer call, but last_input_tokens was overwritten to the estimate.
	if got.PromptTokens < 500 {
		t.Fatalf("summarizer usage not recorded: %d", got.PromptTokens)
	}
	// Summary stored as assistant message with marker.
	msgs, _ := st.History("s1", true)
	found := false
	var storedBody string
	for _, m := range msgs {
		if m.ID == id {
			found = true
			if m.Role != schema.RoleAssistant || !strings.HasPrefix(m.Parts[0].Text, SummaryMarker) {
				t.Fatalf("summary message wrong: %+v", m)
			}
			storedBody = strings.TrimPrefix(m.Parts[0].Text, SummaryMarker+"\n")
		}
	}
	// SetLastInputTokens estimates the stored summary body only (excluding marker).
	if got.LastInputTokens != EstimateTokens(storedBody) {
		t.Fatalf("last_input_tokens = %d, want %d (summary estimate)", got.LastInputTokens, EstimateTokens(storedBody))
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

func TestTruncateSessionContextExtractsPatchTextPaths(t *testing.T) {
	patchText := "*** Begin Patch\r\n" +
		"*** Update File: internal/foo/bar.go\r\n" +
		"@@\r\n-old\r\n+new\r\n" +
		"*** Add File: internal/foo/added.go\r\n" +
		"+package foo\r\n" +
		"*** Move to: internal/foo/moved.go\r\n" +
		"*** End Patch\r\n"
	msgs := []schema.Message{
		msg("u1", schema.RoleUser, "refactor foo"),
		{
			ID:   "a1",
			Role: schema.RoleAssistant,
			Parts: []schema.Part{{
				Type: schema.PartToolCall,
				Tool: "patch",
				Args: map[string]any{"patch_text": patchText},
			}},
		},
		{
			ID:   "a2",
			Role: schema.RoleAssistant,
			Parts: []schema.Part{{
				Type: schema.PartToolCall,
				Tool: "patch",
				Args: map[string]any{"patch": "*** Delete File: internal/foo/legacy.go\n"},
			}},
		},
	}
	out := TruncateSessionContext(msgs, nil)
	for _, want := range []string{
		"internal/foo/bar.go",
		"internal/foo/added.go",
		"internal/foo/moved.go",
		"internal/foo/legacy.go",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("TruncateSessionContext missing %q in:\n%s", want, out)
		}
	}
}

func buildBenchMessages(n int) []schema.Message {
	msgs := make([]schema.Message, 0, n+2)
	msgs = append(msgs, schema.Message{
		ID:          "sum0",
		SessionID:   "s",
		Role:        schema.RoleAssistant,
		TimeCreated: 1,
		Parts:       []schema.Part{{ID: "ps0", Type: schema.PartText, Text: SummaryMarker + "\nEarlier summary of repo layout and prior decisions."}},
	})
	for i := 0; i < n; i++ {
		idx := strconv.Itoa(i)
		switch i % 3 {
		case 0:
			msgs = append(msgs, msg("u"+idx, schema.RoleUser, "Please inspect and update module "+idx+" "+strings.Repeat("context ", 30)))
		case 1:
			msgs = append(msgs, schema.Message{
				ID:          "a" + idx,
				SessionID:   "s",
				Role:        schema.RoleAssistant,
				TimeCreated: int64(i + 2),
				Parts: []schema.Part{
					{ID: "pt" + idx, Type: schema.PartText, Text: "Checking file " + idx},
					{
						ID:   "tc" + idx,
						Type: schema.PartToolCall,
						Tool: "edit",
						Args: map[string]any{
							"path":       "internal/pkg/file_" + idx + ".go",
							"old_string": strings.Repeat("old_line_"+idx+"\n", 8),
							"new_string": strings.Repeat("new_line_"+idx+"\n", 8),
						},
					},
				},
			})
		default:
			msgs = append(msgs, schema.Message{
				ID:          "r" + idx,
				SessionID:   "s",
				Role:        schema.RoleUser,
				TimeCreated: int64(i + 2),
				Parts: []schema.Part{
					{ID: "tr" + idx, Type: schema.PartToolResult, Tool: "edit", Text: "ok: updated file_" + idx + ".go " + strings.Repeat("diff ", 25)},
				},
			})
		}
	}
	return msgs
}

func TestBuildSummarizerWindowCachedRenderParity(t *testing.T) {
	msgs := buildBenchMessages(50)
	// Insert a second earlier summary in the middle so both pre-cutoff and
	// post-cutoff summaries are exercised alongside dropped messages and tool calls.
	midSum := schema.Message{
		ID:          "sum_mid",
		SessionID:   "s",
		Role:        schema.RoleAssistant,
		TimeCreated: 15,
		Parts:       []schema.Part{{ID: "pm", Type: schema.PartText, Text: SummaryMarker + "\nMid-session summary checkpoint."}},
	}
	msgs = append(msgs[:10], append([]schema.Message{midSum}, msgs[10:]...)...)

	// Compare against an independent reference implementation that renders directly
	// from Kept/Dropped using messageChars.
	for _, budget := range []int{2000, 8000, 32000, 100000} {
		got := buildSummarizerWindowWithin(msgs, budget)
		var wantB strings.Builder
		if got.DroppedCount > 0 {
			wantB.WriteString("[Omitted context notice] " + strconv.Itoa(got.DroppedCount) +
				" earlier message(s) were dropped before this summary window. " +
				"They are NOT included below; the digest may be incomplete.\n\n")
		}
		for i, m := range got.Kept {
			if i > 0 {
				wantB.WriteString("\n")
			}
			wantB.WriteString(messageChars(m))
		}
		want := wantB.String()
		if len(got.Kept) == 0 {
			want = "(no messages)"
		}
		want = boundTranscript(want, budget)
		if got.Transcript != want {
			t.Fatalf("budget=%d transcript mismatch:\ngot:  %q\nwant: %q", budget, got.Transcript, want)
		}
		if budget == 8000 {
			if got.DroppedCount == 0 {
				t.Fatalf("expected dropped messages at budget=8000")
			}
			if !strings.Contains(got.Transcript, "Earlier summary of repo layout") {
				t.Fatalf("expected earlier summary retained in transcript")
			}
			if !strings.Contains(got.Transcript, "Mid-session summary checkpoint.") {
				t.Fatalf("expected mid summary retained in transcript")
			}
			if !strings.Contains(got.Transcript, "[tool_call edit(") {
				t.Fatalf("expected tool_call rendering in transcript")
			}
		}
	}
}

func BenchmarkBuildSummarizerWindow(b *testing.B) {
	msgs := buildBenchMessages(120)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := buildSummarizerWindowWithin(msgs, 64000)
		if len(w.Transcript) == 0 {
			b.Fatal("empty transcript")
		}
	}
}

func TestCompact_KeepTailTurns(t *testing.T) {
	openTestSession := func(t *testing.T) (*store.Store, string) {
		t.Helper()
		st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		sess := &schema.Session{ID: "sess-tail", ProjectDir: t.TempDir(), Model: "mock/m"}
		if _, err := st.CreateSession(sess); err != nil {
			t.Fatal(err)
		}
		return st, sess.ID
	}

	seedThreeTurns := func(t *testing.T, st *store.Store, sid string, turn3Body string) {
		t.Helper()
		msgs := []*schema.Message{
			{ID: "u1", SessionID: sid, Role: schema.RoleUser, TimeCreated: 1, Parts: []schema.Part{{ID: "p1", Type: schema.PartText, Text: "turn 1 prompt"}}},
			{ID: "a1", SessionID: sid, Role: schema.RoleAssistant, TimeCreated: 2, Parts: []schema.Part{{ID: "p2", Type: schema.PartText, Text: "turn 1 reply"}}},
			{ID: "u2", SessionID: sid, Role: schema.RoleUser, TimeCreated: 3, Parts: []schema.Part{{ID: "p3", Type: schema.PartText, Text: "turn 2 prompt"}}},
			{ID: "a2", SessionID: sid, Role: schema.RoleAssistant, TimeCreated: 4, Parts: []schema.Part{{ID: "p4", Type: schema.PartToolCall, CallID: "call-t2", Tool: "read_file", Args: map[string]any{"path": "a.go"}}}},
			{ID: "r2", SessionID: sid, Role: schema.RoleUser, TimeCreated: 5, Parts: []schema.Part{{ID: "p5", Type: schema.PartToolResult, CallID: "call-t2", Tool: "read_file", Output: "package a"}}},
			{ID: "a2b", SessionID: sid, Role: schema.RoleAssistant, TimeCreated: 6, Parts: []schema.Part{{ID: "p6", Type: schema.PartText, Text: "turn 2 done"}}},
			{ID: "u3", SessionID: sid, Role: schema.RoleUser, TimeCreated: 7, Parts: []schema.Part{{ID: "p7", Type: schema.PartText, Text: "turn 3 prompt"}}},
			{ID: "a3", SessionID: sid, Role: schema.RoleAssistant, TimeCreated: 8, Parts: []schema.Part{{ID: "p8", Type: schema.PartToolCall, CallID: "call-t3", Tool: "read_file", Args: map[string]any{"path": "b.go"}}}},
			{ID: "r3", SessionID: sid, Role: schema.RoleUser, TimeCreated: 9, Parts: []schema.Part{{ID: "p9", Type: schema.PartToolResult, CallID: "call-t3", Tool: "read_file", Output: turn3Body}}},
			{ID: "a3b", SessionID: sid, Role: schema.RoleAssistant, TimeCreated: 10, Parts: []schema.Part{{ID: "p10", Type: schema.PartText, Text: "turn 3 done"}}},
		}
		for _, m := range msgs {
			if err := st.AppendMessage(m); err != nil {
				t.Fatalf("append %s: %v", m.ID, err)
			}
		}
	}

	summarizer := func(_ context.Context, _ string) (string, error) {
		return "Concise summary of earlier turns.", nil
	}

	t.Run("KeepTailTurns_0_backwards_compatible", func(t *testing.T) {
		st, sid := openTestSession(t)
		seedThreeTurns(t, st, sid, "package b")
		sumID, err := Compact(context.Background(), Options{
			Store: st, SessionID: sid, ContextWindow: 10000, Summarizer: summarizer, KeepTailTurns: 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		hist, err := st.History(sid, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(hist) != 1 || hist[0].ID != sumID {
			t.Fatalf("KeepTailTurns=0 history len=%d, want 1 summary message", len(hist))
		}
	})

	t.Run("KeepTailTurns_1_preserves_last_turn_with_fresh_IDs", func(t *testing.T) {
		st, sid := openTestSession(t)
		seedThreeTurns(t, st, sid, "package b // verbatim content")
		sumID, err := Compact(context.Background(), Options{
			Store: st, SessionID: sid, ContextWindow: 10000, Summarizer: summarizer, KeepTailTurns: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		hist, err := st.History(sid, false)
		if err != nil {
			t.Fatal(err)
		}
		// Expect: [Summary, u3', a3', r3', a3b'] = 5 messages
		if len(hist) != 5 || hist[0].ID != sumID {
			t.Fatalf("KeepTailTurns=1 history len=%d, want 5", len(hist))
		}
		if hist[1].ID == "u3" || hist[1].Parts[0].Text != "turn 3 prompt" {
			t.Fatalf("tail user turn not re-appended with fresh ID: id=%s text=%q", hist[1].ID, hist[1].Parts[0].Text)
		}
		if hist[2].Parts[0].CallID != "call-t3" || hist[3].Parts[0].CallID != "call-t3" || hist[3].Parts[0].Output != "package b // verbatim content" {
			t.Fatalf("tail tool call/result pairing damaged: %+v / %+v", hist[2].Parts, hist[3].Parts)
		}
		sess, err := st.GetSession(sid)
		if err != nil {
			t.Fatal(err)
		}
		if sess.LastInputTokens <= EstimateTokens("Concise summary of earlier turns.") {
			t.Fatalf("LastInputTokens (%d) did not include preserved tail estimate", sess.LastInputTokens)
		}
	})

	t.Run("KeepTailTurns_2_preserves_last_two_turns", func(t *testing.T) {
		st, sid := openTestSession(t)
		seedThreeTurns(t, st, sid, "package b")
		if _, err := Compact(context.Background(), Options{
			Store: st, SessionID: sid, ContextWindow: 10000, Summarizer: summarizer, KeepTailTurns: 2,
		}); err != nil {
			t.Fatal(err)
		}
		hist, err := st.History(sid, false)
		if err != nil {
			t.Fatal(err)
		}
		// Expect: [Summary] + 4 msgs from turn 2 + 4 msgs from turn 3 = 9 messages
		if len(hist) != 9 {
			t.Fatalf("KeepTailTurns=2 history len=%d, want 9", len(hist))
		}
		if hist[1].Parts[0].Text != "turn 2 prompt" || hist[5].Parts[0].Text != "turn 3 prompt" {
			t.Fatalf("unexpected preserved tail boundaries: %q / %q", hist[1].Parts[0].Text, hist[5].Parts[0].Text)
		}
	})

	t.Run("Oversized_tail_reduces_kept_turns", func(t *testing.T) {
		st, sid := openTestSession(t)
		// Turn 3 has ~4000 bytes (~1000 tokens), exceeding 50% of a 1000-token window.
		seedThreeTurns(t, st, sid, strings.Repeat("huge line\n", 400))
		sumID, err := Compact(context.Background(), Options{
			Store: st, SessionID: sid, ContextWindow: 1000, Summarizer: summarizer, KeepTailTurns: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		hist, err := st.History(sid, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(hist) != 1 || hist[0].ID != sumID {
			t.Fatalf("oversized tail was not dropped to reclaim headroom: len=%d", len(hist))
		}
	})

	t.Run("Single_turn_session_falls_back_cleanly", func(t *testing.T) {
		st, sid := openTestSession(t)
		if err := st.AppendMessage(&schema.Message{
			ID: "only-u1", SessionID: sid, Role: schema.RoleUser, TimeCreated: 1,
			Parts: []schema.Part{{ID: "p1", Type: schema.PartText, Text: "only turn"}},
		}); err != nil {
			t.Fatal(err)
		}
		sumID, err := Compact(context.Background(), Options{
			Store: st, SessionID: sid, ContextWindow: 10000, Summarizer: summarizer, KeepTailTurns: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		hist, err := st.History(sid, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(hist) != 1 || hist[0].ID != sumID {
			t.Fatalf("single-turn session history len=%d, want 1", len(hist))
		}
	})
}
