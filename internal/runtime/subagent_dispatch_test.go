package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/eventbus"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/subagents"
	"github.com/affer-dev/affer/internal/tools"
)

type fakeSubagentProvider struct {
	mu           sync.Mutex
	seenTools    []string
	seenRequests int
	reply        string
}

func (p *fakeSubagentProvider) Close() error { return nil }

func (p *fakeSubagentProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	p.mu.Lock()
	p.seenRequests++
	p.seenTools = make([]string, 0, len(req.Tools))
	for _, td := range req.Tools {
		p.seenTools = append(p.seenTools, td.Name)
	}
	reply := p.reply
	if reply == "" {
		reply = "subagent ok"
	}
	p.mu.Unlock()

	ch := make(chan schema.AiEvent, 4)
	go func() {
		defer close(ch)
		select {
		case <-ctx.Done():
			ch <- schema.AiEvent{Type: "error", Message: ctx.Err().Error()}
			return
		default:
		}
		ch <- schema.AiEvent{Type: "text_delta", Text: reply}
		ch <- schema.AiEvent{Type: "usage", Usage: &schema.Usage{Input: 100, Output: 25}}
		ch <- schema.AiEvent{Type: "end", StopReason: schema.StopEndTurn}
	}()
	return ch, nil
}

func TestDynamicSubagentDispatch(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var mu sync.Mutex
	resolvedModels := []string{}
	providers := map[string]*fakeSubagentProvider{
		"default/model":                  {reply: "from default"},
		"tokenrouter/deepseek-v4.1-free": {reply: "from deepseek"},
		"profile/model":                  {reply: "from profile"},
	}

	resolver := func(modelRef string) (ai.Provider, schema.ModelPrice, error) {
		mu.Lock()
		resolvedModels = append(resolvedModels, modelRef)
		mu.Unlock()
		if prov, ok := providers[modelRef]; ok {
			return prov, schema.ModelPrice{ContextWindow: 64000, DefaultMaxTokens: 4096}, nil
		}
		return nil, schema.ModelPrice{}, errors.New("provider not configured")
	}

	var eventsMu sync.Mutex
	var events []SubagentEvent

	cfg := &config.Config{}
	perm := BuildPermissionEngine(cfg, dir, permissions.ModeDefault, true, nil, nil, nil)
	reg := tools.NewRegistry()

	taskFn := MakeTaskFnWithContext(TaskOptions{
		Root:        dir,
		ActiveModel: func() string { return "default/model" },
		Originator:  "test",
		Store:       st,
		Bus:         eventbus.NewBus(),
		Perm:        perm,
		Registry:    reg,
		Resolver:    resolver,
		Config:      cfg,
		OnSubagentEvent: func(ev SubagentEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		},
	})

	t.Run("custom model and full active toolset minus task", func(t *testing.T) {
		out, err := taskFn(context.Background(), "", "", tools.TaskRequest{
			Description: "check shader precision",
			Prompt:      "Inspect shaders and edit if needed.",
			Model:       "tokenrouter/deepseek-v4.1-free",
		})
		if err != nil {
			t.Fatalf("taskFn custom model: %v", err)
		}
		if out != "from deepseek" {
			t.Fatalf("got %q, want %q", out, "from deepseek")
		}
		prov := providers["tokenrouter/deepseek-v4.1-free"]
		prov.mu.Lock()
		toolMap := map[string]bool{}
		for _, name := range prov.seenTools {
			toolMap[name] = true
		}
		prov.mu.Unlock()
		if toolMap["task"] {
			t.Fatal("subagent must never receive nested task tool")
		}
		for _, want := range []string{"read", "edit", "patch", "bash"} {
			if !toolMap[want] {
				t.Fatalf("dynamic subagent missing expected active tool %q (got %v)", want, prov.seenTools)
			}
		}
	})

	t.Run("default model fallback when model omitted", func(t *testing.T) {
		out, err := taskFn(context.Background(), "", "", tools.TaskRequest{
			Description: "default model check",
			Prompt:      "Summarize repo.",
		})
		if err != nil {
			t.Fatalf("taskFn default model: %v", err)
		}
		if out != "from default" {
			t.Fatalf("got %q, want %q", out, "from default")
		}
	})

	t.Run("invalid model returns clear actionable error", func(t *testing.T) {
		_, err := taskFn(context.Background(), "", "", tools.TaskRequest{
			Description: "bad model",
			Prompt:      "Do work.",
			Model:       "unknown/nope",
		})
		if err == nil || !strings.Contains(err.Error(), `subagent model "unknown/nope" unavailable`) {
			t.Fatalf("expected clear unavailable model error, got: %v", err)
		}
	})

	t.Run("custom .affer/agents profile backwards compatibility", func(t *testing.T) {
		agentsDir := filepath.Join(dir, ".affer", "agents")
		if err := os.MkdirAll(agentsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		err := subagents.Save(agentsDir, subagents.Definition{
			Name:        "readonly-auditor",
			Description: "Custom read-only auditor",
			Tools:       []string{"read", "grep", "task"}, // task must still be stripped
			Model:       "profile/model",
			System:      "Audit carefully.",
		})
		if err != nil {
			t.Fatalf("subagents.Save: %v", err)
		}
		out, err := taskFn(context.Background(), "", "", tools.TaskRequest{
			Description: "audit config",
			Prompt:      "Audit config files.",
			Agent:       "readonly-auditor",
		})
		if err != nil {
			t.Fatalf("taskFn custom profile: %v", err)
		}
		if out != "from profile" {
			t.Fatalf("got %q, want %q", out, "from profile")
		}
		prov := providers["profile/model"]
		prov.mu.Lock()
		seen := append([]string(nil), prov.seenTools...)
		prov.mu.Unlock()
		toolMap := map[string]bool{}
		for _, name := range seen {
			toolMap[name] = true
		}
		if toolMap["task"] || toolMap["bash"] || toolMap["edit"] {
			t.Fatalf("custom profile tools not enforced: got %v", seen)
		}
		if !toolMap["read"] || !toolMap["grep"] {
			t.Fatalf("custom profile missing allowed tools: got %v", seen)
		}
	})

	t.Run("OnSubagentEvent emits started, event, and finished lifecycle", func(t *testing.T) {
		eventsMu.Lock()
		defer eventsMu.Unlock()
		var sawStarted, sawEvent, sawFinished bool
		for _, ev := range events {
			switch ev.Kind {
			case "started":
				sawStarted = true
			case "event":
				sawEvent = true
			case "finished":
				if ev.Status == "done" {
					sawFinished = true
				}
			}
		}
		if !sawStarted || !sawEvent || !sawFinished {
			t.Fatalf("incomplete subagent lifecycle: started=%v event=%v finished=%v", sawStarted, sawEvent, sawFinished)
		}
	})
}
