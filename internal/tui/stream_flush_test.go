package tui

import (
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
)

func TestFirstTokenImmediateFlushAndDeltaCoalescing(t *testing.T) {
	app := &App{
		Cfg:   config.NewDefault(),
		VM:    NewViewModel(),
		Theme: GetTheme("affer"),
		Root:  t.TempDir(),
	}
	m := newModel(app)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(model)

	// First reasoning_delta must update m.frame.Rendered immediately with no spinner tick.
	updated, _ = m.Update(agentEventMsg(schema.AgentEvent{Type: "reasoning_delta", Text: "thinking-first"}))
	m = updated.(model)
	if m.frame == nil || !strings.Contains(m.frame.Rendered, "thinking · 1 line") {
		t.Fatalf("expected immediate first reasoning_delta render without spinner tick, got:\n%s", m.View())
	}

	// First text_delta must update m.frame.Rendered immediately with no spinner tick.
	updated, _ = m.Update(agentEventMsg(schema.AgentEvent{Type: "text_delta", Text: "hello-first-token"}))
	m = updated.(model)
	if m.frame == nil || !strings.Contains(m.frame.Rendered, "hello-first-token") {
		t.Fatalf("expected immediate first text_delta render without spinner tick, got:\n%s", m.View())
	}

	// pumpEvents coalesces already-buffered deltas into one batch in exact order.
	ch := make(chan schema.AgentEvent, 16)
	for _, tok := range []string{"A", "B", "C", "D", "E"} {
		ch <- schema.AgentEvent{Type: "text_delta", Text: tok}
	}
	close(ch)

	msg := pumpEvents(ch)()
	batch, ok := msg.(agentEventBatchMsg)
	if !ok {
		t.Fatalf("expected agentEventBatchMsg for buffered burst, got %T", msg)
	}
	if len(batch) != 5 {
		t.Fatalf("expected 5 coalesced events, got %d", len(batch))
	}
	updated, _ = m.Update(batch)
	m = updated.(model)
	if !strings.Contains(m.frame.Rendered, "hello-first-tokenABCDE") {
		t.Fatalf("expected coalesced batch in rendered frame, got:\n%s", m.frame.Rendered)
	}
}
