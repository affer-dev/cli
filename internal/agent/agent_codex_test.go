package agent

import (
	"context"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/tools"
)

func TestAgentTurnProjectionAndTaskLineage(t *testing.T) {
	env, dir := newEnv(t)

	var gotParentSess, gotParentTurn string
	env.ag.opts.Hooks.TaskWithParent = func(parentSessionID, parentTurnID string, req tools.TaskRequest) (string, error) {
		description, agentName := req.Description, req.Agent
		gotParentSess = parentSessionID
		gotParentTurn = parentTurnID
		childID := "child_" + description
		_, err := env.st.CreateSession(&schema.Session{
			ID:              childID,
			ParentID:        parentSessionID,
			ParentSessionID: parentSessionID,
			SessionID:       parentSessionID,
			ProjectDir:      dir,
			Source:          "subagent",
			AgentRole:       agentName,
			AgentDepth:      1,
			TimeCreated:     time.Now().UnixMilli(),
			TimeUpdated:     time.Now().UnixMilli(),
		})
		if err != nil {
			return "", err
		}
		_ = env.st.UpsertSpawnEdge(&schema.SpawnEdge{
			ParentSessionID: parentSessionID,
			ParentTurnID:    parentTurnID,
			ChildSessionID:  childID,
			AgentRole:       agentName,
			AgentNickname:   description,
			Depth:           1,
			Status:          "completed",
		})
		return "subagent ok", nil
	}

	env.fp.scripts = [][]schema.AiEvent{
		{
			{Type: "tool_call", CallID: "call-task-1", Tool: "task", Args: map[string]any{"description": "explore", "prompt": "check repo"}},
			{Type: "end", StopReason: schema.StopToolUse},
		},
		textScript("all done"),
	}

	ch, err := env.ag.RunSession(context.Background(), "s1", "run subagent", nil)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, ch)

	if gotParentSess != "s1" || gotParentTurn == "" {
		t.Fatalf("expected parent lineage s1 + non-empty turnID, got sess=%q turn=%q", gotParentSess, gotParentTurn)
	}
	turns, err := env.st.ListTurns("s1", 10, 0)
	if err != nil || turns.Total != 1 || turns.Turns[0].Status != "completed" || turns.Turns[0].TurnID != gotParentTurn {
		t.Fatalf("unexpected projected turns: %+v err=%v", turns, err)
	}
	children, err := env.st.ListSpawnChildren("s1")
	if err != nil || len(children) != 1 || children[0].ChildSessionID != "child_explore" || children[0].Status != "completed" {
		t.Fatalf("unexpected spawn children: %+v err=%v", children, err)
	}
}

func TestAgentAbortedTurnMarkedAborted(t *testing.T) {
	env, _ := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	env.fp.chatDelay = 120 * time.Millisecond
	env.fp.scripts = [][]schema.AiEvent{textScript("late")}
	ch, _ := env.ag.RunSession(ctx, "s1", "abort me", nil)
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()
	drain(t, ch)

	turns, err := env.st.ListTurns("s1", 10, 0)
	if err != nil || turns.Total != 1 || turns.Turns[0].Status != "aborted" {
		t.Fatalf("expected aborted turn status, got %+v err=%v", turns, err)
	}
}
