package tui

import (
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/tools"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestAskCardWrapsLongInputVerticallyAndKeepsCursorVisible(t *testing.T) {
	app := &App{
		VM:    NewViewModel(),
		Theme: GetTheme("amber"),
	}
	m := newModel(app)
	m.width = 90
	m.height = 36
	m.req = &uiRequestMsg{
		req: uiRequest{
			kind: "ask",
			question: tools.AskQuestion{
				Header:   "Scope",
				Question: "What should provides LLM models mean?",
				Options:  []string{"Catalog", "Playground", "Both"},
			},
		},
	}

	// Short input baseline height.
	m.askBuf = "Both"
	m.askCursor = len([]rune(m.askBuf))
	shortCard := ansi.Strip(m.renderRequestPrompt())
	shortLines := len(strings.Split(shortCard, "\n"))

	// 240+ character prompt with a long unspaced API key token.
	longTail := "FINAL_TAIL_MARKER_XYZ"
	m.askBuf = "model catalog, yes also add a chat playground api key " +
		"7Nno2k9sfg7ScT8Vi0S_4JIy3Xwz4pH1ZsMju1HQ1q4_extraLongUnspacedTokenValue999888777 " +
		"follow these instructions integrate ads and keep everything responsive " + longTail
	m.askCursor = len([]rune(m.askBuf))

	longCard := ansi.Strip(m.renderRequestPrompt())
	longLines := len(strings.Split(longCard, "\n"))

	if longLines <= shortLines+1 {
		t.Fatalf("expected ask card to grow vertically for 240+ char input (short=%d, long=%d):\n%s", shortLines, longLines, longCard)
	}
	if !strings.Contains(longCard, "▏") {
		t.Fatalf("expected cursor glyph ▏ to remain visible in wrapped ask card:\n%s", longCard)
	}
	if !strings.Contains(longCard, longTail) {
		t.Fatalf("expected typed tail %q to remain visible without ellipsis truncation:\n%s", longTail, longCard)
	}
	for _, ln := range strings.Split(longCard, "\n") {
		if strings.Contains(ln, "model catalog") && strings.Contains(ln, "…") {
			t.Fatalf("ask input row was truncated with ellipsis instead of soft-wrapped:\n%s", ln)
		}
	}
	assertNoRoundedCorners(t, "ask_card_multiline", longCard)

	// Verify windowing + line hint when input exceeds responsive vertical cap.
	m.askBuf = strings.Repeat("word ", 400) + "VERY_END_TOKEN"
	m.askCursor = len([]rune(m.askBuf))
	hugeCard := ansi.Strip(m.renderRequestPrompt())
	if !strings.Contains(hugeCard, "▏") || !strings.Contains(hugeCard, "VERY_END_TOKEN") {
		t.Fatalf("expected cursor and tail visible in windowed ask card:\n%s", hugeCard)
	}
	if !strings.Contains(hugeCard, "(line ") {
		t.Fatalf("expected subtle (line X/Y) hint when ask input exceeds max rows:\n%s", hugeCard)
	}
}

func TestMainComposerWrapsLongSingleLineAndMatchesLineCount(t *testing.T) {
	th := GetTheme("amber")
	width := 80
	height := 36
	longTail := "END_OF_LONG_PROMPT"
	input := "Please inspect https://example.com/very/long/unspaced/url/path/with/many/segments/abcdefghijklmnopqrstuvwxyz0123456789 " +
		strings.Repeat("verify multi-line vertical expansion in composer ", 6) + longTail
	cursor := len([]rune(input))

	rendered := renderComposerAnimatedWithHeight(input, cursor, th, width, height, "openai/gpt-4o", "auto", true, false, true, "", "context 12k", "", -1)
	plain := ansi.Strip(rendered)

	if !strings.Contains(plain, "▏") {
		t.Fatalf("expected cursor ▏ visible in multi-line composer:\n%s", plain)
	}
	// Strip box borders and line breaks to verify the full wrapped tail is intact.
	var joined strings.Builder
	for _, ln := range strings.Split(plain, "\n") {
		if strings.HasPrefix(ln, "│") && strings.HasSuffix(ln, "│") {
			inner := strings.TrimSuffix(strings.TrimPrefix(ln, "│"), "│")
			inner = strings.TrimPrefix(inner, "  > ")
			inner = strings.TrimPrefix(inner, "    ")
			joined.WriteString(strings.TrimRight(inner, " "))
		}
	}
	if !strings.Contains(joined.String(), longTail+"▏") {
		t.Fatalf("expected tail %q+cursor visible across wrapped composer rows (joined=%q):\n%s", longTail, joined.String(), plain)
	}
	// Verify rendered height matches composerLineCountWithHeight 1-to-1.
	gotLines := len(strings.Split(rendered, "\n"))
	wantLines := composerLineCountWithHeight(input, cursor, width, height)
	if gotLines != wantLines {
		t.Fatalf("rendered composer lines = %d, composerLineCountWithHeight = %d", gotLines, wantLines)
	}
	// Verify composer expanded beyond 6 rows (up to 10 on height=36).
	if gotLines <= 10 { // 4 chrome lines + >6 content rows
		t.Fatalf("expected composer to grow beyond old 6-row cap, got %d total lines:\n%s", gotLines, plain)
	}
	for _, ln := range strings.Split(plain, "\n") {
		if w := ansi.StringWidth(ln); w > width {
			t.Fatalf("composer line width %d exceeds %d: %q", w, width, ln)
		}
	}
}

