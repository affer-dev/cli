package tui

import (
	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFileCompletionPreservesDraftAndDoesNotSubmit(t *testing.T) {
	app, _ := newTestApp(t)
	if err := os.WriteFile(filepath.Join(app.Root, "notes with spaces.txt"), []byte("attached text"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(app.Root, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := newModel(app)
	m.setInput("review @notes please", len([]rune("review @notes")))
	if matches := m.completionMatches(); len(matches) != 1 || !matches[0].IsFile {
		t.Fatalf("file matches = %+v", matches)
	}
	if !strings.Contains(m.View(), "Files") {
		t.Fatal("file picker was not rendered")
	}
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if cmd != nil || app.Input != `review @"notes with spaces.txt" please` || m.cursor != len([]rune(`review @"notes with spaces.txt"`)) || app.IsRunning() {
		t.Fatalf("completion submitted or damaged draft: input=%q cursor=%d cmd=%v", app.Input, m.cursor, cmd != nil)
	}
	m.setInput("@doc", 4)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if app.Input != "@docs/" || m.slashDismissed {
		t.Fatalf("directory completion = %q", app.Input)
	}
	for _, draft := range []string{"mail a@notes", "```\n@notes", "!echo @notes"} {
		m.setInput(draft, len([]rune(draft)))
		if matches := m.fileMatches(); len(matches) != 0 {
			t.Fatalf("unexpected file matches for %q: %+v", draft, matches)
		}
	}
}

func TestCtrlFStartsFileAttachment(t *testing.T) {
	app, _ := newTestApp(t)
	if err := os.WriteFile(filepath.Join(app.Root, "shot.png"), []byte{'\x89', 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, 0o600); err != nil {
		t.Fatal(err)
	}
	m := newModel(app)
	m.setInput("look ", 5)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	m = next.(model)
	if cmd != nil || app.Input != "look @" || m.cursor != 6 {
		t.Fatalf("ctrl+f = input %q cursor %d cmd %v", app.Input, m.cursor, cmd != nil)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("shot")})
	m = next.(model)
	matches := m.completionMatches()
	if len(matches) != 1 || matches[0].Name != "@shot.png" {
		t.Fatalf("ctrl+f completion = %+v", matches)
	}
}

func TestDoubleEscapeHistoryAndDraftSafety(t *testing.T) {
	app, _ := newTestApp(t)
	app.VM.Apply(schema.AgentEvent{Type: "user_message", Text: "last submitted prompt"})
	m := newModel(app)
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)
	if app.Input != "" {
		t.Fatal("one Escape recalled a prompt")
	}
	m.escapeAt = time.Now().Add(-2 * time.Second)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)
	if app.Input != "" {
		t.Fatal("expired Escape recalled a prompt")
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)
	if app.Input != "last submitted prompt" {
		t.Fatalf("double Escape = %q", app.Input)
	}
	m.setInput("unsent durable draft", 5)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = next.(model)
	if app.Input != "" || m.quitting {
		t.Fatal("Ctrl+C did not save/clear draft safely")
	}
	m = newModel(app)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	m = next.(model)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("durable")})
	m = next.(model)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if app.Input != "unsent durable draft" {
		t.Fatalf("persistent Ctrl+R result = %q", app.Input)
	}
	m.cursor = len([]rune(app.Input))
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
	m = next.(model)
	if m.quitting || cmd != nil || app.Input != "unsent durable draft" {
		t.Fatal("Ctrl+D lost draft at end of input")
	}
	m.cursor = 0
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
	m = next.(model)
	if app.Input != "nsent durable draft" || m.quitting {
		t.Fatalf("Ctrl+D delete = %q", app.Input)
	}
}

