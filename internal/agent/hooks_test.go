package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

func TestAgentZeroHooksNilSafeDefaults(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.CreateSession(&schema.Session{ID: "s-nil", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1}); err != nil {
		t.Fatal(err)
	}

	// Zero Hooks{} must emit a clean error on RunSession without panicking.
	agNil := New(Options{Model: "test/m", ProjectDir: dir, Store: st, Perm: &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModeDefault, Root: dir}}})
	agNil.touchFile("s-nil", "foo.go")
	if got := agNil.subtreeContext("s-nil", nil, nil, 1000); got != "" {
		t.Fatalf("expected empty subtree context without SubtreeLoader, got %q", got)
	}
	ch, err := agNil.RunSession(context.Background(), "s-nil", "hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	evs := drain(t, ch)
	done := findEvent(evs, "complete")
	if done == nil || done.Reason != schema.CompleteError || !strings.Contains(done.Message, "ResolveProvider") {
		t.Fatalf("expected clean error completion for zero Hooks{}, got %+v", done)
	}

	// Only ResolveProvider set: all other nil hooks (MemoryLoader, SubtreeLoader,
	// CompactSummarizer, HarnessLoader, Ask, AskPermission, Diagnostics, Task*,
	// OnBeforeFileWrite, OnFileWrite) remain safe no-ops/fallbacks.
	fp := &fakeProvider{scripts: [][]schema.AiEvent{
		{
			{Type: "tool_call", CallID: "c1", Tool: "read", Args: map[string]any{"path": "missing.txt"}},
			{Type: "end", StopReason: schema.StopToolUse},
		},
		textScript("ok without extra hooks"),
	}}
	agMin := New(Options{
		Model:       "test/m",
		ProjectDir:  dir,
		Store:       st,
		AutoCompact: true,
		Hooks: Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return fp, fakePrice(), nil
			},
		},
	})
	ch2, err := agMin.RunSession(context.Background(), "s-nil", "hi", nil)
	if err != nil {
		t.Fatal(err)
	}
	evs2 := drain(t, ch2)
	if done2 := findEvent(evs2, "complete"); done2 == nil || done2.Reason != schema.CompleteDone {
		t.Fatalf("expected CompleteDone with minimal Hooks{}, got %+v", done2)
	}
}
