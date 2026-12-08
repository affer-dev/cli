package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
)

// sessionScriptProvider routes scripted AI rounds per session (identified by
// the initial user prompt text) so two concurrent RunSession calls on the same
// Agent execute independent deterministic scripts without racing.
type sessionScriptProvider struct {
	mu      sync.Mutex
	scripts map[string][][]schema.AiEvent
	idx     map[string]int
}

func (p *sessionScriptProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	key := ""
	for _, m := range req.Messages {
		if m.Role == schema.RoleUser {
			for _, pt := range m.Parts {
				if pt.Type == schema.PartText && pt.Text != "" {
					key = pt.Text
					break
				}
			}
			if key != "" {
				break
			}
		}
	}
	p.mu.Lock()
	i := p.idx[key]
	p.idx[key] = i + 1
	var evs []schema.AiEvent
	if sc := p.scripts[key]; i < len(sc) {
		evs = sc[i]
	} else {
		evs = []schema.AiEvent{{Type: "text_delta", Text: "done"}, {Type: "end", StopReason: schema.StopEndTurn}}
	}
	p.mu.Unlock()

	ch := make(chan schema.AiEvent, len(evs)+1)
	go func() {
		defer close(ch)
		for _, e := range evs {
			select {
			case <-ctx.Done():
				return
			case ch <- e:
			}
		}
	}()
	return ch, nil
}

func (p *sessionScriptProvider) Close() error { return nil }

// TestRoundDeniedIsolatedAcrossConcurrentSessions proves that a permission
// denial in one session running on a shared Agent never leaks to or races with
// another concurrent session running allowed/approved tools on the same Agent.
func TestRoundDeniedIsolatedAcrossConcurrentSessions(t *testing.T) {
	env, root := newEnv(t)
	readFile := filepath.Join(root, "hello.txt")
	if err := os.WriteFile(readFile, []byte("hello from disk\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile := filepath.Join(root, "allowed_out.txt")

	denyDone := make(chan struct{})
	var denyOnce sync.Once

	sp := &sessionScriptProvider{
		scripts: map[string][][]schema.AiEvent{
			"deny-session": {
				{
					{Type: "tool_call", CallID: "d1", Tool: "bash", Args: map[string]any{"command": "echo forbidden"}},
					{Type: "end", StopReason: schema.StopToolUse},
				},
			},
			"allow-session": {
				{
					// Both a statically allowed read and an interactively approved write.
					{Type: "tool_call", CallID: "a1", Tool: "read", Args: map[string]any{"path": readFile}},
					{Type: "tool_call", CallID: "a2", Tool: "write", Args: map[string]any{"path": writeFile, "content": "ok"}},
					{Type: "end", StopReason: schema.StopToolUse},
				},
				{
					{Type: "text_delta", Text: "all allowed tools succeeded"},
					{Type: "end", StopReason: schema.StopEndTurn},
				},
			},
		},
		idx: map[string]int{},
	}

	perm := &permissions.Engine{Cfg: permissions.Config{
		Root: root,
		Mode: permissions.ModeDefault,
		Rules: permissions.Rules{
			Allow: []string{"Read"},
		},
	}}

	ag := New(Options{
		Model:      "mock/m1",
		ProjectDir: root,
		Store:      env.st,
		Registry:   env.ag.opts.Registry,
		Perm:       perm,
		Hooks: Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return sp, schema.ModelPrice{ContextWindow: 200000, DefaultMaxTokens: 4096}, nil
			},
			AskPermission: func(call permissions.ToolCall, preview string) (permissions.Tier, error) {
				if call.Tool == "bash" {
					denyOnce.Do(func() { close(denyDone) })
					return permissions.TierDeny, nil
				}
				// Ensure the denial in deny-session has already been recorded
				// before allow-session's interactive prompt completes.
				<-denyDone
				return permissions.TierAllowOnce, nil
			},
		},
	})

	// Pre-create both sessions in the store.
	if _, err := env.st.CreateSession(&schema.Session{ID: "s-deny", ProjectDir: root, TimeCreated: 1, TimeUpdated: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.CreateSession(&schema.Session{ID: "s-allow", ProjectDir: root, TimeCreated: 1, TimeUpdated: 1}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	chDeny, err := ag.RunSession(ctx, "s-deny", "deny-session", nil)
	if err != nil {
		t.Fatalf("RunSession s-deny: %v", err)
	}
	// Wait until deny-session has definitely hit its permission denial so that
	// any leaked Agent-level roundDenied state would poison allow-session.
	<-denyDone

	chAllow, err := ag.RunSession(ctx, "s-allow", "allow-session", nil)
	if err != nil {
		t.Fatalf("RunSession s-allow: %v", err)
	}

	var (
		evsDeny, evsAllow []schema.AgentEvent
		wg                sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		evsDeny = drain(t, chDeny)
	}()
	go func() {
		defer wg.Done()
		evsAllow = drain(t, chAllow)
	}()
	wg.Wait()

	// s-deny must terminate with permission_denied.
	doneDeny := findEvent(evsDeny, "complete")
	if doneDeny == nil || doneDeny.Reason != schema.CompletePermissionDenied {
		t.Fatalf("s-deny expected permission_denied, got %+v", doneDeny)
	}

	// s-allow must NOT see any permission denial and must execute both tools.
	for _, e := range evsAllow {
		if e.Type == "tool_result" && (e.IsError || strings.Contains(e.Output, "[permission denied]")) {
			t.Fatalf("s-allow leaked denial from s-deny: %+v", e)
		}
	}
	doneAllow := findEvent(evsAllow, "complete")
	if doneAllow == nil || doneAllow.Reason != schema.CompleteDone {
		t.Fatalf("s-allow expected complete/done, got %+v", doneAllow)
	}
	data, err := os.ReadFile(writeFile)
	if err != nil || string(data) != "ok" {
		t.Fatalf("s-allow write tool did not execute: data=%q err=%v", string(data), err)
	}
}