func TestMultilineVisualColumnsWrappingAndGraphemes(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)
	m.setInput("abcdefghij\nx\nabcdefghij", 8)
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(model)
	if m.cursor != 12 {
		t.Fatalf("short line cursor = %d", m.cursor)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(model)
	if m.cursor != 21 {
		t.Fatalf("preferred column was lost: %d", m.cursor)
	}
	m.width = 24
	m.setInput(strings.Repeat("a", 35), 5)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(model)
	if m.cursor != 22 {
		t.Fatalf("wrapped cursor = %d", m.cursor)
	}
	m.setInput("a👩‍💻éb", 1)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m = next.(model)
	if m.cursor != 4 {
		t.Fatalf("emoji cursor = %d", m.cursor)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	m = next.(model)
	if app.Input != "aéb" || m.cursor != 1 {
		t.Fatalf("grapheme deletion = %q at %d", app.Input, m.cursor)
	}
	text := strings.Repeat("界👩‍💻é", 40)
	lines := visibleComposerLines(text, len([]rune(text)), 18)
	if len(lines) > composerMaxRows || !strings.Contains(strings.Join(lines, "\n"), "▏") {
		t.Fatalf("cursor is not in visible composer: %q", lines)
	}
	for _, line := range lines {
		if ansi.StringWidth(line) > 18 {
			t.Fatalf("composer overflow: %q (%d cells)", line, ansi.StringWidth(line))
		}
	}
}

func TestParseInputEmpty(t *testing.T) {
	for _, s := range []string{"", "   ", "\n", "  \n\n"} {
		p := ParseInput(s)
		if p.Kind != InputEmpty {
			t.Errorf("%q: want empty, got %d", s, p.Kind)
		}
	}
}

func TestParseInputPrompt(t *testing.T) {
	p := ParseInput("fix the bug")
	if p.Kind != InputPrompt || p.Text != "fix the bug" {
		t.Errorf("bad: %+v", p)
	}
}

func TestParseInputMultiline(t *testing.T) {
	p := ParseInput("line1\nline2")
	if p.Kind != InputMultiline || p.Text != "line1\nline2" {
		t.Errorf("bad: %+v", p)
	}
}

func TestParseInputSlash(t *testing.T) {
	cases := []struct {
		in, name, args string
	}{
		{"/help", "help", ""},
		{"/HELP", "help", ""},
		{"/theme catppuccin", "theme", "catppuccin"},
		{"/export   /tmp/out.md  ", "export", "/tmp/out.md"},
		{"/project:fix now", "project:fix", "now"},
	}
	for _, c := range cases {
		p := ParseInput(c.in)
		if p.Kind != InputSlash || p.Name != c.name || p.Args != c.args {
			t.Errorf("%q: got kind=%d name=%q args=%q", c.in, p.Kind, p.Name, p.Args)
		}
	}
}

func TestParseInputTrailingNewlineIsNotMultiline(t *testing.T) {
	p := ParseInput("/help\n")
	if p.Kind != InputSlash || p.Name != "help" {
		t.Errorf("bad: %+v", p)
	}
}

func TestParseInputMultilineSlashCommand(t *testing.T) {
	cases := []struct {
		in     string
		name   string
		args   string
		tokens []string
	}{
		{
			in:     "/review\nfocus on concurrency",
			name:   "review",
			args:   "focus on concurrency",
			tokens: []string{"focus", "on", "concurrency"},
		},
		{
			in:     "/diff\r\n--staged",
			name:   "diff",
			args:   "--staged",
			tokens: []string{"--staged"},
		},
	}
	for _, tc := range cases {
		p := ParseInput(tc.in)
		if p.Kind != InputSlash || p.Name != tc.name || p.Args != tc.args || !slices.Equal(p.Tokens, tc.tokens) {
			t.Errorf("%q: got kind=%d name=%q args=%q tokens=%v; want kind=%d name=%q args=%q tokens=%v",
				tc.in, p.Kind, p.Name, p.Args, p.Tokens, InputSlash, tc.name, tc.args, tc.tokens)
		}
	}
}
