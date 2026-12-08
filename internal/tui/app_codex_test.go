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
		app.VM.Apply(ev)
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
