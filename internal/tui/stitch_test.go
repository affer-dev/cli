package tui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/charmbracelet/x/ansi"
)

func TestStitchTextDeltas(t *testing.T) {
	vm := Stitch([]schema.AgentEvent{
		{Type: "user_message", Text: "hello"},
		{Type: "text_delta", Text: "Hi "},
		{Type: "text_delta", Text: "there"},
		{Type: "round_end"},
		{Type: "complete", Reason: schema.CompleteDone},
	})
	if len(vm.Messages) != 2 {
		t.Fatalf("want 2 messages, got %d", len(vm.Messages))
	}
	if vm.Messages[0].Role != schema.RoleUser || vm.Messages[0].Text != "hello" {
		t.Errorf("bad user message: %+v", vm.Messages[0])
	}
	if vm.Messages[1].Text != "Hi there" {
		t.Errorf("assistant text not stitched: %q", vm.Messages[1].Text)
	}
	if !vm.Done || vm.CompleteReason != schema.CompleteDone {
		t.Errorf("completion not recorded: done=%v reason=%v", vm.Done, vm.CompleteReason)
	}
}

func TestStitchToolRowStates(t *testing.T) {
	vm := Stitch([]schema.AgentEvent{
		{Type: "tool_start", Tool: "bash", CallID: "c1", Args: map[string]any{"command": "ls -la"}},
		{Type: "tool_start", Tool: "read", CallID: "c2", Args: map[string]any{"path": "a.go"}},
		{Type: "tool_result", Tool: "bash", CallID: "c1", Output: "file1\nfile2"},
		{Type: "tool_result", Tool: "read", CallID: "c2", Output: "boom", IsError: true},
	})
	var rows []*ToolRow
	for _, m := range vm.Messages {
		rows = append(rows, m.ToolRows...)
	}
	if len(rows) != 2 {
		t.Fatalf("want 2 tool rows, got %d", len(rows))
	}
	if rows[0].State != ToolDone || rows[0].IsError {
		t.Errorf("c1 should be done: %+v", rows[0])
	}
	if rows[1].State != ToolFailed || !rows[1].IsError {
		t.Errorf("c2 should be failed: %+v", rows[1])
	}
	if rows[0].Args != "command=ls -la" {
		t.Errorf("bad arg summary: %q", rows[0].Args)
	}
	if rows[0].Result != "file1 …" {
		t.Errorf("bad result preview (first line only): %q", rows[0].Result)
	}
}

func TestStitchToolResultWithoutStart(t *testing.T) {
	vm := Stitch([]schema.AgentEvent{
		{Type: "tool_result", Tool: "glob", CallID: "cx", Output: "x"},
	})
	var rows []*ToolRow
	for _, m := range vm.Messages {
		rows = append(rows, m.ToolRows...)
	}
	if len(rows) != 1 || rows[0].State != ToolDone {
		t.Fatalf("synthesized row missing or wrong: %+v", rows)
	}
}

func TestStitchReasoningAndInterrupt(t *testing.T) {
	vm := Stitch([]schema.AgentEvent{
		{Type: "text_delta", Text: "partial"},
		{Type: "reasoning_delta", Text: "hmm "},
		{Type: "reasoning_delta", Text: "why"},
		{Type: "complete", Reason: schema.CompleteAborted, Message: "canceled"},
	})
	m := vm.Messages[0]
	if m.Thinking == nil || m.Thinking.Text != "hmm why" {
		t.Errorf("thinking block wrong: %+v", m.Thinking)
	}
	if !m.Interrupt {
		t.Error("interrupt flag not set on abort")
	}
	if vm.Error != "canceled" {
		t.Errorf("abort message not surfaced: %q", vm.Error)
	}
}

func TestStitchUsageAccumulation(t *testing.T) {
	vm := Stitch([]schema.AgentEvent{
		{Type: "round_end", Usage: &schema.Usage{Input: 1000, Output: 200, CacheRead: 50}},
		{Type: "round_end", Usage: &schema.Usage{Input: 1000, Output: 100}},
	})
	if vm.InputTokens != 2000 || vm.OutputTokens != 300 || vm.CacheTokens != 50 {
		t.Errorf("usage wrong: in=%d out=%d cache=%d", vm.InputTokens, vm.OutputTokens, vm.CacheTokens)
	}
}

