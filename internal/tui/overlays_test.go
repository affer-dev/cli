package tui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestMoveModalIdxClampsPageJumpAndWrapsSingleStep(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)
	m.openModal(modalTheme)

	items := m.buildModalItems()
	var selectable []int
	for i, it := range items {
		if !it.IsHeader {
			selectable = append(selectable, i)
		}
	}
	if len(selectable) < 4 {
		t.Fatalf("need at least 4 selectable theme items, got %d", len(selectable))
	}

	// Near top: pgup (-6) clamps to first selectable item instead of wrapping to bottom.
	m.modalIdx = selectable[1]
	m.moveModalIdx(-6)
	if m.modalIdx != selectable[0] {
		t.Fatalf("pgup near top: modalIdx = %d, want first selectable %d", m.modalIdx, selectable[0])
	}

	// Single-step up (-1) at top wraps to last selectable item.
	m.moveModalIdx(-1)
	if m.modalIdx != selectable[len(selectable)-1] {
		t.Fatalf("single up at top: modalIdx = %d, want last selectable %d", m.modalIdx, selectable[len(selectable)-1])
	}

	// Single-step down (+1) at bottom wraps to first selectable item.
	m.moveModalIdx(1)
	if m.modalIdx != selectable[0] {
		t.Fatalf("single down at bottom: modalIdx = %d, want first selectable %d", m.modalIdx, selectable[0])
	}

	// Near bottom: pgdown (+6) clamps to last selectable item instead of wrapping to top.
	m.modalIdx = selectable[len(selectable)-2]
	m.moveModalIdx(6)
	if m.modalIdx != selectable[len(selectable)-1] {
		t.Fatalf("pgdown near bottom: modalIdx = %d, want last selectable %d", m.modalIdx, selectable[len(selectable)-1])
	}
}

func TestModalConnectKeyClearsPlaintextBuffer(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	app, _ := newTestApp(t)

	for _, tc := range []struct {
		name string
		key  tea.KeyMsg
	}{
		{"esc", tea.KeyMsg{Type: tea.KeyEsc}},
		{"ctrl+c", tea.KeyMsg{Type: tea.KeyCtrlC}},
		{"enter", tea.KeyMsg{Type: tea.KeyEnter}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newModel(app)
			m.modal = modalConnectKey
			m.connectTarget = "openai"
			m.connectKeyBuf = "sk-secret-value-123"

			next, _ := m.handleModalKey(tc.key)
			got := next.(model)
			if got.connectKeyBuf != "" {
				t.Fatalf("after %s: connectKeyBuf = %q, want empty", tc.name, got.connectKeyBuf)
			}
		})
	}
}

func TestModalSessionRenameGraphemeBackspace(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)
	m.modal = modalSessionRename
	m.renameBuf = "hello e\u0301👩‍💻"

	// First backspace deletes entire ZWJ emoji cluster.
	next, _ := m.handleModalKey(tea.KeyMsg{Type: tea.KeyBackspace})
	m = next.(model)
	if m.renameBuf != "hello e\u0301" {
		t.Fatalf("after 1st backspace = %q, want %q", m.renameBuf, "hello e\u0301")
	}

	// Second backspace deletes base rune + combining acute accent together.
	next, _ = m.handleModalKey(tea.KeyMsg{Type: tea.KeyBackspace})
	m = next.(model)
	if m.renameBuf != "hello " {
		t.Fatalf("after 2nd backspace = %q, want %q", m.renameBuf, "hello ")
	}
}
