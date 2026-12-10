package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

func TestRebuildMessagesFromRolloutPreservesInvalidArgs(t *testing.T) {
	dataDir := t.TempDir()
	st, err := Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-invalid-args"
	now := time.Now().UTC()
	rp := rollout.NewRolloutPath(paths.SessionsDir(dataDir), sessID, now)

	var ord int64
	ord, _, err = rollout.AppendRecord(rp, ord, rollout.TypeSessionMeta, rollout.SessionMetaPayload{
		ID:        sessID,
		SessionID: sessID,
		Title:     "tool-call-recovery",
		Cwd:       t.TempDir(),
		Timestamp: now.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	ord, _, err = rollout.AppendRecord(rp, ord, rollout.TypeResponseItem, rollout.ResponseItemPayload{
		MessageID: "msg-1",
		ItemID:    "part-valid",
		Role:      string(schema.RoleAssistant),
		ItemType:  "tool_call",
		CallID:    "call-1",
		Name:      "read",
		Input:     `{"path":"main.go"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = rollout.AppendRecord(rp, ord, rollout.TypeResponseItem, rollout.ResponseItemPayload{
		MessageID: "msg-1",
		ItemID:    "part-invalid",
		Role:      string(schema.RoleAssistant),
		ItemType:  "tool_call",
		CallID:    "call-2",
		Name:      "edit",
		Input:     `{"path": broken-json`,
	})
	if err != nil {
		t.Fatal(err)
	}

	rep, err := st.BackfillFromRollouts()
	if err != nil {
		t.Fatalf("BackfillFromRollouts: %v", err)
	}
	if rep.Status != "complete" || rep.SessionsImported != 1 {
		t.Fatalf("BackfillReport = %+v, want complete with 1 imported", rep)
	}

	msgs, err := st.History(sessID, true)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(msgs) != 1 || len(msgs[0].Parts) != 2 {
		t.Fatalf("rebuilt messages = %+v, want 1 message with 2 parts", msgs)
	}
	validPart := msgs[0].Parts[0]
	if validPart.InvalidArgs != "" {
		t.Fatalf("valid tool_call InvalidArgs = %q, want empty", validPart.InvalidArgs)
	}
	argsMap, ok := validPart.Args.(map[string]any)
	if !ok || argsMap["path"] != "main.go" {
		t.Fatalf("valid tool_call Args = %#v, want map[path:main.go]", validPart.Args)
	}
	invalidPart := msgs[0].Parts[1]
	if invalidPart.Args != nil {
		t.Fatalf("invalid tool_call Args = %#v, want nil", invalidPart.Args)
	}
	if invalidPart.InvalidArgs != `{"path": broken-json` {
		t.Fatalf("invalid tool_call InvalidArgs = %q, want raw malformed input", invalidPart.InvalidArgs)
	}

	// Also exercise rebuildMessagesFromRollout directly after clearing messages/parts.
	if _, err := st.db.Exec(`DELETE FROM parts WHERE session_id = ?`, sessID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`DELETE FROM messages WHERE session_id = ?`, sessID); err != nil {
		t.Fatal(err)
	}
	if err := st.rebuildMessagesFromRollout(sessID, rp); err != nil {
		t.Fatalf("rebuildMessagesFromRollout: %v", err)
	}
	rebuiltMsgs, err := st.History(sessID, true)
	if err != nil {
		t.Fatalf("History after direct rebuild: %v", err)
	}
	if len(rebuiltMsgs) != 1 || len(rebuiltMsgs[0].Parts) != 2 {
		t.Fatalf("direct rebuilt messages = %+v", rebuiltMsgs)
	}
	if rebuiltMsgs[0].Parts[1].Args != nil || rebuiltMsgs[0].Parts[1].InvalidArgs != `{"path": broken-json` {
		t.Fatalf("direct rebuild invalid tool_call = %+v", rebuiltMsgs[0].Parts[1])
	}

}

func TestBackfillFromRolloutsIdempotentAndAccurateState(t *testing.T) {
	dataDir := t.TempDir()
	st, err := Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const sessID = "sess-backfill-idempotent"
	now := time.Now().UTC()
	rp := rollout.NewRolloutPath(paths.SessionsDir(dataDir), sessID, now)

	var ord int64
	ord, _, err = rollout.AppendRecord(rp, ord, rollout.TypeSessionMeta, rollout.SessionMetaPayload{
		ID:        sessID,
		SessionID: sessID,
		Title:     "idempotent",
		Cwd:       t.TempDir(),
		Timestamp: now.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = rollout.AppendRecord(rp, ord, rollout.TypeResponseItem, rollout.ResponseItemPayload{
		MessageID: "m1",
		ItemID:    "p1",
		Role:      string(schema.RoleUser),
		ItemType:  "message",
		Content:   "hello",
	})
	if err != nil {
		t.Fatal(err)
	}

	first, err := st.BackfillFromRollouts()
	if err != nil {
		t.Fatalf("first BackfillFromRollouts: %v", err)
	}
	if first.Status != "complete" || first.SessionsScanned != 1 || first.SessionsImported != 1 {
		t.Fatalf("first report = %+v, want complete scanned=1 imported=1", first)
	}

	second, err := st.BackfillFromRollouts()
	if err != nil {
		t.Fatalf("second BackfillFromRollouts: %v", err)
	}
	if second.Status != "complete" || second.SessionsScanned != 1 || second.SessionsImported != 0 || len(second.SessionIDs) != 0 {
		t.Fatalf("second report = %+v, want complete scanned=1 imported=0", second)
	}

	state, err := st.GetBackfillState()
	if err != nil {
		t.Fatalf("GetBackfillState: %v", err)
	}
	if state.Status != "complete" || state.SessionsScanned != 1 || state.SessionsImported != 0 {
		t.Fatalf("backfill_state = %+v, want complete scanned=1 imported=0", state)
	}
}
