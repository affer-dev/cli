package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/skills"
	"github.com/affer-dev/affer/internal/store"
)

func TestRunSessionDoesNotBlockOnSlowTitleGeneration(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	sess := &schema.Session{ID: "sess-title-test", ProjectDir: t.TempDir(), TimeCreated: 1, TimeUpdated: 1}
	if _, err := st.CreateSession(sess); err != nil {
		t.Fatalf("create session: %v", err)
	}

	primary := &fakeProvider{
		scripts: [][]schema.AiEvent{{
			{Type: "text", Text: "hello"},
			{Type: "end", StopReason: schema.StopEndTurn},
		}},
	}
	slowTitle := &fakeProvider{
		chatDelay: 500 * time.Millisecond,
		scripts: [][]schema.AiEvent{{
			{Type: "text_delta", Text: "Async Generated Title"},
			{Type: "end", StopReason: schema.StopEndTurn},
		}},
	}

	ag := New(Options{
		Model:      "mock/primary",
		TitleModel: "mock/title",
		ProjectDir: t.TempDir(),
		Store:      st,
		Hooks: Hooks{
			ResolveProvider: func(ref string) (ai.Provider, schema.ModelPrice, error) {
				if ref == "mock/title" {
					return slowTitle, fakePrice(), nil
				}
				return primary, fakePrice(), nil
			},
		},
	})
	defer ag.Close()

	start := time.Now()
	ch, err := ag.RunSession(context.Background(), sess.ID, "say hello", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	for range ch {
	}
	elapsed := time.Since(start)
	if elapsed >= 350*time.Millisecond {
		t.Fatalf("RunSession blocked on slow title generation: elapsed=%v, want <350ms", elapsed)
	}

	// Background title generation should still finish and persist the title.
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := ag.WaitBackground(waitCtx); err != nil {
		t.Fatalf("WaitBackground: %v", err)
	}
	got, err := st.GetSession(sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.Title != "Async Generated Title" {
		t.Fatalf("session title = %q, want %q", got.Title, "Async Generated Title")
	}
}

type blockingTitleProvider struct {
	started  chan struct{}
	canceled atomic.Bool
}

func (p *blockingTitleProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	select {
	case <-p.started:
	default:
		close(p.started)
	}
	<-ctx.Done()
	p.canceled.Store(true)
	ch := make(chan schema.AiEvent)
	close(ch)
	return ch, ctx.Err()
}

func (p *blockingTitleProvider) Close() error { return nil }

func TestAgentCloseCancelsInFlightTitleGeneration(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	sess := &schema.Session{ID: "sess-title-test", ProjectDir: t.TempDir(), TimeCreated: 1, TimeUpdated: 1}
	if _, err := st.CreateSession(sess); err != nil {
		t.Fatalf("create session: %v", err)
	}

	primary := &fakeProvider{
		scripts: [][]schema.AiEvent{{
			{Type: "text", Text: "done"},
			{Type: "end", StopReason: schema.StopEndTurn},
		}},
	}
	titleProv := &blockingTitleProvider{started: make(chan struct{})}

	ag := New(Options{
		Model:      "mock/primary",
		TitleModel: "mock/title",
		ProjectDir: t.TempDir(),
		Store:      st,
		Hooks: Hooks{
			ResolveProvider: func(ref string) (ai.Provider, schema.ModelPrice, error) {
				if ref == "mock/title" {
					return titleProv, fakePrice(), nil
				}
				return primary, fakePrice(), nil
			},
		},
	})

	ch, err := ag.RunSession(context.Background(), sess.ID, "quick turn", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	for range ch {
	}

	select {
	case <-titleProv.started:
	case <-time.After(time.Second):
		t.Fatal("title provider never started")
	}

	closeDone := make(chan struct{})
	go func() {
		ag.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("Agent.Close timed out waiting for in-flight title goroutine")
	}
	if !titleProv.canceled.Load() {
		t.Fatal("expected Agent.Close to cancel in-flight title generation context")
	}
}

func TestSkillIndexPrecedence(t *testing.T) {
	list := []skills.Skill{
		{ID: "deploy", Name: "deploy", Description: "builtin deploy", Source: "builtin"},
		{ID: "deploy", Name: "deploy", Description: "project deploy", Source: "project"},
		{ID: "secret", Name: "secret", Description: "builtin secret", Source: "builtin"},
		{ID: "secret", Name: "secret", Description: "disabled user secret", Source: "user", DisableModelInvocation: true},
		{ID: "lint", Name: "lint", Description: "user lint", Source: "user"},
	}
	got := skillIndex(list)
	if !strings.Contains(got, "- deploy: project deploy") {
		t.Fatalf("expected project override for deploy:\n%s", got)
	}
	if strings.Contains(got, "builtin deploy") {
		t.Fatalf("lower-precedence deploy leaked:\n%s", got)
	}
	if strings.Contains(got, "secret") {
		t.Fatalf("disabled skill leaked:\n%s", got)
	}
	if !strings.Contains(got, "- lint: user lint") {
		t.Fatalf("expected user lint:\n%s", got)
	}
}

func BenchmarkSkillIndex(b *testing.B) {
	list := make([]skills.Skill, 0, 200)
	for i := 0; i < 200; i++ {
		src := "builtin"
		if i%3 == 0 {
			src = "user"
		} else if i%5 == 0 {
			src = "project"
		}
		list = append(list, skills.Skill{
			ID:          fmt.Sprintf("skill-%03d", i),
			Name:        fmt.Sprintf("skill-%03d", i),
			Description: fmt.Sprintf("Skill description number %d for benchmarking", i),
			Source:      src,
		})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if out := skillIndex(list); out == "" {
			b.Fatal("empty skill index")
		}
	}
}