func TestStitchNoticeAndStatus(t *testing.T) {
	vm := Stitch([]schema.AgentEvent{
		{Type: "status", Status: schema.PhaseGenerating},
		{Type: "notice", Message: "compact done"},
	})
	if vm.Status != schema.PhaseGenerating || vm.Notice != "compact done" {
		t.Errorf("status/notice wrong: %+v", vm)
	}
}

func TestToolRowRendering(t *testing.T) {
	theme := NewTheme(builtinPalettes["affer"], true)
	vm := NewViewModel()
	vm.Apply(schema.AgentEvent{Type: "user_message", Text: "go"})
	vm.Apply(schema.AgentEvent{Type: "tool_start", Tool: "bash", CallID: "c1", Args: map[string]any{"command": "ls"}})
	frame := RenderConversation(vm, theme, 80, "◐")
	if !strings.Contains(frame, "bash ls") {
		t.Errorf("running row not rendered: %q", frame)
	}
	vm.Apply(schema.AgentEvent{Type: "tool_result", Tool: "bash", CallID: "c1", Output: "ok"})
	frame = RenderConversation(vm, theme, 80, "◐")
	if !strings.Contains(frame, "● bash") || !strings.Contains(frame, "│ ok") {
		t.Errorf("done row not rendered: %q", frame)
	}
}

func TestRenderAssistantMarkdownish(t *testing.T) {
	theme := NewTheme(builtinPalettes["affer"], true)
	out := renderAssistantText("# Title\n- item one\n```go\ncode\n```\nplain", theme, 80)
	if !strings.Contains(out, "Title") || !strings.Contains(out, "• item one") || !strings.Contains(out, "code") {
		t.Errorf("markdown-ish render wrong: %q", out)
	}
}

func TestRenderThinkingCollapsed(t *testing.T) {
	theme := NewTheme(builtinPalettes["affer"], true)
	tb := &ThinkingBlock{Text: "line1\nline2"}
	out := renderThinking(tb, theme)
	if !strings.Contains(out, "▸") || !strings.Contains(out, "2 lines") {
		t.Errorf("collapsed thinking wrong: %q", out)
	}
	tb.Expanded = true
	out = renderThinking(tb, theme)
	if !strings.Contains(out, "line2") {
		t.Errorf("expanded thinking missing body: %q", out)
	}
}

func TestStitchParallelToolGroupingAndMessageID(t *testing.T) {
	vm := Stitch([]schema.AgentEvent{
		{Type: "user_message", Text: "go"},
		{Type: "tool_start", MessageID: "msg_a", CallID: "c1", Tool: "read", Args: map[string]any{"path": "a.go"}},
		{Type: "tool_start", MessageID: "msg_a", CallID: "c2", Tool: "glob", Args: map[string]any{"pattern": "*.go"}},
		{Type: "tool_result", CallID: "c1", Tool: "read", Output: "ok1"},
		{Type: "tool_result", CallID: "c2", Tool: "glob", Output: "ok2"},
		{Type: "round_end", MessageID: "msg_a", Usage: &schema.Usage{Input: 50, Output: 10}},
	})
	if len(vm.Messages) != 2 {
		t.Fatalf("parallel tool calls split across messages: got %d messages", len(vm.Messages))
	}
	if len(vm.Messages[1].ToolRows) != 2 {
		t.Fatalf("want 2 grouped tool rows, got %d", len(vm.Messages[1].ToolRows))
	}
	if vm.Messages[1].Usage == nil || vm.Messages[1].Usage.Input != 50 {
		t.Fatalf("usage not attributed by MessageID: %+v", vm.Messages[1].Usage)
	}
}

func TestBannerBorderAlignment(t *testing.T) {
	th := NewTheme(builtinPalettes["affer"], true)
	out := RenderBanner(BannerInfo{
		AppName: "afference",
		Version: "0.2.0",
		User:    "dev",
		Model:   "anthropic/claude",
		Cwd:     "/repo",
	}, th, 80)
	lines := strings.Split(out, "\n")
	if len(lines) < 5 {
		t.Fatalf("banner too short: %q", out)
	}
	wantW := len([]rune(lines[0]))
	for i, l := range lines {
		if w := len([]rune(l)); w != wantW {
			t.Errorf("banner line %d rune width = %d, want %d: %q", i, w, wantW, l)
		}
	}
}

