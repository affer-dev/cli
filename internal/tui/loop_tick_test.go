package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/affer-dev/affer/internal/schema"
)

// containsLoopTick executes cmd (and flattens any tea.BatchMsg) and reports
// whether a loopTickMsg was produced.
func containsLoopTick(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	msg := cmd()
	if msg == nil {
		return false
	}
	switch v := msg.(type) {
	case loopTickMsg:
		return true
	case tea.BatchMsg:
		for _, sub := range v {
			if containsLoopTick(sub) {
				return true
			}
		}
	}
	return false
}

func countLoopFires(app *App) int {
	n := 0
	for _, m := range app.VM.Messages {
		if strings.HasPrefix(m.Text, "loop firing: ") {
			n++
		}
	}
	return n
}

func finishLoopRun(app *App) {
	app.mu.Lock()
	cancel := app.cancel
	app.cancel = nil
	app.running = false
	app.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func TestLoopTickRearmsAcrossMultipleFires(t *testing.T) {
	prev := loopTickInterval
	loopTickInterval = 5 * time.Millisecond
	t.Cleanup(func() { loopTickInterval = prev })

	app, _ := newTestApp(t)
	m := newModel(app)
	m.width, m.height = 80, 24

	// Arm a short loop interval.
	app.SetLoop(15*time.Millisecond, "check status")

	// First fire.
	time.Sleep(20 * time.Millisecond)
	next, cmd := m.Update(loopTickMsg{})
	m = next.(model)
	if got := countLoopFires(app); got != 1 {
		t.Fatalf("after 1st due tick: loop fires = %d, want 1", got)
	}
	if !containsLoopTick(cmd) {
		t.Fatal("1st loop fire dropped loopTick(); subsequent ticks would never arrive")
	}

	// Simulate the first run finishing so the session is idle for the next tick.
	finishLoopRun(app)

	// Second fire proves the loop continues firing across consecutive intervals.
	time.Sleep(20 * time.Millisecond)
	next, cmd = m.Update(loopTickMsg{})
	m = next.(model)
	if got := countLoopFires(app); got != 2 {
		t.Fatalf("after 2nd due tick: loop fires = %d, want 2", got)
	}
	if !containsLoopTick(cmd) {
		t.Fatal("2nd loop fire dropped loopTick()")
	}

	finishLoopRun(app)

	// Stopping the loop prevents further fires while keeping the idle ticker clean.
	if !app.StopLoop() {
		t.Fatal("StopLoop() = false, want true")
	}
	time.Sleep(20 * time.Millisecond)
	next, cmd = m.Update(loopTickMsg{})
	m = next.(model)
	if got := countLoopFires(app); got != 2 {
		t.Fatalf("after StopLoop(): loop fires = %d, want 2", got)
	}
	if !containsLoopTick(cmd) {
		t.Fatal("idle loopTickMsg should keep single ticker alive")
	}
}

func TestLoopTickSkipsWhenBusyAndRearms(t *testing.T) {
	prev := loopTickInterval
	loopTickInterval = 5 * time.Millisecond
	t.Cleanup(func() { loopTickInterval = prev })

	app, _ := newTestApp(t)
	m := newModel(app)
	m.width, m.height = 80, 24

	app.SetLoop(20*time.Millisecond, "poll ci")

	// Mark session busy when the first interval becomes due.
	app.mu.Lock()
	app.running = true
	app.mu.Unlock()

	time.Sleep(25 * time.Millisecond)
	next, cmd := m.Update(loopTickMsg{})
	m = next.(model)

	if got := countLoopFires(app); got != 0 {
		t.Fatalf("busy session fired loop (%d times), want 0", got)
	}
	if app.Input != "" {
		t.Fatalf("busy loop tick polluted composer input: %q", app.Input)
	}
	if !containsLoopTick(cmd) {
		t.Fatal("busy loopTickMsg dropped loopTick()")
	}

	// Clearing busy immediately must NOT retroactively fire the skipped tick
	// because the schedule already advanced.
	app.mu.Lock()
	app.running = false
	app.mu.Unlock()
	if p, ok := app.LoopDue(); ok {
		t.Fatalf("skipped fire triggered retroactively: %q", p)
	}

	// Once the next interval elapses while idle, the loop fires cleanly.
	time.Sleep(25 * time.Millisecond)
	next, cmd = m.Update(loopTickMsg{})
	m = next.(model)
	if got := countLoopFires(app); got != 1 {
		t.Fatalf("after idle interval: loop fires = %d, want 1", got)
	}
	if !containsLoopTick(cmd) {
		t.Fatal("post-busy loop fire dropped loopTick()")
	}
	finishLoopRun(app)
}

func TestBodyLinesCacheReusedOnScrollAndInvalidatedOnVMChange(t *testing.T) {
	app, _ := newTestApp(t)
	for i := 0; i < 40; i++ {
		app.VM.Apply(schema.AgentEvent{Type: "user_message", Text: fmt.Sprintf("user prompt %d", i)})
		app.VM.Apply(schema.AgentEvent{Type: "text_delta", Text: fmt.Sprintf("assistant reply %d\n\nparagraph two %d", i, i)})
	}
	m := newModel(app)
	m.width, m.height = 100, 30
	m.rebuildFrame()

	if !m.renderCache.bodyValid || len(m.renderCache.bodyLines) == 0 {
		t.Fatal("expected bodyLines cache to be populated")
	}
	firstPtr := &m.renderCache.bodyLines[0]

	// Pure scroll updates must reuse the cached bodyLines backing array.
	for i := 0; i < 10; i++ {
		next, _ := m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress})
		m = next.(model)
		if &m.renderCache.bodyLines[0] != firstPtr {
			t.Fatalf("scroll tick %d rebuilt bodyLines instead of reusing cache", i)
		}
	}

	// Mutating VM must invalidate and rebuild bodyLines.
	prevLen := len(m.renderCache.bodyLines)
	app.VM.Apply(schema.AgentEvent{Type: "user_message", Text: "fresh message after scroll"})
	m.rebuildFrame()
	if len(m.renderCache.bodyLines) <= prevLen {
		t.Fatalf("expected bodyLines to grow after VM mutation: %d -> %d", prevLen, len(m.renderCache.bodyLines))
	}
}

func BenchmarkScrollLargeTranscript(b *testing.B) {
	tmp := b.TempDir()
	b.Setenv("XDG_CONFIG_HOME", tmp+"/cfg")
	b.Setenv("AFFER_DATA_DIR", tmp+"/data")
	b.Setenv("HOME", tmp)
	b.Setenv("NO_COLOR", "1")
	b.Setenv("GEMINI_API_KEY", "test-gemini-key")

	app, err := NewApp(Options{DataDir: tmp + "/data"})
	if err != nil {
		b.Fatal(err)
	}
	defer app.Close()

	for i := 0; i < 100; i++ {
		app.VM.Apply(schema.AgentEvent{Type: "user_message", Text: fmt.Sprintf("question %d about the codebase", i)})
		app.VM.Apply(schema.AgentEvent{Type: "text_delta", Text: fmt.Sprintf("Here is a detailed answer for item %d.\n\n- point A\n- point B\n", i)})
	}
	m := newModel(app)
	m.width, m.height = 100, 30
	m.rebuildFrame()

	up := tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress}
	down := tea.MouseMsg{Button: tea.MouseButtonWheelDown, Action: tea.MouseActionPress}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var next tea.Model
		if i%2 == 0 {
			next, _ = m.Update(up)
		} else {
			next, _ = m.Update(down)
		}
		m = next.(model)
		_ = m.View()
	}
}
