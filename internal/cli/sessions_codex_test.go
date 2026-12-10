package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

func runCLIForTest(t *testing.T, dataDir string, args ...string) (int, string, string) {
	t.Helper()
	var out, errB bytes.Buffer
	full := append([]string{"--data-dir", dataDir}, args...)
	c := New(IO{Stdout: &out, Stderr: &errB, Stdin: strings.NewReader("")}, full)
	code := c.Run()
	return code, out.String(), errB.String()
}

func TestCodexCLISubcommandsLifecycle(t *testing.T) {
	dataDir := t.TempDir()
	db := filepath.Join(dataDir, "state.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UnixMilli()
	sid := store.NewUUIDv7()
	root := projectDir()
	if _, err := st.CreateSession(&schema.Session{
		ID:          sid,
		Title:       "Codex Feature",
		ProjectDir:  root,
		Model:       "gemini/gemini-2.5-flash",
		TimeCreated: now,
		TimeUpdated: now,
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.BeginTurn(sid, "t1", "first", "m", "p", root)
	_ = st.AppendMessage(&schema.Message{ID: "m1", SessionID: sid, Role: schema.RoleUser, TimeCreated: now + 1, Parts: []schema.Part{{ID: "p1", Type: schema.PartText, Text: "first"}}})
	_ = st.CompleteTurn(sid, "t1", "completed")
	_ = st.BeginTurn(sid, "t2", "second", "m", "p", root)
	_ = st.AppendMessage(&schema.Message{ID: "m2", SessionID: sid, Role: schema.RoleUser, TimeCreated: now + 2, Parts: []schema.Part{{ID: "p2", Type: schema.PartText, Text: "second"}}})
	_ = st.CompleteTurn(sid, "t2", "completed")
	st.Close()

	// archive + list excludes + --archived includes + unarchive
	if code, _, errS := runCLIForTest(t, dataDir, "archive", "Codex Feature"); code != ExitOK {
		t.Fatalf("archive code=%d err=%s", code, errS)
	}
	if code, out, _ := runCLIForTest(t, dataDir, "sessions", "list"); code != ExitOK || strings.Contains(out, sid) {
		t.Fatalf("archived leaked in sessions list: code=%d out=%s", code, out)
	}
	if code, out, _ := runCLIForTest(t, dataDir, "sessions", "list", "--archived"); code != ExitOK || !strings.Contains(out, sid) {
		t.Fatalf("--archived list missing session: code=%d out=%s", code, out)
	}
	if code, _, errS := runCLIForTest(t, dataDir, "unarchive", sid); code != ExitOK {
		t.Fatalf("unarchive code=%d err=%s", code, errS)
	}

	// fork --before-turn t2
	code, forkOut, errS := runCLIForTest(t, dataDir, "fork", "Codex Feature", "--before-turn", "t2", "--name", "Forked Before T2")
	if code != ExitOK {
		t.Fatalf("fork code=%d err=%s", code, errS)
	}
	forkID := strings.TrimSpace(forkOut)
	if forkID == "" || forkID == sid {
		t.Fatalf("unexpected forkID %q", forkID)
	}

	// sessions turns & items JSON
	if code, out, errS := runCLIForTest(t, dataDir, "sessions", "turns", sid, "--json"); code != ExitOK || !strings.Contains(out, `"turnID": "t2"`) {
		t.Fatalf("sessions turns failed code=%d out=%s err=%s", code, out, errS)
	}
	if code, out, errS := runCLIForTest(t, dataDir, "sessions", "items", forkID, "--json"); code != ExitOK || !strings.Contains(out, "first") || strings.Contains(out, "second") {
		t.Fatalf("sessions items on fork failed code=%d out=%s err=%s", code, out, errS)
	}

	// queue add/list/clear
	if code, qOut, errS := runCLIForTest(t, dataDir, "queue", "--thread", "Codex Feature", "--message", "queued follow up"); code != ExitOK || strings.TrimSpace(qOut) == "" {
		t.Fatalf("queue add failed code=%d out=%s err=%s", code, qOut, errS)
	}
	if code, listOut, _ := runCLIForTest(t, dataDir, "queue", "--thread", sid, "--list", "--json"); code != ExitOK || !strings.Contains(listOut, "queued follow up") {
		t.Fatalf("queue list failed code=%d out=%s", code, listOut)
	}
	if code, _, errS := runCLIForTest(t, dataDir, "queue", "--thread", sid, "--clear"); code != ExitOK {
		t.Fatalf("queue clear failed code=%d err=%s", code, errS)
	}

	// Verify parseRunFlags supports Codex flags (--ephemeral, --last, --name, --all).
	rf, code := parseRunFlagsWithDiscard([]string{"--ephemeral", "--last", "--all", "--name", "Quick Run", "hello"})
	if code != -1 || !rf.Ephemeral || !rf.Last || !rf.AllProjects || rf.Name != "Quick Run" || rf.Prompt != "hello" {
		t.Fatalf("parseRunFlags Codex flags mismatch: code=%d rf=%+v", code, rf)
	}

	// migrate-rollouts dry-run reports 0 candidates for paginated sessions, and converts legacy sessions when --apply is passed.
	st, err = store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.DeleteSession(forkID)
	st.Close()

	rawDB, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(
		`INSERT INTO sessions(id, title, project_dir, time_created, time_updated, history_mode, rollout_path)
		 VALUES('legacy_cli_1', 'Legacy CLI', ?, 100, 200, 'legacy', '')`,
		root,
	); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	if code, mOut, errS := runCLIForTest(t, dataDir, "migrate-rollouts", "--json"); code != ExitOK {
		t.Fatalf("migrate-rollouts dry-run code=%d err=%s", code, errS)
	} else {
		var rep schema.MigrationReport
		_ = json.Unmarshal([]byte(mOut), &rep)
		if rep.Applied || rep.Candidates != 1 {
			t.Fatalf("unexpected migrate dry-run report: %+v", rep)
		}
	}
	if code, mOut, errS := runCLIForTest(t, dataDir, "migrate-rollouts", "--apply", "--json"); code != ExitOK {
		t.Fatalf("migrate-rollouts apply code=%d err=%s", code, errS)
	} else {
		var rep schema.MigrationReport
		_ = json.Unmarshal([]byte(mOut), &rep)
		if !rep.Applied || rep.Migrated != 1 {
			t.Fatalf("unexpected migrate apply report: %+v", rep)
		}
	}

	// sessions revert
	if code, _, errS := runCLIForTest(t, dataDir, "sessions", "revert", sid, "--before-turn", "t2"); code != ExitOK {
		t.Fatalf("revert failed code=%d err=%s", code, errS)
	}

	// backfill after deleting DB keeps rollout history
	_ = os.Remove(db)
	if code, bOut, errS := runCLIForTest(t, dataDir, "sessions", "backfill", "--json"); code != ExitOK || !strings.Contains(bOut, sid) {
		t.Fatalf("backfill failed code=%d out=%s err=%s", code, bOut, errS)
	}

	// top-level delete requires --force then removes session
	if code, _, _ := runCLIForTest(t, dataDir, "delete", sid); code == ExitOK {
		t.Fatalf("expected delete without --force to fail")
	}
	if code, _, errS := runCLIForTest(t, dataDir, "delete", sid, "--force"); code != ExitOK {
		t.Fatalf("delete --force failed code=%d err=%s", code, errS)
	}
}

func TestSessionsErgonomicsAndConsistency(t *testing.T) {
	dataDir := t.TempDir()
	db := filepath.Join(dataDir, "state.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	sid := "01999999-aaaa-7bbb-cccc-1234567890ab"
	root := projectDir()
	if _, err := st.CreateSession(&schema.Session{
		ID:          sid,
		Title:       "Initial Title",
		ProjectDir:  root,
		Model:       "gemini/gemini-2.5-flash",
		TimeCreated: now,
		TimeUpdated: now,
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Blank rename title must return ExitUsage.
	if code, _, errS := runCLIForTest(t, dataDir, "sessions", "rename", sid, "   "); code != ExitUsage {
		t.Fatalf("blank rename code=%d want %d (err=%q)", code, ExitUsage, errS)
	}

	// Rename with -- end-of-flags terminator allows leading dash in title.
	if code, _, errS := runCLIForTest(t, dataDir, "sessions", "rename", sid, "--", "-wip"); code != ExitOK {
		t.Fatalf("rename -- -wip code=%d err=%q", code, errS)
	}
	st, err = store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := st.GetSession(sid)
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if sess.Title != "-wip" {
		t.Fatalf("renamed title = %q, want %q", sess.Title, "-wip")
	}

	// queue --clear --json emits valid JSON with sessionID and cleared count.
	if code, _, errS := runCLIForTest(t, dataDir, "sessions", "queue", sid, "--message", "item one"); code != ExitOK {
		t.Fatalf("queue enqueue 1 code=%d err=%q", code, errS)
	}
	if code, _, errS := runCLIForTest(t, dataDir, "sessions", "queue", sid, "--message", "item two"); code != ExitOK {
		t.Fatalf("queue enqueue 2 code=%d err=%q", code, errS)
	}
	code, clearOut, errS := runCLIForTest(t, dataDir, "sessions", "queue", sid, "--clear", "--json")
	if code != ExitOK {
		t.Fatalf("queue --clear --json code=%d err=%q", code, errS)
	}
	var clearResp struct {
		SessionID string `json:"sessionID"`
		Cleared   int    `json:"cleared"`
	}
	if err := json.Unmarshal([]byte(clearOut), &clearResp); err != nil {
		t.Fatalf("invalid JSON from queue --clear --json: %v (raw=%q)", err, clearOut)
	}
	if clearResp.SessionID != sid || clearResp.Cleared != 2 {
		t.Fatalf("clearResp = %+v, want sessionID=%q cleared=2", clearResp, sid)
	}

	// delete with unknown prefix returns ExitError.
	if code, _, _ := runCLIForTest(t, dataDir, "sessions", "delete", "does-not-exist-prefix", "--force"); code != ExitError {
		t.Fatalf("delete unknown prefix code=%d want %d", code, ExitError)
	}

	// delete by ID prefix with --force resolves and removes the session.
	prefix := sid[:12]
	if code, _, errS := runCLIForTest(t, dataDir, "sessions", "delete", prefix, "--force"); code != ExitOK {
		t.Fatalf("delete by prefix code=%d err=%q", code, errS)
	}
	st, err = store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	_, getErr := st.GetSession(sid)
	st.Close()
	if getErr == nil {
		t.Fatalf("expected session %q to be deleted", sid)
	}
}

func TestSessionCommandsHelpFlags(t *testing.T) {
	dataDir := t.TempDir()
	cmds := []string{"resume", "fork", "archive", "unarchive", "delete", "queue", "migrate-rollouts"}
	for _, cmd := range cmds {
		for _, flag := range []string{"-h", "--help"} {
			code, out, errOut := runCLIForTest(t, dataDir, cmd, flag)
			if code != ExitOK {
				t.Fatalf("%s %s: code=%d want ExitOK (out=%q err=%q)", cmd, flag, code, out, errOut)
			}
			if !strings.Contains(out, "usage: afference "+cmd) {
				t.Fatalf("%s %s: stdout=%q, want usage text for %s", cmd, flag, out, cmd)
			}
		}
	}
}

func TestQueueListEmptyJSONOutputsArray(t *testing.T) {
	dataDir := t.TempDir()
	proj := t.TempDir()
	t.Chdir(proj)

	db := filepath.Join(dataDir, "state.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "empty-queue-sess"
	if _, err := st.CreateSession(&schema.Session{
		ID:         sid,
		SessionID:  sid,
		Title:      "empty queue",
		ProjectDir: proj,
	}); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	code, out, errOut := runCLIForTest(t, dataDir, "queue", "--thread", sid, "--list", "--json")
	if code != ExitOK {
		t.Fatalf("queue --list --json: code=%d err=%q", code, errOut)
	}
	if strings.TrimSpace(out) != "[]" {
		t.Fatalf("queue --list --json stdout = %q, want []", out)
	}
}

func TestSessionsHelpFlags(t *testing.T) {
	dataDir := t.TempDir()
	for _, flag := range []string{"-h", "--help"} {
		code, out, errOut := runCLIForTest(t, dataDir, "sessions", flag)
		if code != ExitOK {
			t.Fatalf("sessions %s: code=%d want ExitOK (out=%q err=%q)", flag, code, out, errOut)
		}
		if !strings.Contains(out, "usage: afference sessions") {
			t.Fatalf("sessions %s: stdout=%q, want usage text", flag, out)
		}
	}
}

func TestSessionsQueueEmptyListJSONOutputsArray(t *testing.T) {
	dataDir := t.TempDir()
	proj := t.TempDir()
	t.Chdir(proj)

	db := filepath.Join(dataDir, "state.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "sessions-empty-queue-1"
	if _, err := st.CreateSession(&schema.Session{
		ID:         sid,
		SessionID:  sid,
		Title:      "empty queue",
		ProjectDir: proj,
	}); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	code, out, errOut := runCLIForTest(t, dataDir, "sessions", "queue", sid, "--list", "--json")
	if code != ExitOK {
		t.Fatalf("sessions queue --list --json: code=%d err=%q", code, errOut)
	}
	if strings.TrimSpace(out) != "[]" {
		t.Fatalf("sessions queue --list --json stdout = %q, want []", out)
	}
}
