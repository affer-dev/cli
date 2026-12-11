package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func mkSession(id string) *schema.Session {
	return &schema.Session{
		ID:          id,
		Title:       "T " + id,
		ProjectDir:  "/proj",
		TimeCreated: 1000,
		TimeUpdated: 1000,
	}
}

func TestMigrationsIdempotentOnReopen(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "s.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSession(mkSession("s1")); err != nil {
		t.Fatal(err)
	}
	st.Close()
	for i := 0; i < 3; i++ {
		st2, err := Open(dbPath)
		if err != nil {
			t.Fatalf("reopen %d: %v", i, err)
		}
		if _, err := st2.GetSession("s1"); err != nil {
			t.Fatalf("reopen %d: get: %v", i, err)
		}
		st2.Close()
	}
}

func TestCreateSessionIdempotent(t *testing.T) {
	st := openTest(t)
	a, err := st.CreateSession(mkSession("dup"))
	if err != nil {
		t.Fatal(err)
	}
	a.Title = "MUTATED"
	b, err := st.CreateSession(mkSession("dup"))
	if err != nil {
		t.Fatal(err)
	}
	if b.Title != "T dup" {
		t.Fatalf("expected existing row returned, got title %q", b.Title)
	}
	_ = a
}

func TestHistorySlicing(t *testing.T) {
	st := openTest(t)
	if _, err := st.CreateSession(mkSession("s")); err != nil {
		t.Fatal(err)
	}
	appendMsg := func(id, role string) {
		m := &schema.Message{ID: id, SessionID: "s", Role: schema.Role(role), TimeCreated: time.Now().UnixMilli()}
		m.Parts = append(m.Parts, schema.NewTextPart(id+"p1", "text of "+id))
		if err := st.AppendMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	appendMsg("m1", "user")
	appendMsg("m2", "assistant")
	appendMsg("m3", "user")
	appendMsg("m4", "assistant")
	if err := st.SetSessionMeta("s", "m3", "", "", 0); err != nil {
		t.Fatal(err)
	}
	after, err := st.History("s", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 2 || after[0].ID != "m3" || after[1].ID != "m4" {
		t.Fatalf("expected [m3 m4], got %v", after)
	}
	full, err := st.History("s", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(full) != 4 {
		t.Fatalf("expected 4, got %d", len(full))
	}
	// parts must round-trip
	if len(after[0].Parts) != 1 || after[0].Parts[0].Text != "text of m3" {
		t.Fatalf("part roundtrip failed: %+v", after[0].Parts)
	}
}

func TestForkSessionAndTitles(t *testing.T) {
	st := openTest(t)
	if _, err := st.CreateSession(mkSession("src")); err != nil {
		t.Fatal(err)
	}
	m := &schema.Message{ID: "fm1", SessionID: "src", Role: schema.RoleUser, TimeCreated: 1}
	m.Parts = append(m.Parts, schema.NewTextPart("fp1", "hello"))
	if err := st.AppendMessage(m); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSessionMeta("src", "fm1", "gpt-x", `[{"id":1}]`, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.ForkSession("src", "fork1", "Forked"); err != nil {
		t.Fatal(err)
	}
	fk, err := st.GetSession("fork1")
	if err != nil {
		t.Fatal(err)
	}
	if fk.TodosJSON != `[{"id":1}]` {
		t.Fatalf("todos not copied: %q", fk.TodosJSON)
	}
	if fk.SummaryMessageID != "fm1_fork_fork1" {
		t.Fatalf("summary not remapped: %q", fk.SummaryMessageID)
	}
	h, err := st.History("fork1", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 1 || h[0].ID != "fm1_fork_fork1" {
		t.Fatalf("fork history wrong: %+v", h)
	}
	if fk.ParentSessionID != "src" {
		t.Fatalf("parent_session_id: %q", fk.ParentSessionID)
	}

	cases := []struct{ in, want string }{
		{"Foo", "Foo (fork)"},
		{"Foo (fork)", "Foo (fork x2)"},
		{"Foo (fork x2)", "Foo (fork x3)"},
		{"Foo (fork x9)", "Foo (fork x10)"},
		{"Foo (fork x)!", "Foo (fork x)! (fork)"},
	}
	for _, c := range cases {
		if got := SuggestForkTitle(c.in); got != c.want {
			t.Errorf("SuggestForkTitle(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestDeleteSessionRecursive(t *testing.T) {
	st := openTest(t)
	if _, err := st.CreateSession(mkSession("root")); err != nil {
		t.Fatal(err)
	}
	child := mkSession("child")
	child.ParentSessionID = "root"
	if _, err := st.CreateSession(child); err != nil {
		t.Fatal(err)
	}
	gc := mkSession("gc")
	gc.ParentID = "child"
	if _, err := st.CreateSession(gc); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"root", "child", "gc"} {
		m := &schema.Message{ID: "m-" + sid, SessionID: sid, Role: schema.RoleUser, TimeCreated: 1}
		m.Parts = append(m.Parts, schema.NewTextPart("p-"+sid, "x"))
		if err := st.AppendMessage(m); err != nil {
			t.Fatal(err)
		}
		if err := st.SnapshotInsert(&schema.Snapshot{ID: "f-" + sid, SessionID: sid, Path: "a.txt", Content: "c", Version: "initial", TimeCreated: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.DeleteSession("root"); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"root", "child", "gc"} {
		if _, err := st.GetSession(sid); err == nil {
			t.Errorf("session %s still exists", sid)
		}
	}
	var count int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM parts`).Scan(&count); err != nil || count != 0 {
		t.Errorf("parts remaining: %d (err %v)", count, err)
	}
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM files`).Scan(&count); err != nil || count != 0 {
		t.Errorf("files remaining: %d (err %v)", count, err)
	}
}

func TestAddUsageLastInput(t *testing.T) {
	st := openTest(t)
	if _, err := st.CreateSession(mkSession("u")); err != nil {
		t.Fatal(err)
	}
	if err := st.AddUsage("u", 100, 50, 10, 0.5, false); err != nil {
		t.Fatal(err)
	}
	if err := st.AddUsage("u", 200, 60, 20, 1.0, true); err != nil {
		t.Fatal(err)
	}
	sess, _ := st.GetSession("u")
	if sess.PromptTokens != 300 || sess.CompletionTokens != 110 || sess.CacheReadTokens != 30 {
		t.Fatalf("cumulative wrong: %+v", sess)
	}
	if sess.Cost != 1.5 {
		t.Fatalf("cost: %v", sess.Cost)
	}
	if sess.LastInputTokens != 220 {
		t.Fatalf("last_input_tokens: %d", sess.LastInputTokens)
	}
	st.SetLastInputTokens("u", 7)
	sess, _ = st.GetSession("u")
	if sess.LastInputTokens != 7 {
		t.Fatalf("SetLastInputTokens: %d", sess.LastInputTokens)
	}
	// updateLastInput=false must not touch last_input_tokens
	if err := st.AddUsage("u", 999, 0, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	sess, _ = st.GetSession("u")
	if sess.LastInputTokens != 7 {
		t.Fatalf("last_input_tokens changed with updateLastInput=false: %d", sess.LastInputTokens)
	}
}

func TestRepairTrailingToolCalls(t *testing.T) {
	st := openTest(t)
	if _, err := st.CreateSession(mkSession("r")); err != nil {
		t.Fatal(err)
	}
	assistant := &schema.Message{ID: "a1", SessionID: "r", Role: schema.RoleAssistant, TimeCreated: 1}
	assistant.Parts = append(assistant.Parts,
		schema.Part{ID: "tc1", Type: schema.PartToolCall, CallID: "call1", Tool: "bash", Time: 1},
		schema.Part{ID: "tc2", Type: schema.PartToolCall, CallID: "call2", Tool: "edit", Time: 1},
	)
	if err := st.AppendMessage(assistant); err != nil {
		t.Fatal(err)
	}
	if err := st.RepairTrailingToolCalls("r", 5000); err != nil {
		t.Fatal(err)
	}
	h, _ := st.History("r", true)
	if len(h) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(h))
	}
	last := h[len(h)-1]
	if last.Role != schema.RoleUser || len(last.Parts) != 2 {
		t.Fatalf("synthetic message wrong: %+v", last)
	}
	for _, p := range last.Parts {
		if p.Type != schema.PartToolResult || !p.IsError {
			t.Fatalf("expected isError tool_result: %+v", p)
		}
	}
	// idempotent
	if err := st.RepairTrailingToolCalls("r", 6000); err != nil {
		t.Fatal(err)
	}
	h, _ = st.History("r", true)
	if len(h) != 2 {
		t.Fatalf("not idempotent: %d messages", len(h))
	}
}

func TestDeleteMessagesAfter(t *testing.T) {
	st := openTest(t)
	if _, err := st.CreateSession(mkSession("d")); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"d1", "d2", "d3"} {
		m := &schema.Message{ID: id, SessionID: "d", Role: schema.RoleUser, TimeCreated: 1}
		m.Parts = append(m.Parts, schema.NewTextPart(id+"p", "t"))
		if err := st.AppendMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.DeleteMessagesAfter("d", "d1"); err != nil {
		t.Fatal(err)
	}
	h, _ := st.History("d", true)
	if len(h) != 1 || h[0].ID != "d1" {
		t.Fatalf("after truncate: %+v", h)
	}
	var count int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM parts`).Scan(&count); err != nil || count != 1 {
		t.Errorf("orphan parts: %d", count)
	}
}

func TestSnapshotsAPI(t *testing.T) {
	st := openTest(t)
	if _, err := st.CreateSession(mkSession("f")); err != nil {
		t.Fatal(err)
	}
	for i, content := range []string{"c1", "c2", "c1"} {
		if err := st.SnapshotInsert(&schema.Snapshot{
			ID: "s" + string(rune('a'+i)), SessionID: "f", MessageID: "m",
			Path: "x/y.txt", Content: content, Version: "v" + string(rune('1'+i)), TimeCreated: int64(i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SnapshotInsert(&schema.Snapshot{ID: "sz", SessionID: "f", Path: "z.txt", Content: "", Version: "initial", TimeCreated: 9}); err != nil {
		t.Fatal(err)
	}
	snaps, err := st.SnapshotsForSession("f", "x/y.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 3 || snaps[0].ID != "sa" || snaps[2].ID != "sc" {
		t.Fatalf("chronological order wrong: %+v", snaps)
	}
	paths, _ := st.AllSessionPaths("f")
	if len(paths) != 2 || paths[0] != "x/y.txt" || paths[1] != "z.txt" {
		t.Fatalf("paths: %v", paths)
	}
	got, err := st.SnapshotGet("sb")
	if err != nil || got.Content != "c2" {
		t.Fatalf("SnapshotGet: %+v err %v", got, err)
	}
}

func TestListSessions(t *testing.T) {
	st := openTest(t)
	for i, id := range []string{"a", "b", "c"} {
		s := mkSession(id)
		s.TimeUpdated = int64(100 + i)
		if _, err := st.CreateSession(s); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := st.ListSessions("/proj", 0, false)
	if len(got) != 3 || got[0].ID != "c" || got[2].ID != "a" {
		t.Fatalf("order: %v", got)
	}
	got, _ = st.ListSessions("/proj", 2, false)
	if len(got) != 2 || got[0].ID != "c" {
		t.Fatalf("limit: %v", got)
	}
	got, _ = st.ListSessions("/proj", 1, true)
	if len(got) != 3 {
		t.Fatalf("all: %v", got)
	}
}

func TestTier1StoreEdgeCases(t *testing.T) {
	dir := t.TempDir()
	specialPath := filepath.Join(dir, "db #1?.sqlite")
	st, err := Open(specialPath)
	if err != nil {
		t.Fatalf("open special path: %v", err)
	}
	defer st.Close()

	// Nullable title scan + targeted metadata updates.
	if _, err := st.DB().Exec(`INSERT INTO sessions(id, title, project_dir, time_created, time_updated) VALUES('snull', NULL, '/p', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	sn, err := st.GetSession("snull")
	if err != nil || sn.Title != "" {
		t.Fatalf("GetSession nullable title: %+v err=%v", sn, err)
	}

	// ForkSession remaps part JSON ID and DeleteMessagesAfter clears deleted summary_message_id.
	st.CreateSession(mkSession("orig"))
	m1 := &schema.Message{ID: "om1", SessionID: "orig", Role: schema.RoleUser, TimeCreated: 1, Parts: []schema.Part{schema.NewTextPart("op1", "hi")}}
	m2 := &schema.Message{ID: "om2", SessionID: "orig", Role: schema.RoleAssistant, TimeCreated: 2, Parts: []schema.Part{schema.NewTextPart("op2", "summary")}}
	st.AppendMessage(m1)
	st.AppendMessage(m2)
	st.SetSessionSummary("orig", "om2")
	if err := st.ForkSession("orig", "fk", "Orig (fork)"); err != nil {
		t.Fatal(err)
	}
	fh, err := st.History("fk", true)
	if err != nil || len(fh) != 2 || fh[0].Parts[0].ID != "op1_fork_fk" {
		t.Fatalf("forked part ID not remapped: %+v err=%v", fh, err)
	}
	if err := st.DeleteMessagesAfter("orig", "om1"); err != nil {
		t.Fatal(err)
	}
	origAfter, _ := st.GetSession("orig")
	if origAfter.SummaryMessageID != "" {
		t.Fatalf("dangling summary_message_id after truncate: %q", origAfter.SummaryMessageID)
	}

	// RepairTrailingToolCalls with same timestamp across two sessions does not collide.
	for _, sid := range []string{"r1", "r2"} {
		st.CreateSession(mkSession(sid))
		st.AppendMessage(&schema.Message{
			ID: "a-" + sid, SessionID: sid, Role: schema.RoleAssistant, TimeCreated: 10,
			Parts: []schema.Part{{ID: "tc-" + sid, Type: schema.PartToolCall, CallID: "c1", Tool: "read", Time: 10}},
		})
		if err := st.RepairTrailingToolCalls(sid, 12345); err != nil {
			t.Fatalf("repair %s: %v", sid, err)
		}
	}

	// Snapshot MessageID roundtrip + SuggestForkTitle edge cases.
	if err := st.SnapshotInsert(&schema.Snapshot{ID: "snapm", SessionID: "r1", MessageID: "msg-99", Path: "a.go", Content: "hi", Version: "initial", TimeCreated: 1}); err != nil {
		t.Fatal(err)
	}
	sg, err := st.SnapshotGet("snapm")
	if err != nil || sg.MessageID != "msg-99" {
		t.Fatalf("SnapshotGet messageID: %+v err=%v", sg, err)
	}
	if got := SuggestForkTitle("Foo (fork x-2)"); got != "Foo (fork x-2) (fork)" {
		t.Errorf("SuggestForkTitle negative: %q", got)
	}
}

func TestSessionPermissionsPersistenceAndFork(t *testing.T) {
	st := openTest(t)
	s := mkSession("perm-src")
	s.PermissionMode = "bypassPermissions"
	s.SessionAllowedTools = []string{"Write", "bash", "Bash"}
	if _, err := st.CreateSession(s); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSession("perm-src")
	if err != nil {
		t.Fatal(err)
	}
	if got.PermissionMode != "bypassPermissions" {
		t.Fatalf("PermissionMode = %q, want bypassPermissions", got.PermissionMode)
	}
	if len(got.SessionAllowedTools) != 2 || got.SessionAllowedTools[0] != "bash" || got.SessionAllowedTools[1] != "write" {
		t.Fatalf("SessionAllowedTools = %v, want [bash write]", got.SessionAllowedTools)
	}

	if err := st.SetSessionPermissions("perm-src", "acceptEdits", []string{"bash"}); err != nil {
		t.Fatal(err)
	}
	updated, err := st.GetSession("perm-src")
	if err != nil {
		t.Fatal(err)
	}
	if updated.PermissionMode != "acceptEdits" || len(updated.SessionAllowedTools) != 1 || updated.SessionAllowedTools[0] != "bash" {
		t.Fatalf("SetSessionPermissions mismatch: mode=%q allowed=%v", updated.PermissionMode, updated.SessionAllowedTools)
	}

	if err := st.ForkSession("perm-src", "perm-fork", "Fork"); err != nil {
		t.Fatal(err)
	}
	forked, err := st.GetSession("perm-fork")
	if err != nil {
		t.Fatal(err)
	}
	if forked.PermissionMode != "acceptEdits" || len(forked.SessionAllowedTools) != 1 || forked.SessionAllowedTools[0] != "bash" {
		t.Fatalf("ForkSession did not preserve permissions: mode=%q allowed=%v", forked.PermissionMode, forked.SessionAllowedTools)
	}
}

func TestHarnessVersionPersistenceTurnsAndFork(t *testing.T) {
	st := openTest(t)
	s := mkSession("hrn-src")
	s.HarnessVersion = "hrn_111111222222"
	if _, err := st.CreateSession(s); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSession("hrn-src")
	if err != nil {
		t.Fatal(err)
	}
	if got.HarnessVersion != "hrn_111111222222" {
		t.Fatalf("session HarnessVersion = %q, want hrn_111111222222", got.HarnessVersion)
	}

	if err := st.BeginTurnWithContext("hrn-src", TurnOptions{
		TurnID:         "t1",
		UserInput:      "hello",
		Model:          "gemini/gemini-2.5-flash",
		Cwd:            got.ProjectDir,
		HarnessVersion: "hrn_abcdef123456",
	}); err != nil {
		t.Fatal(err)
	}
	turns, err := st.ListTurns("hrn-src", 10, 0)
	if err != nil || len(turns.Turns) != 1 {
		t.Fatalf("ListTurns err=%v len=%v", err, turns)
	}
	if turns.Turns[0].HarnessVersion != "hrn_abcdef123456" {
		t.Fatalf("turn HarnessVersion = %q, want hrn_abcdef123456", turns.Turns[0].HarnessVersion)
	}
	updated, err := st.GetSession("hrn-src")
	if err != nil {
		t.Fatal(err)
	}
	if updated.HarnessVersion != "hrn_abcdef123456" {
		t.Fatalf("updated session HarnessVersion = %q, want hrn_abcdef123456", updated.HarnessVersion)
	}

	if err := st.ForkSession("hrn-src", "hrn-fork", "Fork"); err != nil {
		t.Fatal(err)
	}
	forked, err := st.GetSession("hrn-fork")
	if err != nil {
		t.Fatal(err)
	}
	if forked.HarnessVersion != "hrn_abcdef123456" {
		t.Fatalf("ForkSession did not preserve HarnessVersion: %q", forked.HarnessVersion)
	}
}

func TestLatestMessageID(t *testing.T) {
	st := openTest(t)

	// Missing session returns ("", nil).
	if got, err := st.LatestMessageID("nonexistent"); err != nil || got != "" {
		t.Fatalf("missing session LatestMessageID = (%q, %v), want (\"\", nil)", got, err)
	}

	// Empty existing session returns ("", nil).
	if _, err := st.CreateSession(mkSession("latest-s")); err != nil {
		t.Fatal(err)
	}
	if got, err := st.LatestMessageID("latest-s"); err != nil || got != "" {
		t.Fatalf("empty session LatestMessageID = (%q, %v), want (\"\", nil)", got, err)
	}

	// Multiple messages including identical timestamps must match History(sid, true)[last].ID.
	const sameTS int64 = 1700000000000
	entries := []struct {
		id   string
		role schema.Role
		ts   int64
	}{
		{"m-first", schema.RoleUser, sameTS},
		{"m-second", schema.RoleAssistant, sameTS},
		{"m-third", schema.RoleUser, sameTS},
		{"m-fourth", schema.RoleAssistant, sameTS + 50},
	}
	for _, e := range entries {
		m := &schema.Message{ID: e.id, SessionID: "latest-s", Role: e.role, TimeCreated: e.ts}
		m.Parts = append(m.Parts, schema.NewTextPart(e.id+"-p", "body "+e.id))
		if err := st.AppendMessage(m); err != nil {
			t.Fatal(err)
		}
		got, err := st.LatestMessageID("latest-s")
		if err != nil {
			t.Fatalf("LatestMessageID after %s: %v", e.id, err)
		}
		hist, err := st.History("latest-s", true)
		if err != nil || len(hist) == 0 {
			t.Fatalf("History after %s: len=%d err=%v", e.id, len(hist), err)
		}
		want := hist[len(hist)-1].ID
		if got != want || got != e.id {
			t.Fatalf("LatestMessageID = %q, want %q (History last = %q)", got, e.id, want)
		}
	}

	// Truncating history updates LatestMessageID.
	if err := st.DeleteMessagesAfter("latest-s", "m-second"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.LatestMessageID("latest-s"); err != nil || got != "m-second" {
		t.Fatalf("LatestMessageID after truncate = (%q, %v), want (\"m-second\", nil)", got, err)
	}
}

func TestLatestSnapshotSummary(t *testing.T) {
	st := openTest(t)
	if _, err := st.CreateSession(mkSession("snap-s")); err != nil {
		t.Fatal(err)
	}

	// Empty path returns (nil, 0, 0, nil).
	last, count, maxVer, err := st.LatestSnapshotSummary("snap-s", "/a.go")
	if err != nil || last != nil || count != 0 || maxVer != 0 {
		t.Fatalf("empty LatestSnapshotSummary = (%v, %d, %d, %v), want (nil, 0, 0, nil)", last, count, maxVer, err)
	}

	rows := []*schema.Snapshot{
		{ID: "s1", SessionID: "snap-s", Path: "/a.go", Content: "v0", Version: "initial", TimeCreated: 1},
		{ID: "s2", SessionID: "snap-s", Path: "/a.go", Content: "", Version: "v1:absent", TimeCreated: 2},
		{ID: "s3", SessionID: "snap-s", Path: "/a.go", Content: "v2", Version: "v2", TimeCreated: 3},
		{ID: "s4", SessionID: "snap-s", Path: "/a.go", Content: "v5", Version: "v5", TimeCreated: 4},
		{ID: "s5", SessionID: "snap-s", Path: "/a.go", Content: "v3", Version: "v3", TimeCreated: 5},
		{ID: "other", SessionID: "snap-s", Path: "/b.go", Content: "other", Version: "v99", TimeCreated: 6},
	}
	for _, sn := range rows {
		if err := st.SnapshotInsert(sn); err != nil {
			t.Fatal(err)
		}
	}

	last, count, maxVer, err = st.LatestSnapshotSummary("snap-s", "/a.go")
	if err != nil {
		t.Fatalf("LatestSnapshotSummary: %v", err)
	}
	if last == nil || last.ID != "s5" || last.Content != "v3" || last.Version != "v3" {
		t.Fatalf("last = %+v, want s5/v3", last)
	}
	if count != 5 || maxVer != 5 {
		t.Fatalf("count=%d maxVer=%d, want 5/5", count, maxVer)
	}
}
