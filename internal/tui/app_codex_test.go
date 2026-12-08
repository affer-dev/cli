package tui

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/agent"
	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
	tea "github.com/charmbracelet/bubbletea"
)

type fakeTUIProvider struct {
	replies []string
	idx     int
}

func (f *fakeTUIProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	ch := make(chan schema.AiEvent, 4)
	reply := "done"
	if f.idx < len(f.replies) {
		reply = f.replies[f.idx]
	}
	f.idx++
	ch <- schema.AiEvent{Type: "text_delta", Text: reply}
	ch <- schema.AiEvent{Type: "end", StopReason: schema.StopEndTurn}
	close(ch)
	return ch, nil
}

func (f *fakeTUIProvider) Close() error { return nil }

func TestTUISlashCodexCommandsAndQueueDraining(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sid := store.NewUUIDv7()
	if _, err := st.CreateSession(&schema.Session{
		ID: sid, Title: "TUI Codex", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1,
	}); err != nil {
		t.Fatal(err)
	}

	fp := &fakeTUIProvider{replies: []string{"first reply", "queued reply"}}
	ag := agent.New(agent.Options{
		Model:      "test/m",
		ProjectDir: dir,
		Store:      st,
		Registry:   tools.NewRegistry(),
		Perm:       &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModeBypass}},
		Hooks: agent.Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return fp, schema.ModelPrice{ContextWindow: 100000, DefaultMaxTokens: 1024}, nil
			},
		},
	})

	app := &App{
		Cfg:       &config.Config{},
		Store:     st,
		Agent:     ag,
		VM:        NewViewModel(),
		sessionID: sid,
		Root:      dir,
		dataDir:   dir,
		modelRef:  "test/m",
		catalog:   map[string]schema.ModelPrice{},
	}

	// /pin, /queue <prompt>, /queue list
	Dispatch(ParseInput("/pin"), app)
	sess, _ := st.GetSession(sid)
	if !sess.IsPinned {
		t.Fatalf("expected /pin to pin active session")
	}

	Dispatch(ParseInput("/queue run follow up"), app)
	if !strings.Contains(app.VM.Notice, "queued prompt") {
		t.Fatalf("expected queued prompt notice, got %q", app.VM.Notice)
	}

	// Submitting primary prompt drains the queued prompt sequentially inside SubmitPrompt.
	ch, ok := app.SubmitPrompt("primary question")
	if !ok {
		t.Fatalf("SubmitPrompt failed")
	}
	for ev := range ch {
		if strings.Contains(ev.Message, "running queued prompt") {
			t.Fatalf("unexpected running queued prompt notice: %+v", ev)
		}
		app.VM.Apply(ev)
	}
	userFollowUps := 0
	for _, mv := range app.VM.Messages {
		if strings.Contains(mv.Text, "queued prompt") || strings.Contains(mv.Text, "running queued prompt") {
			t.Fatalf("expected queued prompt notice removed after sending, got %+v", mv)
		}
		if mv.Role == schema.RoleUser && mv.Text == "run follow up" {
			userFollowUps++
		}
	}
	if userFollowUps != 1 {
		t.Fatalf("expected follow-up user message once, got %d", userFollowUps)
	}

	turns, err := st.ListTurns(sid, 10, 0)
	if err != nil || turns.Total != 2 {
		t.Fatalf("expected 2 projected turns (primary + drained queued), got %+v err=%v", turns, err)
	}
	q, err := st.ListQueue(sid, "done")
	if err != nil || len(q) != 1 || q[0].Prompt != "run follow up" {
		t.Fatalf("expected queued item marked done, got %+v err=%v", q, err)
	}

	Dispatch(ParseInput("/turns"), app)
	if !strings.Contains(app.VM.Notice, "turns (2 total)") {
		t.Fatalf("expected /turns summary notice, got %q", app.VM.Notice)
	}

	// /archive & /unarchive
	Dispatch(ParseInput("/archive"), app)
	archivedSess, _ := st.GetSession(sid)
	if !archivedSess.Archived {
		t.Fatalf("expected /archive to archive %s", sid)
	}
	Dispatch(ParseInput("/unarchive "+sid), app)
	restoredSess, _ := st.GetSession(sid)
	if restoredSess.Archived {
		t.Fatalf("expected /unarchive to restore %s", sid)
	}
}