func TestAssistantResponseAppearsBelowPriorNotice(t *testing.T) {
	th := NewTheme(builtinPalettes["affer"], true)
	vm := NewViewModel()
	vm.Apply(schema.AgentEvent{Type: "user_message", Text: "hey bro whats up"})
	vm.AddNotice("permission mode: auto mode on")
	vm.Apply(schema.AgentEvent{Type: "text_delta", Text: "Hey! Ready to help."})
	vm.Apply(schema.AgentEvent{Type: "complete", Reason: schema.CompleteDone})

	out := RenderConversation(vm, th, 80, "")
	noticePos := strings.Index(out, "permission mode: auto mode on")
	replyPos := strings.Index(out, "Hey! Ready to help.")
	if noticePos < 0 || replyPos < 0 {
		t.Fatalf("missing notice or reply in rendered conversation: %q", out)
	}
	if replyPos < noticePos {
		t.Fatalf("expected assistant reply below prior notice, got:\n%s", out)
	}
}

func TestStatusDetailAndAssistantLineWrap(t *testing.T) {
	th := NewTheme(builtinPalettes["affer"], true)
	vm := NewViewModel()
	vm.Apply(schema.AgentEvent{
		Type:    "status",
		Status:  schema.PhaseGenerating,
		Message: "retrying (HTTP 503 high demand) in 2s · attempt 1/5",
	})
	stLine := RenderStatus(vm, th, 3*time.Second)
	if !strings.Contains(stLine, "retrying (HTTP 503 high demand)") {
		t.Fatalf("status line missing retry detail: %q", stLine)
	}

	longText := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron pi"
	vm.Apply(schema.AgentEvent{Type: "text_delta", Text: longText})
	if vm.StatusDetail != "" {
		t.Fatalf("expected StatusDetail cleared once text_delta arrives, got %q", vm.StatusDetail)
	}
	rendered := RenderConversation(vm, th, 40, "")
	if strings.Contains(rendered, "…") {
		t.Fatalf("expected long assistant reply to wrap instead of clipping:\n%s", rendered)
	}
	if !strings.Contains(rendered, "omicron") || !strings.Contains(rendered, "pi") {
		t.Fatalf("expected wrapped output to preserve trailing words:\n%s", rendered)
	}
}

func TestRemoveQueuedNoticeKeepsOpenAssistantIndexValid(t *testing.T) {
	vm := NewViewModel()
	vm.Apply(schema.AgentEvent{Type: "user_message", Text: "first"})
	vm.AddQueuedNotice("q1", "queued prompt follow up (1 pending)")
	vm.Apply(schema.AgentEvent{Type: "text_delta", Text: "part 1 "})
	if vm.openAssistant != 2 {
		t.Fatalf("expected openAssistant=2, got %d", vm.openAssistant)
	}
	vm.Apply(schema.AgentEvent{Type: "queued_sent", MessageID: "q1", Text: "follow up"})
	if vm.openAssistant != 1 {
		t.Fatalf("expected openAssistant decremented to 1, got %d", vm.openAssistant)
	}
	vm.Apply(schema.AgentEvent{Type: "text_delta", Text: "part 2"})
	if len(vm.Messages) != 2 || vm.Messages[1].Text != "part 1 part 2" {
		t.Fatalf("expected assistant stream to stay intact after notice removal, got %+v", vm.Messages)
	}
	if vm.Notice != "" {
		t.Fatalf("expected Notice cleared, got %q", vm.Notice)
	}

	// Fallback path without QueuedID matches preview notice prefix.
	vm.AddNotice("queued prompt fallback msg (1 pending)")
	vm.Apply(schema.AgentEvent{Type: "queued_sent", Text: "fallback msg"})
	for _, m := range vm.Messages {
		if strings.Contains(m.Text, "queued prompt") {
			t.Fatalf("expected fallback queued notice removed, got %+v", m)
		}
	}
}

