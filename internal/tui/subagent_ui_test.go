package tui

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/affer-dev/affer/internal/runtime"
	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestGroupedAgentsTreeRendering(t *testing.T) {
	reg := NewSubagentRegistry("/repo")
	vm := NewViewModel()
	vm.Root = "/repo"
	vm.Subagents = reg
	vm.MainModel = "openai/gpt-4o"

	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID:   "sub-1",
		Kind:        "started",
		Label:       "explore",
		Description: "find where the sim starts",
		Prompt:      "Find the simulation entry point.",
		Model:       "openai/gpt-4o",
	})
	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID: "sub-1",
		Kind:      "event",
		Event:     schema.AgentEvent{Type: "tool_start", CallID: "c1", Tool: "grep", Args: map[string]any{"pattern": "main"}},
	})
	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID: "sub-1",
		Kind:      "event",
		Event:     schema.AgentEvent{Type: "round_end", Usage: &schema.Usage{Input: 12000, Output: 2000}},
	})
	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID: "sub-1",
		Kind:      "finished",
		Status:    SubagentDone,
		Summary:   "sim starts in src/main.ts",
	})

	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID:   "sub-2",
		Kind:        "started",
		Label:       "test",
		Description: "run browser tests",
		Prompt:      "Run npm run test:browser.",
		Model:       "tokenrouter/deepseek-v4.1-free",
	})
	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID: "sub-2",
		Kind:      "event",
		Event:     schema.AgentEvent{Type: "tool_start", CallID: "c2", Tool: "bash", Args: map[string]any{"command": "npm run test:browser"}},
	})

	// Apply consecutive task tool calls in main chat ViewModel.
	vm.Apply(schema.AgentEvent{
		Type:   "tool_start",
		CallID: "t1",
		Tool:   "task",
		Args:   map[string]any{"description": "find where the sim starts", "agent": "explore"},
	})
	vm.Apply(schema.AgentEvent{
		Type:   "tool_start",
		CallID: "t2",
		Tool:   "task",
		Args:   map[string]any{"description": "run browser tests", "agent": "test", "model": "tokenrouter/deepseek-v4.1-free"},
	})
	vm.Apply(schema.AgentEvent{
		Type:   "tool_result",
		CallID: "t1",
		Tool:   "task",
		Output: "sim starts in src/main.ts",
	})

	th := GetTheme("amber")
	runningOut := ansi.Strip(RenderConversation(vm, th, 100, "⠋"))
	for _, want := range []string{
		"agents",
		"1 of 2 running",
		"explore",
		"find where the sim starts",
		"done · 1 call",
		"test",
		"run browser tests",
		"[tokenrouter/deepseek-v4.1-free]",
		"bash npm run test:browser",
	} {
		if !strings.Contains(runningOut, want) {
			t.Fatalf("running agents tree missing %q:\n%s", want, runningOut)
		}
	}
	if strings.Contains(runningOut, "[openai/gpt-4o]") {
		t.Fatalf("same-as-main model should not be repeated in running tree:\n%s", runningOut)
	}
	assertNoRoundedCorners(t, "agents_tree_running", runningOut)

	// Finish second subagent and verify finished summary layout.
	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID: "sub-2",
		Kind:      "event",
		Event:     schema.AgentEvent{Type: "round_end", Usage: &schema.Usage{Input: 20000, Output: 7000}},
	})
	reg.ApplyEvent(runtime.SubagentEvent{
		SessionID: "sub-2",
		Kind:      "finished",
		Status:    SubagentDone,
		Summary:   "7 passed, 1 failed",
	})
	vm.Apply(schema.AgentEvent{
		Type:   "tool_result",
		CallID: "t2",
		Tool:   "task",
		Output: "7 passed, 1 failed",
	})

	doneOut := ansi.Strip(RenderConversation(vm, th, 100, "⠋"))
	for _, want := range []string{
		"agents",
		"2 done",
		"41k tokens",
		"ctrl+g",
		"sim starts in src/main.ts",
		"7 passed, 1 failed",
	} {
		if !strings.Contains(doneOut, want) {
			t.Fatalf("finished agents tree missing %q:\n%s", want, doneOut)
		}
	}
	assertNoRoundedCorners(t, "agents_tree_done", doneOut)
}

