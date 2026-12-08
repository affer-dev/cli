package tui

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/permissions"
	tea "github.com/charmbracelet/bubbletea"
)

// newPromptTestModel creates a minimal model with an active run so uiRequestMsg
// prompts surface without needing a full App or provider setup.
func newPromptTestModel(t *testing.T) (*App, model) {
	t.Helper()
	app := &App{
		Cfg:      &config.Config{},
		VM:       NewViewModel(),
		Theme:    GetTheme(""),
		reqCh:    make(chan uiRequest, 8),
		closedCh: make(chan struct{}),
		running:  true,
	}
	t.Cleanup(func() { app.Close() })
	return app, newModel(app)
}

// TestWaitRequestSingleListenerNoGoroutineLeak verifies that answering a
// sequence of permission prompts never spawns duplicate waitRequest listeners
// or leaks goroutines blocked on reqCh.
func TestWaitRequestSingleListenerNoGoroutineLeak(t *testing.T) {
	app, m := newPromptTestModel(t)

	msgCh := make(chan tea.Msg, 16)
	var activeListeners atomic.Int64
	var maxListeners atomic.Int64
	var wg sync.WaitGroup

	spawnCmd := func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		wg.Add(1)
		cur := activeListeners.Add(1)
		for {
			prev := maxListeners.Load()
			if cur <= prev || maxListeners.CompareAndSwap(prev, cur) {
				break
			}
		}
		go func() {
			defer wg.Done()
			defer activeListeners.Add(-1)
			if msg := cmd(); msg != nil {
				msgCh <- msg
			}
		}()
	}

	// Simulate Init() arming the single initial waitRequest listener.
	spawnCmd(waitRequest(app.reqCh, app.closedCh))

	const rounds = 10
	for i := 0; i < rounds; i++ {
		replyCh := make(chan uiReply, 1)
		app.reqCh <- uiRequest{
			kind:    "permission",
			call:    permissions.ToolCall{Tool: "bash", Args: map[string]any{"command": fmt.Sprintf("echo %d", i)}},
			preview: fmt.Sprintf("echo %d", i),
			reply:   replyCh,
		}

		var msg tea.Msg
		select {
		case msg = <-msgCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: timed out waiting for uiRequestMsg", i)
		}

		next, cmd := m.Update(msg)
		m = next.(model)
		if cmd != nil {
			t.Fatalf("round %d: Update(uiRequestMsg) returned non-nil cmd; expected listener to stay paused while prompt is active", i)
		}
		if m.req == nil {
			t.Fatalf("round %d: expected active prompt m.req != nil", i)
		}
		if m.reqWaiting {
			t.Fatalf("round %d: expected reqWaiting=false while prompt is active", i)
		}

		// Answer the prompt and re-arm the single listener.
		next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
		m = next.(model)
		if cmd == nil {
			t.Fatalf("round %d: answering prompt did not re-arm waitRequest", i)
		}
		if !m.reqWaiting {
			t.Fatalf("round %d: expected reqWaiting=true after answering prompt", i)
		}

		select {
		case rep := <-replyCh:
			if rep.tier != permissions.TierAllowOnce {
				t.Fatalf("round %d: reply tier = %v, want TierAllowOnce", i, rep.tier)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: timed out waiting for permission reply", i)
		}

		spawnCmd(cmd)
	}

	if got := maxListeners.Load(); got != 1 {
		t.Fatalf("max concurrent waitRequest listeners = %d, want 1", got)
	}

	// Closing the app unblocks the single active listener cleanly with 0 leaks.
	app.Close()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for waitRequest listener to exit; active=%d", activeListeners.Load())
	}
	if got := activeListeners.Load(); got != 0 {
		t.Fatalf("leaked waitRequest listeners after Close = %d, want 0", got)
	}
}

