package store

import (
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func TestRepairTrailingToolCallsDeduplicatesCallID(t *testing.T) {
	st := openTestStore(t)
	const sessID = "sess-dedup"
	const now int64 = 1000
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		ProjectDir:  "/proj",
		TimeCreated: now,
		TimeUpdated: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(&schema.Message{
		ID:          "m-asst-1",
		SessionID:   sessID,
		Role:        schema.RoleAssistant,
		TimeCreated: now,
		Parts: []schema.Part{
			{ID: "p-1", Type: schema.PartToolCall, CallID: "dup-call", Tool: "bash", Time: now},
			{ID: "p-2", Type: schema.PartToolCall, CallID: "dup-call", Tool: "bash", Time: now},
			{ID: "p-3", Type: schema.PartToolCall, CallID: "other-call", Tool: "read", Time: now},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := st.RepairTrailingToolCalls(sessID, now); err != nil {
		t.Fatalf("RepairTrailingToolCalls: %v", err)
	}

	hist, err := st.History(sessID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 2 {
		t.Fatalf("history len = %d, want 2", len(hist))
	}
	repairMsg := hist[1]
	if !strings.HasPrefix(repairMsg.ID, "repair_") {
		t.Fatalf("repair message ID = %q, want repair_ prefix", repairMsg.ID)
	}
	if len(repairMsg.Parts) != 2 {
		t.Fatalf("repair parts = %d, want 2 (deduplicated): %+v", len(repairMsg.Parts), repairMsg.Parts)
	}
	if repairMsg.Parts[0].CallID != "dup-call" || repairMsg.Parts[1].CallID != "other-call" {
		t.Fatalf("unexpected repair part CallIDs: %+v", repairMsg.Parts)
	}
}

func TestRepairTrailingToolCallsMultipleTurnsSameTimestampNoCollision(t *testing.T) {
	st := openTestStore(t)
	const sessID = "sess-same-ts"
	const now int64 = 5000
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		ProjectDir:  "/proj",
		TimeCreated: now,
		TimeUpdated: now,
	}); err != nil {
		t.Fatal(err)
	}

	// First interrupted assistant turn.
	if err := st.AppendMessage(&schema.Message{
		ID:          "m-turn-1",
		SessionID:   sessID,
		Role:        schema.RoleAssistant,
		TimeCreated: now,
		Parts: []schema.Part{
			{ID: "p-t1", Type: schema.PartToolCall, CallID: "call-t1", Tool: "bash", Time: now},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RepairTrailingToolCalls(sessID, now); err != nil {
		t.Fatalf("first RepairTrailingToolCalls: %v", err)
	}
	// Repeat call is idempotent.
	if err := st.RepairTrailingToolCalls(sessID, now); err != nil {
		t.Fatalf("repeat first RepairTrailingToolCalls: %v", err)
	}

	// Second interrupted assistant turn repaired with the exact same `now` timestamp.
	if err := st.AppendMessage(&schema.Message{
		ID:          "m-turn-2",
		SessionID:   sessID,
		Role:        schema.RoleAssistant,
		TimeCreated: now,
		Parts: []schema.Part{
			{ID: "p-t2", Type: schema.PartToolCall, CallID: "call-t2", Tool: "read", Time: now},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RepairTrailingToolCalls(sessID, now); err != nil {
		t.Fatalf("second RepairTrailingToolCalls with same timestamp: %v", err)
	}
	// Repeat call is idempotent.
	if err := st.RepairTrailingToolCalls(sessID, now); err != nil {
		t.Fatalf("repeat second RepairTrailingToolCalls: %v", err)
	}

	hist, err := st.History(sessID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 4 {
		t.Fatalf("history len = %d, want 4", len(hist))
	}
	if hist[1].ID == hist[3].ID {
		t.Fatalf("repair message IDs collided: %q", hist[1].ID)
	}
}

func TestConcurrentAddUsageRecordAndSetLastInputTokens(t *testing.T) {
	st := openTestStore(t)
	const sessID = "sess-usage-race"
	if _, err := st.CreateSession(&schema.Session{
		ID:          sessID,
		ProjectDir:  "/proj",
		TimeCreated: 100,
		TimeUpdated: 100,
	}); err != nil {
		t.Fatal(err)
	}

	const workers = 8
	const iters = 25
	var wg sync.WaitGroup
	wg.Add(workers * 2)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				if err := st.AddUsageRecord(sessID, schema.Usage{
					Input:  10,
					Output: 5,
					Cost:   0.001,
				}, true); err != nil {
					t.Errorf("worker %d AddUsageRecord: %v", id, err)
					return
				}
			}
		}(w)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				if err := st.SetLastInputTokens(sessID, int64(id*100+i)); err != nil {
					t.Errorf("worker %d SetLastInputTokens: %v", id, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	sess, err := st.GetSession(sessID)
	if err != nil {
		t.Fatal(err)
	}
	wantPrompt := int64(workers * iters * 10)
	if sess.PromptTokens != wantPrompt {
		t.Fatalf("PromptTokens = %d, want %d", sess.PromptTokens, wantPrompt)
	}
}