func TestQueuedPromptNoticeRemovedWhenSent(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sid := store.NewUUIDv7()
	if _, err := st.CreateSession(&schema.Session{
		ID: sid, Title: "Queued UI", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1,
	}); err != nil {
		t.Fatal(err)
	}

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	provider := &blockingTUIProvider{
		onCall: func(call int) {
			if call == 0 {
				close(firstStarted)
				<-releaseFirst
			}
		},
		replies: []string{"reply 1", "reply 2", "reply 3"},
	}
	ag := agent.New(agent.Options{
		Model:      "test/m",
		ProjectDir: dir,
		Store:      st,
		Registry:   tools.NewRegistry(),
		Perm:       &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModeBypass}},
		Hooks: agent.Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return provider, schema.ModelPrice{ContextWindow: 100000, DefaultMaxTokens: 1024}, nil
			},
		},
	})

	app := &App{
		Cfg:       &config.Config{},
		Store:     st,
		Agent:     ag,
		VM:        NewViewModel(),
		Theme:     NewTheme(builtinPalettes["affer"], true),
		sessionID: sid,
		Root:      dir,
		dataDir:   dir,
		modelRef:  "test/m",
		catalog:   map[string]schema.ModelPrice{},
	}
	m := newModel(app)
	m.width = 100
	m.height = 40

	// Start initial prompt.
	m.setInput("first prompt", len([]rune("first prompt")))
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if m.evCh == nil {
		t.Fatal("expected initial run to start")
	}
	<-firstStarted

	// Queue two prompts while running.
	for _, q := range []string{"why are not generating anything bro", "second queued follow up"} {
		m.setInput(q, len([]rune(q)))
		next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		m = next.(model)
	}
	if app.QueuedCount() != 2 {
		t.Fatalf("expected 2 queued items, got %d", app.QueuedCount())
	}
	if v := m.View(); !strings.Contains(v, "queued prompt why are not generating anything bro (1 pending)") ||
		!strings.Contains(v, "queued prompt second queued follow up (2 pending)") {
		t.Fatalf("expected queued notices while waiting:\n%s", v)
	}

	// Unblock first run and pump every event through Bubble Tea Update.
	close(releaseFirst)
	seenFirstSent := false
	for ev := range m.evCh {
		if strings.Contains(ev.Message, "running queued prompt") {
			t.Fatalf("unexpected running queued prompt notice: %+v", ev)
		}
		next, _ = m.Update(agentEventMsg(ev))
		m = next.(model)
		// Render each frame so RenderCache stays exercised across deletion.
		v := m.View()
		if ev.Type == "queued_sent" && ev.Text == "why are not generating anything bro" {
			seenFirstSent = true
			if strings.Contains(v, "queued prompt why are not generating anything bro") {
				t.Fatalf("expected first queued notice deleted once sent:\n%s", v)
			}
			if !strings.Contains(v, "queued prompt second queued follow up (2 pending)") {
				t.Fatalf("expected second queued notice to remain until sent:\n%s", v)
			}
		}
	}
	if !seenFirstSent {
		t.Fatal("expected queued_sent event for first queued prompt")
	}

	finalView := m.View()
	if strings.Contains(finalView, "queued prompt") || strings.Contains(finalView, "running queued prompt") {
		t.Fatalf("expected all queued notices deleted after sending:\n%s", finalView)
	}
	for _, want := range []string{"why are not generating anything bro", "second queued follow up"} {
		if c := strings.Count(finalView, want); c != 1 {
			t.Fatalf("expected %q to appear exactly once in final view, got %d:\n%s", want, c, finalView)
		}
	}
}

type blockingTUIProvider struct {
	onCall  func(call int)
	replies []string
	idx     int
}

func (b *blockingTUIProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	call := b.idx
	b.idx++
	if b.onCall != nil {
		b.onCall(call)
	}
	ch := make(chan schema.AiEvent, 4)
	reply := "done"
	if call < len(b.replies) {
		reply = b.replies[call]
	}
	ch <- schema.AiEvent{Type: "text_delta", Text: reply}
	ch <- schema.AiEvent{Type: "end", StopReason: schema.StopEndTurn}
	close(ch)
	return ch, nil
}

func (b *blockingTUIProvider) Close() error { return nil }