func TestAskCardFullCursorEditingAndNavigation(t *testing.T) {
	app := &App{
		VM:    NewViewModel(),
		Theme: GetTheme("amber"),
	}
	m := newModel(app)
	m.width = 60
	m.height = 30
	replyCh := make(chan uiReply, 1)
	m.req = &uiRequestMsg{
		req: uiRequest{
			kind: "ask",
			question: tools.AskQuestion{
				Header:   "Edit",
				Question: "Provide details",
			},
			reply: replyCh,
		},
	}

	send := func(msg tea.KeyMsg) {
		next, _ := m.handlePromptKey(msg)
		m = next.(model)
	}
	typeText := func(s string) {
		send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)})
	}

	// Type initial text, move left, and insert in the middle.
	typeText("hello wrld")
	for i := 0; i < 3; i++ {
		send(tea.KeyMsg{Type: tea.KeyLeft})
	}
	typeText("o")
	if m.askBuf != "hello world" {
		t.Fatalf("mid-buffer insert = %q, want %q", m.askBuf, "hello world")
	}

	// Home / Ctrl+A jumps to 0; Delete removes forward char/grapheme.
	send(tea.KeyMsg{Type: tea.KeyCtrlA})
	if m.askCursor != 0 {
		t.Fatalf("ctrl+a cursor = %d, want 0", m.askCursor)
	}
	send(tea.KeyMsg{Type: tea.KeyDelete})
	if m.askBuf != "ello world" || m.askCursor != 0 {
		t.Fatalf("delete at 0 = (%q, %d), want (%q, 0)", m.askBuf, m.askCursor, "ello world")
	}
	typeText("H")
	send(tea.KeyMsg{Type: tea.KeyCtrlE})
	if m.askBuf != "Hello world" || m.askCursor != len([]rune(m.askBuf)) {
		t.Fatalf("ctrl+e = (%q, %d)", m.askBuf, m.askCursor)
	}

	// Ctrl+W deletes previous word cleanly.
	send(tea.KeyMsg{Type: tea.KeyCtrlW})
	if m.askBuf != "Hello " {
		t.Fatalf("ctrl+w = %q, want %q", m.askBuf, "Hello ")
	}

	// Ctrl+J / shift+enter inserts newline, Up/Down navigates across rows.
	typeText("line1")
	send(tea.KeyMsg{Type: tea.KeyCtrlJ})
	typeText("line2")
	if m.askBuf != "Hello line1\nline2" {
		t.Fatalf("after ctrl+j = %q", m.askBuf)
	}
	curBeforeUp := m.askCursor
	send(tea.KeyMsg{Type: tea.KeyUp})
	if m.askCursor >= curBeforeUp {
		t.Fatalf("expected up to move cursor to previous row: before=%d after=%d", curBeforeUp, m.askCursor)
	}
	curAfterUp := m.askCursor
	send(tea.KeyMsg{Type: tea.KeyDown})
	if m.askCursor <= curAfterUp {
		t.Fatalf("expected down to move cursor back to row 2: afterUp=%d afterDown=%d", curAfterUp, m.askCursor)
	}

	// Ctrl+U clears current line back to newline.
	send(tea.KeyMsg{Type: tea.KeyCtrlU})
	if m.askBuf != "Hello line1\n" {
		t.Fatalf("ctrl+u = %q, want %q", m.askBuf, "Hello line1\n")
	}

	// Verify rendered card shows cursor ▏ at active cursor position when windowed.
	m.askBuf = strings.Repeat("alpha beta ", 80)
	m.askCursor = 12 // near start of huge buffer
	card := ansi.Strip(m.renderRequestPrompt())
	if !strings.Contains(card, "▏") || !strings.Contains(card, "(line 1/") {
		t.Fatalf("expected cursor ▏ and line 1 windowing hint:\n%s", card)
	}
}
