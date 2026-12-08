package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/skills"
)

func TestSkillCatalogAndGuidanceReachProvider(t *testing.T) {
	env, _ := newEnv(t)
	list := skills.Builtin()
	sk, ok := skills.Find(list, "frontend-design-skill")
	if !ok {
		t.Fatal("built-in design skill missing")
	}
	env.ag.SetSkills(list)
	capture := &capturingProvider{scripts: [][]schema.AiEvent{
		{
			{Type: "tool_call", CallID: "design", Tool: "skill", Args: map[string]any{"name": sk.Name}},
			{Type: "end", StopReason: schema.StopToolUse},
		},
		textScript("Design plan ready."),
	}}
	env.ag.opts.Hooks.ResolveProvider = resolver(capture)
	ch, err := env.ag.RunSession(context.Background(), "s1", "Build a frontend for a ceramics studio", nil)
	if err != nil {
		t.Fatal(err)
	}
	events := drain(t, ch)
	if done := findEvent(events, "complete"); done == nil || done.Reason != schema.CompleteDone {
		t.Fatalf("skill run did not complete: %+v", done)
	}
	if len(capture.requests) != 2 {
		t.Fatalf("requests=%d, want 2", len(capture.requests))
	}
	first := capture.requests[0]
	if !strings.Contains(first.System, sk.Name) || !strings.Contains(first.System, sk.Description) || !hasToolDef(first.Tools, "skill") {
		t.Fatal("provider did not receive the loadable skill catalog and tool")
	}
	for _, msg := range capture.requests[1].Messages {
		for _, part := range msg.Parts {
			if part.Type == schema.PartToolResult && part.CallID == "design" && !part.IsError && strings.HasSuffix(part.Output, sk.Body) {
				return
			}
		}
	}
	t.Fatal("provider did not receive the complete design guidance after loading the skill")
}

func TestSkillCatalogOmitsExplicitOnlyAndUnavailableSkills(t *testing.T) {
	for _, restricted := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit-only", true: "tool-unavailable"}[restricted], func(t *testing.T) {
			env, _ := newEnv(t)
			env.ag.SetSkills([]skills.Skill{
				{Name: "private-guidance", Description: "Builtin private description", Source: "builtin"},
				{Name: "private-guidance", Description: "Private description", Source: "project", DisableModelInvocation: true},
				{Name: "public-guidance", Description: "Public description"},
			})
			if restricted {
				env.ag.opts.SessionAllowedTools = []string{"read"}
			}
			capture := &capturingProvider{scripts: [][]schema.AiEvent{textScript("done")}}
			env.ag.opts.Hooks.ResolveProvider = resolver(capture)
			ch, err := env.ag.RunSession(context.Background(), "s1", "hello", nil)
			if err != nil {
				t.Fatal(err)
			}
			drain(t, ch)
			if len(capture.requests) != 1 {
				t.Fatalf("requests=%d, want 1", len(capture.requests))
			}
			system := capture.requests[0].System
			if strings.Contains(system, "private-guidance") || strings.Contains(system, "Private description") {
				t.Fatal("provider catalog exposed an explicit-only skill")
			}
			if strings.Contains(system, "public-guidance") == restricted {
				t.Fatalf("catalog availability did not match the tool filter (restricted=%v)", restricted)
			}
		})
	}
}

func TestSkillReloadUpdatesNextRun(t *testing.T) {
	env, _ := newEnv(t)
	capture := &capturingProvider{scripts: [][]schema.AiEvent{
		textScript("first turn"),
		{
			{Type: "tool_call", CallID: "reloaded", Tool: "skill", Args: map[string]any{"name": "new-guidance"}},
			{Type: "end", StopReason: schema.StopToolUse},
		},
		textScript("second turn"),
	}}
	env.ag.opts.Hooks.ResolveProvider = resolver(capture)
	ch, err := env.ag.RunSession(context.Background(), "s1", "hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, ch)
	list := []skills.Skill{{Name: "new-guidance", Description: "New task guidance", Body: "Apply reloaded guidance."}}
	env.ag.SetSkills(list)
	list[0].Body = "Changed by caller"
	ch, err = env.ag.RunSession(context.Background(), "s1", "Use the new guidance", nil)
	if err != nil {
		t.Fatal(err)
	}
	events := drain(t, ch)
	result := findEvent(events, "tool_result")
	if result == nil || result.IsError || !strings.HasSuffix(result.Output, "Apply reloaded guidance.") {
		t.Fatalf("reload did not update the next run with an independent skill copy: %+v", result)
	}
	if len(capture.requests) != 3 || !strings.Contains(capture.requests[1].System, "New task guidance") {
		t.Fatal("next run did not advertise the reloaded skill")
	}
}
