package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/schema"
	storepkg "github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

type captureReqProvider struct {
	mu       sync.Mutex
	requests []ai.ChatRequest
}

func (p *captureReqProvider) Name() string { return "capture" }
func (p *captureReqProvider) Close() error { return nil }
func (p *captureReqProvider) Chat(_ context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()

	ch := make(chan schema.AiEvent, 4)
	ch <- schema.AiEvent{Type: "text_delta", Text: "ok"}
	ch <- schema.AiEvent{Type: "done", StopReason: schema.StopEndTurn}
	close(ch)
	return ch, nil
}

func TestSystemPromptPrefixStableAcrossTurnsAndToolsSorted(t *testing.T) {
	dir := t.TempDir()

	// Initialize a git repo inside the workspace so git status changes between turns.
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "a.txt")
	gitRun("commit", "-m", "init")

	st, err := storepkg.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sid := "sess_cache_stability"
	if _, err := st.CreateSession(&schema.Session{
		ID:         sid,
		Title:      "cache stability test",
		ProjectDir: dir,
		Model:      "capture/model",
	}); err != nil {
		t.Fatal(err)
	}

	prov := &captureReqProvider{}
	ag := New(Options{
		Store:      st,
		Registry:   tools.NewRegistry(),
		ProjectDir: dir,
		Model:      "capture/model",
		Hooks: Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return prov, schema.ModelPrice{ContextWindow: 64000, DefaultMaxTokens: 4096}, nil
			},
		},
	})

	// Turn 1
	ch1, err := ag.RunSession(context.Background(), sid, "first turn", nil)
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	for range ch1 {
	}

	// Mutate working tree so git status changes before Turn 2, and invalidate cache.
	if err := os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	harness.InvalidateGitStatusCache(dir)

	// Turn 2
	ch2, err := ag.RunSession(context.Background(), sid, "second turn", nil)
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	for range ch2 {
	}

	prov.mu.Lock()
	reqs := append([]ai.ChatRequest(nil), prov.requests...)
	prov.mu.Unlock()

	if len(reqs) < 2 {
		t.Fatalf("expected at least 2 provider requests, got %d", len(reqs))
	}
	if reqs[0].System != reqs[1].System {
		t.Fatalf("system prompt drifted across turns despite static config:\nturn1=%q\nturn2=%q",
			reqs[0].System, reqs[1].System)
	}

	// Verify emitted tool definitions are strictly sorted by Name.
	names := make([]string, len(reqs[0].Tools))
	for i, td := range reqs[0].Tools {
		names[i] = td.Name
	}
	if !sort.StringsAreSorted(names) {
		t.Fatalf("tool definitions not deterministically sorted: %v", names)
	}
}