// TestWaitRequestQueuedPromptDoesNotClobberActive verifies that a second
// request queued on reqCh stays buffered while an earlier prompt is unanswered
// and is delivered cleanly once the first prompt is answered.
func TestWaitRequestQueuedPromptDoesNotClobberActive(t *testing.T) {
	app, m := newPromptTestModel(t)

	reply1 := make(chan uiReply, 1)
	reply2 := make(chan uiReply, 1)
	app.reqCh <- uiRequest{
		kind:    "permission",
		call:    permissions.ToolCall{Tool: "bash", Args: map[string]any{"command": "cmd-1"}},
		preview: "cmd-1",
		reply:   reply1,
	}
	app.reqCh <- uiRequest{
		kind:    "permission",
		call:    permissions.ToolCall{Tool: "write", Args: map[string]any{"path": "file-2.go"}},
		preview: "file-2.go",
		reply:   reply2,
	}

	// Initial listener reads only the first request.
	msg1 := waitRequest(app.reqCh, app.closedCh)()
	next, cmd := m.Update(msg1)
	m = next.(model)

	if cmd != nil {
		t.Fatal("Update(uiRequestMsg) must not re-arm waitRequest while prompt 1 is active")
	}
	if m.req == nil || m.req.req.preview != "cmd-1" {
		t.Fatalf("active prompt = %+v, want cmd-1", m.req)
	}
	if m.frame == nil || m.frame.Stamp.req != m.req {
		t.Fatal("FrameSnapshot did not capture active prompt 1")
	}
	if got := len(app.reqCh); got != 1 {
		t.Fatalf("queued requests remaining in reqCh = %d, want 1", got)
	}

	// Answer prompt 1 with 'y'; this should reply to prompt 1 and return the
	// re-armed waitRequest cmd that picks up prompt 2.
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	m = next.(model)
	if m.req != nil {
		t.Fatalf("expected m.req == nil after answering prompt 1, got %+v", m.req)
	}
	if rep := <-reply1; rep.tier != permissions.TierAllowOnce {
		t.Fatalf("prompt 1 reply = %+v, want TierAllowOnce", rep)
	}
	if cmd == nil {
		t.Fatal("expected re-armed waitRequest cmd after answering prompt 1")
	}

	// Deliver prompt 2 via the re-armed cmd.
	msg2 := cmd()
	next, cmd = m.Update(msg2)
	m = next.(model)
	if cmd != nil {
		t.Fatal("Update(uiRequestMsg) must not re-arm waitRequest while prompt 2 is active")
	}
	if m.req == nil || m.req.req.preview != "file-2.go" {
		t.Fatalf("active prompt = %+v, want file-2.go", m.req)
	}
	if m.frame == nil || m.frame.Stamp.req != m.req {
		t.Fatal("FrameSnapshot did not capture active prompt 2")
	}
	if got := len(app.reqCh); got != 0 {
		t.Fatalf("queued requests remaining in reqCh = %d, want 0", got)
	}

	// Answer prompt 2 with 'n'.
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	m = next.(model)
	if rep := <-reply2; rep.tier != permissions.TierDeny {
		t.Fatalf("prompt 2 reply = %+v, want TierDeny", rep)
	}
	if cmd == nil || !m.reqWaiting {
		t.Fatal("expected single listener re-armed after answering prompt 2")
	}
}

// TestAgentDoneRearmsWaitRequestWhenOrphanedPromptDropped verifies that if an
// aborted run ends while a prompt is on screen, agentDoneMsg dismisses the
// orphaned prompt and re-arms the single waitRequest listener without spawning
// duplicates on subsequent idle agentDoneMsg events.
func TestAgentDoneRearmsWaitRequestWhenOrphanedPromptDropped(t *testing.T) {
	app, m := newPromptTestModel(t)

	replyCh := make(chan uiReply, 1)
	app.reqCh <- uiRequest{
		kind:    "permission",
		call:    permissions.ToolCall{Tool: "bash", Args: map[string]any{"command": "orphaned"}},
		preview: "orphaned",
		reply:   replyCh,
	}

	msg := waitRequest(app.reqCh, app.closedCh)()
	next, cmd := m.Update(msg)
	m = next.(model)
	if cmd != nil || m.req == nil || m.reqWaiting {
		t.Fatalf("unexpected state after surfacing prompt: cmd=%v req=%v reqWaiting=%v", cmd != nil, m.req != nil, m.reqWaiting)
	}

	// Run aborts while prompt is still unanswered.
	next, cmd = m.Update(agentDoneMsg{})
	m = next.(model)
	if m.req != nil {
		t.Fatal("expected agentDoneMsg to clear orphaned m.req")
	}
	if cmd == nil || !m.reqWaiting {
		t.Fatal("expected agentDoneMsg to re-arm waitRequest after dropping orphaned prompt")
	}
	select {
	case rep := <-replyCh:
		if rep.tier != permissions.TierDeny {
			t.Fatalf("orphaned prompt reply = %+v, want TierDeny", rep)
		}
	default:
		t.Fatal("expected agentDoneMsg to dismiss orphaned prompt reply channel")
	}

	// A subsequent agentDoneMsg when no prompt is active must NOT spawn a second listener.
	next, cmd = m.Update(agentDoneMsg{})
	m = next.(model)
	if cmd != nil {
		t.Fatal("agentDoneMsg with no active prompt must not spawn a duplicate waitRequest")
	}
}