func TestSubagentPermissionPromptAttribution(t *testing.T) {
	th := GetTheme("amber")
	out := ansi.Strip(renderPermissionPromptForAgent("test", "bash", "rm -rf dist", 0, "", 90, 24, th))
	if !strings.Contains(out, "? test wants to run rm -rf dist") {
		t.Fatalf("expected subagent permission header, got:\n%s", out)
	}
	assertNoRoundedCorners(t, "subagent_perm_prompt", out)
}

func TestSubagentInspectorModalNavigationCancelAndToggle(t *testing.T) {
	app := &App{
		VM:        NewViewModel(),
		Subagents: NewSubagentRegistry("/repo"),
		Theme:     GetTheme("amber"),
		modelRef:  "openai/gpt-4o",
	}
	app.attachVM()

	var cancelled atomic.Bool
	app.Subagents.ApplyEvent(runtime.SubagentEvent{
		SessionID:   "sub-a",
		Kind:        "started",
		Label:       "Explore",
		Description: "Survey workspace structure",
		Prompt:      "List top-level files and folders.",
		Model:       "tokenrouter/deepseek-v4.1-free",
		Cancel:      func() { cancelled.Store(true) },
	})
	app.Subagents.ApplyEvent(runtime.SubagentEvent{
		SessionID: "sub-a",
		Kind:      "event",
		Event:     schema.AgentEvent{Type: "text_delta", Text: "Alpha transcript line from Explore."},
	})

	app.Subagents.ApplyEvent(runtime.SubagentEvent{
		SessionID:   "sub-b",
		Kind:        "started",
		Label:       "Audit",
		Description: "Check config files",
		Prompt:      "Inspect config paths.",
		Model:       "openai/gpt-4o",
	})
	app.Subagents.ApplyEvent(runtime.SubagentEvent{
		SessionID: "sub-b",
		Kind:      "event",
		Event:     schema.AgentEvent{Type: "text_delta", Text: "Beta transcript line from Audit."},
	})

	m := newModel(app)
	m.width = 100
	m.height = 30

	// Open inspector via ctrl+g.
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlG})
	m = next.(model)
	if m.modal != modalSubagents {
		t.Fatalf("expected modalSubagents after ctrl+g, got %v", m.modal)
	}

	viewA := ansi.Strip(m.View())
	for _, want := range []string{
		"You are a subagent spawned by another session.",
		"List top-level files and folders.",
		"Alpha transcript line from Explore.",
		"Subagents",
		"Explore: Survey workspace structure",
		"Audit: Check config files",
		"interrupt ctrl+d",
		"show inactive ctrl+a",
	} {
		if !strings.Contains(viewA, want) {
			t.Fatalf("inspector view A missing %q:\n%s", want, viewA)
		}
	}
	assertNoRoundedCorners(t, "subagent_inspector_a", viewA)

	// Switch to second subagent with down arrow.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(model)
	viewB := ansi.Strip(m.View())
	if !strings.Contains(viewB, "Beta transcript line from Audit.") || !strings.Contains(viewB, "Inspect config paths.") {
		t.Fatalf("expected second subagent transcript after Down, got:\n%s", viewB)
	}

	// Switch back up and cancel first subagent with ctrl+d.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = next.(model)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
	m = next.(model)
	if !cancelled.Load() {
		t.Fatal("expected ctrl+d to invoke Cancel on selected running subagent")
	}

	// Toggle show inactive with ctrl+a so cancelled subagent appears as Cancelled.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	m = next.(model)
	viewInactive := ansi.Strip(m.View())
	if !strings.Contains(viewInactive, "Cancelled") || !strings.Contains(viewInactive, "hide inactive ctrl+a") {
		t.Fatalf("expected Cancelled status and hide inactive hint after ctrl+a, got:\n%s", viewInactive)
	}

	// Press Esc to return to main chat.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)
	if m.modal != modalNone {
		t.Fatalf("expected modalNone after Esc, got %v", m.modal)
	}
}

func assertNoRoundedCorners(t *testing.T, name, s string) {
	t.Helper()
	for _, r := range []rune{'╭', '╮', '╰', '╯'} {
		if strings.ContainsRune(s, r) {
			t.Fatalf("%s contains forbidden rounded corner %q:\n%s", name, r, s)
		}
	}
}
