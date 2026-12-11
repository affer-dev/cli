package tui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestVimNormalClampsOutOfRangeCursor(t *testing.T) {
	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	for _, tc := range []struct {
		name   string
		cursor int
		key    rune
	}{
		{"negative w", -5, 'w'},
		{"negative b", -5, 'b'},
		{"negative x", -5, 'x'},
		{"overflow w", 99, 'w'},
		{"overflow b", 99, 'b'},
		{"overflow x", 99, 'x'},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newModel(app)
			m.vimNormal = true
			m.app.Input = "hello world"
			m.cursor = tc.cursor
			next, _ := m.handleVimNormalKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{tc.key}})
			got := next.(model)
			n := len([]rune(got.app.Input))
			if got.cursor < 0 || got.cursor > n {
				t.Fatalf("cursor out of bounds after %q: %d (len=%d)", tc.key, got.cursor, n)
			}
		})
	}
}

func TestVimMotionsAndAskBackspaceGraphemeClusters(t *testing.T) {
	family := "👨\u200d👩\u200d👧\u200d👦" // 7 runes, 1 grapheme
	accent := "e\u0301"                // 2 runes, 1 grapheme
	familyRunes := len([]rune(family))
	accentRunes := len([]rune(accent))

	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.vimNormal = true
	m.app.Input = family + accent + "z"
	m.cursor = 0

	// 'l' jumps past the entire ZWJ emoji cluster.
	next, _ := m.handleVimNormalKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	m = next.(model)
	if m.cursor != familyRunes {
		t.Fatalf("after l on ZWJ emoji: cursor=%d, want %d", m.cursor, familyRunes)
	}

	// 'h' jumps back to 0 over the entire ZWJ emoji cluster.
	next, _ = m.handleVimNormalKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'h'}})
	m = next.(model)
	if m.cursor != 0 {
		t.Fatalf("after h on ZWJ emoji: cursor=%d, want 0", m.cursor)
	}

	// 'x' deletes the entire ZWJ emoji cluster atomically.
	next, _ = m.handleVimNormalKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m = next.(model)
	if m.app.Input != accent+"z" || m.cursor != 0 {
		t.Fatalf("after x on ZWJ emoji: input=%q cursor=%d, want %q 0", m.app.Input, m.cursor, accent+"z")
	}

	// 'a' steps past the entire combining-accent cluster and enters insert mode.
	next, _ = m.handleVimNormalKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = next.(model)
	if m.vimNormal || m.cursor != accentRunes {
		t.Fatalf("after a on combining accent: vimNormal=%v cursor=%d, want false %d", m.vimNormal, m.cursor, accentRunes)
	}

	// ask prompt backspace deletes trailing ZWJ emoji and combining accent atomically.
	m.req = &uiRequestMsg{req: uiRequest{kind: "ask", reply: make(chan uiReply, 1)}}
	m.askBuf = "ok" + accent + family
	m.askCursor = len([]rune(m.askBuf))
	next, _ = m.handlePromptKey(tea.KeyMsg{Type: tea.KeyBackspace})
	m = next.(model)
	if m.askBuf != "ok"+accent {
		t.Fatalf("ask backspace 1 = %q, want %q", m.askBuf, "ok"+accent)
	}
	next, _ = m.handlePromptKey(tea.KeyMsg{Type: tea.KeyBackspace})
	m = next.(model)
	if m.askBuf != "ok" {
		t.Fatalf("ask backspace 2 = %q, want %q", m.askBuf, "ok")
	}
}

func TestVimNormalMultilineJKBeforeHistory(t *testing.T) {
	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.width = 80
	m.vimNormal = true
	m.history = []string{"older-prompt"}
	m.histIdx = -1
	m.app.Input = "first line\nsecond line"
	m.cursor = 3 // "fir|st line"

	// 'j' moves down to row 1 of the multiline draft rather than touching history.
	next, _ := m.handleVimNormalKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m = next.(model)
	if m.app.Input != "first line\nsecond line" {
		t.Fatalf("j unexpectedly replaced draft: %q", m.app.Input)
	}
	if m.cursor != len([]rune("first line\n"))+3 {
		t.Fatalf("after j cursor = %d, want %d", m.cursor, len([]rune("first line\n"))+3)
	}

	// 'k' moves back up to row 0 of the draft.
	next, _ = m.handleVimNormalKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	m = next.(model)
	if m.app.Input != "first line\nsecond line" || m.cursor != 3 {
		t.Fatalf("after k back to row 0: input=%q cursor=%d", m.app.Input, m.cursor)
	}

	// Another 'k' at the top row boundary falls through to history.
	next, _ = m.handleVimNormalKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	m = next.(model)
	if m.app.Input != "older-prompt" || m.histIdx != 0 {
		t.Fatalf("expected history fallback at top row: input=%q histIdx=%d", m.app.Input, m.histIdx)
	}
}