func TestRenderWidthClampingAndBlankThinkingGuard(t *testing.T) {
	th := NewTheme(builtinPalettes["affer"], true)
	vm := NewViewModel()
	vm.Apply(schema.AgentEvent{Type: "reasoning_delta", Text: "   \n\t  "})
	vm.Messages[0].Thinking.Expanded = true
	vm.Apply(schema.AgentEvent{
		Type:   "tool_start",
		CallID: "c1",
		Tool:   "read",
		Args:   map[string]any{"path": "/a/b/c.png"},
	})
	vm.Apply(schema.AgentEvent{
		Type:    "tool_result",
		CallID:  "c1",
		Tool:    "read",
		IsError: true,
		Output:  strings.Repeat("very_long_error_token_", 10),
	})
	vm.Apply(schema.AgentEvent{
		Type:    "status",
		Status:  schema.PhaseGenerating,
		Message: strings.Repeat("status_detail_", 10),
	})

	const width = 50
	conv := RenderConversation(vm, th, width, "")
	if strings.Contains(conv, "thinking") {
		t.Fatalf("expected whitespace-only thinking omitted:\n%s", conv)
	}
	for _, line := range strings.Split(conv, "\n") {
		if w := ansi.StringWidth(line); w > width {
			t.Fatalf("conversation line exceeds width %d (got %d): %q", width, w, line)
		}
	}

	tmp := t.TempDir()
	app, err := NewApp(Options{Config: config.NewDefault(), DataDir: filepath.Join(tmp, "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if app.Agent == nil {
		t.Fatal("expected NewApp to construct Agent")
	}
	app.VM = vm
	m := newModel(app)
	m.width = width
	m.height = 30
	foot := m.renderFooter(0)
	for _, line := range strings.Split(foot, "\n") {
		if w := ansi.StringWidth(line); w > width {
			t.Fatalf("footer line exceeds width %d (got %d): %q", width, w, line)
		}
	}
}

func TestApplyPollResultPreservesTailAndValidUTF8AtCap(t *testing.T) {
	const maxPollBytes = 256 * 1024
	vm := NewViewModel()
	// Fill FullResult to exactly maxPollBytes using 3-byte UTF-8 runes + ASCII padding
	// so the tail boundary lands in the middle of a multi-byte rune.
	chunk := "日本語" // 9 bytes
	full := strings.Repeat(chunk, maxPollBytes/len(chunk))
	full += strings.Repeat("a", maxPollBytes-len(full))
	if len(full) != maxPollBytes {
		t.Fatalf("setup len = %d, want %d", len(full), maxPollBytes)
	}

	row := &ToolRow{FullResult: full}
	newOut := "shell_1: running\nlatest poll output 日本語"
	vm.applyPollResult(row, schema.AgentEvent{Output: newOut})

	if row.FullResult == "" {
		t.Fatal("applyPollResult wiped FullResult at cap")
	}
	if len(row.FullResult) > maxPollBytes {
		t.Fatalf("FullResult len = %d exceeds cap %d", len(row.FullResult), maxPollBytes)
	}
	if !utf8.ValidString(row.FullResult) {
		t.Fatal("FullResult contains invalid UTF-8 after tail truncation")
	}
	if !strings.HasSuffix(row.FullResult, newOut) {
		t.Fatalf("FullResult missing newly appended poll output at tail")
	}
	if !strings.Contains(row.FullResult, "── poll ──") {
		t.Fatalf("FullResult missing poll separator")
	}
}

func TestTruncateNonPositiveNoPanic(t *testing.T) {
	if got := truncate("hello", -1); got != "" {
		t.Fatalf("truncate(-1) = %q, want empty", got)
	}
	if got := truncate("hello", 0); got != "" {
		t.Fatalf("truncate(0) = %q, want empty", got)
	}
}

func TestShortenPathMixedSlashesAndWindowsDriveCase(t *testing.T) {
	if got := shortenPath(`c:/Users/Dev/proj/src\main.go`, `C:\Users\Dev\proj`); got != "src/main.go" {
		t.Fatalf("shortenPath mixed Windows = %q, want src/main.go", got)
	}
	if got := shortenPath(`C:\Users\Dev\proj`, `c:/Users/Dev/proj/`); got != "." {
		t.Fatalf("shortenPath exact root = %q, want .", got)
	}
	if got := shortenPath(`/home/dev/proj\pkg/a.go`, `/home/dev/proj`); got != "pkg/a.go" {
		t.Fatalf("shortenPath mixed POSIX = %q, want pkg/a.go", got)
	}
}

func TestPreviewLinesNormalizesCRLF(t *testing.T) {
	got := previewLines("a\r\nb\r\n", 10)
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("previewLines(CRLF) = %#v, want [a b]", got)
	}
	gotCR := previewLines("x\ry\r", 10)
	if len(gotCR) != 2 || gotCR[0] != "x" || gotCR[1] != "y" {
		t.Fatalf("previewLines(CR) = %#v, want [x y]", gotCR)
	}
}

func TestReasoningAndTextAfterToolCallsStayChronological(t *testing.T) {
	vm := NewViewModel()
	vm.Apply(schema.AgentEvent{Type: "user_message", Text: "check files"})

	// Round 1: thinking -> tool_start -> tool_result
	vm.Apply(schema.AgentEvent{Type: "reasoning_delta", MessageID: "m1", Text: "First I should inspect."})
	vm.Apply(schema.AgentEvent{Type: "tool_start", MessageID: "m1", CallID: "c1", Tool: "ls", Args: map[string]any{"path": "."}})
	vm.Apply(schema.AgentEvent{Type: "tool_result", CallID: "c1", Tool: "ls", Output: "main.go"})

	// Round 2: new thinking -> final text (without an intervening round_end)
	vm.Apply(schema.AgentEvent{Type: "reasoning_delta", MessageID: "m2", Text: "Now I can summarize."})
	vm.Apply(schema.AgentEvent{Type: "text_delta", MessageID: "m2", Text: "Found main.go."})

	// Expect: [user, round1 thinking, round1 tool row, round2 thinking+text]
	if len(vm.Messages) != 4 {
		t.Fatalf("len(vm.Messages) = %d, want 4", len(vm.Messages))
	}
	if vm.Messages[1].Thinking == nil || vm.Messages[1].Thinking.Text != "First I should inspect." || len(vm.Messages[1].ToolRows) != 0 {
		t.Fatalf("msg[1] = %+v, want round-1 thinking without tools", vm.Messages[1])
	}
	if len(vm.Messages[2].ToolRows) != 1 || vm.Messages[2].Thinking != nil || vm.Messages[2].Text != "" {
		t.Fatalf("msg[2] = %+v, want round-1 tool row only", vm.Messages[2])
	}
	if vm.Messages[3].Thinking == nil || vm.Messages[3].Thinking.Text != "Now I can summarize." || vm.Messages[3].Text != "Found main.go." || len(vm.Messages[3].ToolRows) != 0 {
		t.Fatalf("msg[3] = %+v, want round-2 thinking + text after tool rows", vm.Messages[3])
	}

	// Also verify text_delta directly after a tool row (without reasoning_delta) splits cleanly.
	vm2 := NewViewModel()
	vm2.Apply(schema.AgentEvent{Type: "tool_start", MessageID: "m1", CallID: "c1", Tool: "read", Args: map[string]any{"path": "a.go"}})
	vm2.Apply(schema.AgentEvent{Type: "tool_result", CallID: "c1", Tool: "read", Output: "package a"})
	vm2.Apply(schema.AgentEvent{Type: "text_delta", MessageID: "m2", Text: "Done."})
	if len(vm2.Messages) != 2 {
		t.Fatalf("vm2 len(Messages) = %d, want 2", len(vm2.Messages))
	}
	if len(vm2.Messages[0].ToolRows) != 1 || vm2.Messages[0].Text != "" {
		t.Fatalf("vm2 msg[0] = %+v, want tool row only", vm2.Messages[0])
	}
	if vm2.Messages[1].Text != "Done." || len(vm2.Messages[1].ToolRows) != 0 {
		t.Fatalf("vm2 msg[1] = %+v, want text after tool row", vm2.Messages[1])
	}
}
