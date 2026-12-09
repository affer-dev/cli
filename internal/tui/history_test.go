package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
)

func TestPromptHistoryBoundedReadAndDedup(t *testing.T) {
	dir := t.TempDir()
	histPath := filepath.Join(dir, "prompt-history.json")

	// Oversized history file (> maxPromptHistoryBytes) is ignored safely.
	oversized := `["` + strings.Repeat("a", maxPromptHistoryBytes+1024) + `"]`
	if err := os.WriteFile(histPath, []byte(oversized), 0o600); err != nil {
		t.Fatal(err)
	}
	app := &App{
		dataDir: dir,
		VM: &ViewModel{
			Messages: []*MessageView{
				{Role: schema.RoleUser, Text: "first"},
				{Role: schema.RoleUser, Text: "first"},
				{Role: schema.RoleAssistant, Text: "ignored"},
				{Role: schema.RoleUser, Text: "second"},
			},
		},
	}
	got := promptHistory(app)
	if len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Fatalf("promptHistory = %#v, want [first second]", got)
	}
}

func TestAddHistorySelfHealingTrimAndAtomicPersistence(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)

	// Fill history close to maxPromptHistoryBytes with three 700 KiB entries (~2.1 MiB).
	chunk := strings.Repeat("x", 700*1024)
	m.addHistory("a-" + chunk)
	m.addHistory("b-" + chunk)
	m.addHistory("c-" + chunk)
	m.addHistory("final-short-prompt")

	histPath := filepath.Join(app.dataDir, "prompt-history.json")
	info, err := os.Stat(histPath)
	if err != nil {
		t.Fatalf("stat prompt-history.json: %v", err)
	}
	if info.Size() > maxPromptHistoryBytes {
		t.Fatalf("persisted history size %d exceeded cap %d", info.Size(), maxPromptHistoryBytes)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("history file mode = %o, want 0600", info.Mode().Perm())
	}

	raw, err := os.ReadFile(histPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved []string
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("unmarshal persisted history: %v", err)
	}
	if len(saved) == 0 || saved[len(saved)-1] != "final-short-prompt" {
		t.Fatalf("expected newest prompt persisted after trim, got len=%d last=%q", len(saved), saved[len(saved)-1])
	}
	if len(saved) >= 4 {
		t.Fatalf("expected oldest oversized entries to be trimmed, got %d entries", len(saved))
	}
}

func TestHandleHistorySearchKeyCycleWrapAndEdits(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)
	m.history = []string{"unrelated", "Fix Alpha Bug", "deploy prod", "fix alpha regression"}
	m.historySearch = true
	m.historyMatch = len(m.history) - 1

	// Case-insensitive substring match via runes.
	for _, r := range "ALPHA" {
		next, _ := m.handleHistorySearchKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = next.(model)
	}
	if m.historyMatch != 3 {
		t.Fatalf("initial match = %d, want 3", m.historyMatch)
	}

	// Ctrl+R cycles to older match (index 1).
	next, _ := m.handleHistorySearchKey(tea.KeyMsg{Type: tea.KeyCtrlR})
	m = next.(model)
	if m.historyMatch != 1 {
		t.Fatalf("after 1st ctrl+r match = %d, want 1", m.historyMatch)
	}

	// Next Ctrl+R wraps back to newest match (index 3) instead of getting stuck at -1.
	next, _ = m.handleHistorySearchKey(tea.KeyMsg{Type: tea.KeyCtrlR})
	m = next.(model)
	if m.historyMatch != 3 {
		t.Fatalf("after 2nd ctrl+r wrap match = %d, want 3", m.historyMatch)
	}

	// Enter applies matched history entry and closes search.
	next, _ = m.handleHistorySearchKey(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if m.historySearch || app.Input != "fix alpha regression" {
		t.Fatalf("after enter: search=%v input=%q", m.historySearch, app.Input)
	}

	// Backspace and Esc behavior.
	m.historySearch = true
	m.historyQuery = "zz"
	m.historyMatch = len(m.history) - 1
	next, _ = m.handleHistorySearchKey(tea.KeyMsg{Type: tea.KeyBackspace})
	m = next.(model)
	if m.historyQuery != "z" {
		t.Fatalf("after backspace query = %q, want %q", m.historyQuery, "z")
	}
	next, _ = m.handleHistorySearchKey(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)
	if m.historySearch {
		t.Fatal("esc did not close history search")
	}

	// Empty history safety.
	empty := newModel(app)
	empty.history = nil
	empty.historySearch = true
	empty.historyMatch = 0
	for i := 0; i < 3; i++ {
		next, _ = empty.handleHistorySearchKey(tea.KeyMsg{Type: tea.KeyCtrlR})
		empty = next.(model)
		if empty.historyMatch != -1 {
			t.Fatalf("empty history ctrl+r #%d: match=%d, want -1", i, empty.historyMatch)
		}
	}
}
