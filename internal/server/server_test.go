package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

// fakeAgent emits a scripted event stream per run.
type fakeAgent struct {
	events []schema.AgentEvent
	calls  int
}

func (f *fakeAgent) RunSession(ctx context.Context, sessionID, prompt string) (<-chan schema.AgentEvent, error) {
	f.calls++
	ch := make(chan schema.AgentEvent, len(f.events)+1)
	for _, ev := range f.events {
		ev.SessionID = sessionID
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func newTestServer(t *testing.T, ag *fakeAgent, st *store.Store, project string) (*Server, string) {
	t.Helper()
	tokenPath := filepath.Join(t.TempDir(), "server-token")
	s := New(ServerDeps{Runner: ag, Store: st, ProjectDir: project, TokenPath: tokenPath})
	tok, err := s.loadToken()
	if err != nil {
		t.Fatalf("loadToken: %v", err)
	}
	return s, tok
}

func TestHealthUnauthenticated(t *testing.T) {
	s, _ := newTestServer(t, &fakeAgent{}, nil, "/proj")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "ok" && body["ok"] != true {
		t.Fatalf("unexpected health body: %v", body)
	}
}

func TestAuthMissingAndInvalid(t *testing.T) {
	s, tok := newTestServer(t, &fakeAgent{}, nil, "/proj")
	cases := []struct {
		name  string
		token string
	}{
		{"no token", ""},
		{"wrong token", "nope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/sessions", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body["error"] != "unauthorized" {
				t.Fatalf("body = %v", body)
			}
		})
	}
	_ = tok
}

func TestTokenFileIsGenerated0600(t *testing.T) {
	s, tok := newTestServer(t, &fakeAgent{}, nil, "/proj")
	if len(tok) < 32 {
		t.Fatalf("token too short: %q", tok)
	}
	fi, err := os.Stat(s.TokenPath())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("token file mode = %o, want 600", perm)
		}
	}
	// Reloading returns the same token (no regeneration).
	tok2, err := s.loadToken()
	if err != nil || tok2 != tok {
		t.Fatalf("reload mismatch: %q vs %q (err=%v)", tok2, tok, err)
	}
}

func TestRunNDJSONStream(t *testing.T) {
	ag := &fakeAgent{events: []schema.AgentEvent{
		{Type: "session", SessionID: "s1"},
		{Type: "text_delta", Text: "hello"},
		{Type: "text_delta", Text: " world"},
		{Type: "complete", Reason: schema.CompleteDone},
	}}
	s, tok := newTestServer(t, ag, nil, "/proj")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/run",
		strings.NewReader(`{"session_id":"s1","prompt":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/x-ndjson" {
		t.Fatalf("content-type = %q", ct)
	}
	sc := bufio.NewScanner(strings.NewReader(rec.Body.String()))
	n := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("line %d not a JSON object: %q (%v)", n+1, line, err)
		}
		n++
	}
	if n != 4 {
		t.Fatalf("emitted %d envelopes, want 4", n)
	}
	if ag.calls != 1 {
		t.Fatalf("runner calls = %d", ag.calls)
	}
}

func TestRunWithStore403AndSessionsList(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, err := st.CreateSession(&schema.Session{ID: "mine", ProjectDir: "/proj", TimeCreated: nowMs(), TimeUpdated: nowMs()})
	if err != nil {
		t.Fatal(err)
	}
	_ = sess
	if _, err := st.CreateSession(&schema.Session{ID: "theirs", ProjectDir: "/other", TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}

	ag := &fakeAgent{events: []schema.AgentEvent{{Type: "complete", Reason: schema.CompleteDone}}}
	s, tok := newTestServer(t, ag, st, "/proj")

	// /sessions lists project sessions.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("sessions status = %d", rec.Code)
	}
	var list []*schema.Session
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != "mine" {
		t.Fatalf("sessions = %+v", list)
	}

	// /run against a foreign session -> 403 forbidden.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(`{"session_id":"theirs","prompt":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("run foreign status = %d, want 403", rec.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["error"] != "forbidden" {
		t.Fatalf("body = %v", body)
	}

	// /sessions/{id}/messages for foreign session -> 403.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/sessions/theirs/messages", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("messages foreign status = %d, want 403", rec.Code)
	}

	// Own session messages -> 200.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/sessions/mine/messages", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("messages own status = %d", rec.Code)
	}
}

func TestConstantTimeBearerCompare(t *testing.T) {
	s, tok := newTestServer(t, &fakeAgent{}, nil, "/proj")
	// prefix of the token must be rejected
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+tok[:8])
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("prefix token status = %d, want 401", rec.Code)
	}
}

func TestMethodAndPermissionRequired(t *testing.T) {
	ag := &fakeAgent{events: []schema.AgentEvent{{Type: "complete", Reason: schema.CompletePermissionDenied}}}
	s, tok := newTestServer(t, ag, nil, "/proj")

	// POST to /sessions -> 405
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /sessions status = %d, want 405", rec.Code)
	}

	// CompletePermissionDenied before headers -> 403 permission_required
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(`{"session_id":"s1","prompt":"write"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("permission_required status = %d, want 403", rec.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["error"] != "permission_required" || body["session_id"] != "s1" {
		t.Fatalf("body = %v", body)
	}
}

func nowMs() int64 { return time.Now().UnixMilli() }

func TestSessionsAllIgnoredWhenProjectScoped(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "mine", ProjectDir: "/proj", TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSession(&schema.Session{ID: "other", ProjectDir: "/other", TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}
	s, tok := newTestServer(t, &fakeAgent{}, st, "/proj")
	for _, q := range []string{"", "?all=1", "?all=true"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sessions"+q, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /sessions%s status = %d", q, rec.Code)
		}
		var list []*schema.Session
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		for _, sess := range list {
			if sess.ProjectDir != "/proj" {
				t.Errorf("GET /sessions%s leaked %s from %s", q, sess.ID, sess.ProjectDir)
			}
		}
	}
	// Unbound servers still honor ?all=1.
	all, allTok := newTestServer(t, &fakeAgent{}, st, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sessions?all=1", nil)
	req.Header.Set("Authorization", "Bearer "+allTok)
	all.Handler().ServeHTTP(rec, req)
	var list []*schema.Session
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("unbound ?all=1 should list both sessions, got %d", len(list))
	}
}

func TestSessionsLimitClamped(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for i := 0; i < 205; i++ {
		id := "s" + strings.Repeat("0", 3) + strconv.Itoa(i)
		if _, err := st.CreateSession(&schema.Session{ID: id, ProjectDir: "/proj", TimeCreated: nowMs() + int64(i), TimeUpdated: nowMs() + int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	s, tok := newTestServer(t, &fakeAgent{}, st, "/proj")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sessions?limit=1000", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec, req)
	var list []*schema.Session
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) > 200 {
		t.Fatalf("limit must clamp to 200, got %d", len(list))
	}
}

func TestPostBodySizeLimit(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "mine", ProjectDir: "/proj", TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}
	s, tok := newTestServer(t, &fakeAgent{}, st, "/proj")
	huge := strings.Repeat("x", 1<<20+1024)
	for _, tc := range []struct{ path, body string }{
		{"/run", `{"session_id":"mine","prompt":"` + huge + `"}`},
		{"/sessions/mine/queue", `{"prompt":"` + huge + `"}`},
		{"/sessions/mine/pin", `{"pinned":true,"pad":"` + huge + `"}`},
		{"/sessions/mine/fork", `{"before_turn_id":"t","title":"` + huge + `"}`},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tok)
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s with oversized body = %d, want 400", tc.path, rec.Code)
		}
	}
}

func TestPinAndForkRejectMalformedJSON(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "mine", ProjectDir: "/proj", TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}
	s, tok := newTestServer(t, &fakeAgent{}, st, "/proj")
	for _, path := range []string{"/sessions/mine/pin", "/sessions/mine/fork"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"pinned":`))
		req.Header.Set("Authorization", "Bearer "+tok)
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_json") {
			t.Errorf("POST %s malformed JSON = %d body=%s", path, rec.Code, rec.Body.String())
		}
	}
}

func TestUnboundServerAllowsCrossProjectSessions(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "sess-a", ProjectDir: "/proj-a", TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSession(&schema.Session{ID: "sess-b", ProjectDir: "/proj-b", TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}

	// Unbound server (serve --no-project, ProjectDir == "").
	ag := &fakeAgent{events: []schema.AgentEvent{{Type: "complete", Reason: schema.CompleteDone}}}
	unbound, uTok := newTestServer(t, ag, st, "")

	// GET /sessions?all=1 lists both projects.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sessions?all=1", nil)
	req.Header.Set("Authorization", "Bearer "+uTok)
	unbound.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unbound GET /sessions?all=1 = %d", rec.Code)
	}
	var list []*schema.Session
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("unbound GET /sessions?all=1 len = %d, want 2", len(list))
	}

	// GET /sessions/{id} and /messages succeed for both projects.
	for _, path := range []string{"/sessions/sess-a", "/sessions/sess-b", "/sessions/sess-b/messages"} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+uTok)
		unbound.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("unbound GET %s = %d, want 200 (body=%s)", path, rec.Code, rec.Body.String())
		}
	}

	// POST /run succeeds against any project's session in unbound mode.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(`{"session_id":"sess-b","prompt":"hello"}`))
	req.Header.Set("Authorization", "Bearer "+uTok)
	unbound.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unbound POST /run = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	// Project-scoped server still enforces 403 isolation for foreign sessions.
	scoped, sTok := newTestServer(t, ag, st, "/proj-a")
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/sessions/sess-b", ""},
		{http.MethodPost, "/run", `{"session_id":"sess-b","prompt":"hello"}`},
	} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+sTok)
		scoped.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("scoped %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}
}

func TestTurnsAndItemsPaginationClamped(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "mine", ProjectDir: "/proj", TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}
	if err := st.BeginTurn("mine", "turn-1", "hi", "m", "p", "/proj"); err != nil {
		t.Fatal(err)
	}

	s, tok := newTestServer(t, &fakeAgent{}, st, "/proj")

	cases := []struct {
		path       string
		wantLimit  int
		wantOffset int
	}{
		{"/sessions/mine/turns?limit=99999&offset=-10", 200, 0},
		{"/sessions/mine/turns?limit=-5&offset=-1", 50, 0},
		{"/sessions/mine/turns?limit=0&offset=3", 50, 3},
		{"/sessions/mine/items?limit=99999&offset=-10", 200, 0},
		{"/sessions/mine/items?limit=-5&offset=-1", 100, 0},
		{"/sessions/mine/items?limit=0&offset=2", 100, 2},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200 (body=%s)", tc.path, rec.Code, rec.Body.String())
		}
		var page struct {
			Limit  int `json:"limit"`
			Offset int `json:"offset"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("GET %s decode: %v", tc.path, err)
		}
		if page.Limit != tc.wantLimit || page.Offset != tc.wantOffset {
			t.Errorf("GET %s -> limit=%d offset=%d, want limit=%d offset=%d",
				tc.path, page.Limit, page.Offset, tc.wantLimit, tc.wantOffset)
		}
	}
}

func TestPostBodyTooLargeErrorCode(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "mine", ProjectDir: "/proj", TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}
	s, tok := newTestServer(t, &fakeAgent{}, st, "/proj")
	huge := strings.Repeat("x", 1<<20+1024)
	for _, tc := range []struct{ path, body string }{
		{"/run", `{"session_id":"mine","prompt":"` + huge + `"}`},
		{"/sessions/mine/queue", `{"prompt":"` + huge + `"}`},
		{"/sessions/mine/pin", `{"pinned":true,"pad":"` + huge + `"}`},
		{"/sessions/mine/fork", `{"before_turn_id":"t","title":"` + huge + `"}`},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tok)
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s status = %d, want 400", tc.path, rec.Code)
		}
		var resp map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("POST %s decode: %v", tc.path, err)
		}
		if resp["error"] != "body_too_large" {
			t.Errorf("POST %s error = %q, want body_too_large", tc.path, resp["error"])
		}
	}
}

func TestLoadTokenRejectsOversizedFile(t *testing.T) {
	tmp := t.TempDir()
	tokPath := filepath.Join(tmp, "server.token")
	if err := os.WriteFile(tokPath, []byte(strings.Repeat("a", maxTokenFileBytes+64)), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(ServerDeps{TokenPath: tokPath})
	if _, err := s.loadToken(); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("loadToken oversized err = %v, want exceeds error", err)
	}
}

func TestLoadTokenRejectsSymlinkAndLeavesTargetUntouched(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink mode test skipped on windows")
	}
	tmp := t.TempDir()
	target := filepath.Join(tmp, "target.txt")
	wantContent := "original-target-content\n"
	if err := os.WriteFile(target, []byte(wantContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmp, "server.token")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("os.Symlink unavailable: %v", err)
	}

	s := New(ServerDeps{TokenPath: link})
	if _, err := s.loadToken(); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("loadToken symlink err = %v, want not a regular file error", err)
	}

	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o644 {
		t.Fatalf("symlink target mode mutated to %o, want 644", perm)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wantContent {
		t.Fatalf("symlink target contents mutated to %q, want %q", string(got), wantContent)
	}
}

func TestEmptySessionsAndQueueReturnJSONArray(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	s, tok := newTestServer(t, &fakeAgent{}, st, "/proj")

	// Empty store -> GET /sessions must return [] (not null).
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sessions", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /sessions status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if body := strings.TrimSpace(rec.Body.String()); body != "[]" {
			t.Fatalf("GET /sessions empty body = %q, want %q", body, "[]")
		}
	}

	// Session with zero queued items -> GET /sessions/{id}/queue must return [] (not null).
	if _, err := st.CreateSession(&schema.Session{ID: "empty-q", ProjectDir: "/proj", TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sessions/empty-q/queue", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /sessions/empty-q/queue status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if body := strings.TrimSpace(rec.Body.String()); body != "[]" {
			t.Fatalf("GET /sessions/empty-q/queue empty body = %q, want %q", body, "[]")
		}
	}
}

type streamingCancelRunner struct {
	canceledCh chan error
	closeOnEnd bool
	evs        chan schema.AgentEvent
}

func (r *streamingCancelRunner) RunSession(ctx context.Context, sessionID, prompt string) (<-chan schema.AgentEvent, error) {
	ch := make(chan schema.AgentEvent, 2)
	r.evs = ch
	ch <- schema.AgentEvent{Type: "text_delta", SessionID: sessionID, Text: "chunk-1"}
	go func() {
		<-ctx.Done()
		select {
		case r.canceledCh <- ctx.Err():
		default:
		}
		if r.closeOnEnd {
			close(ch)
		}
	}()
	return ch, nil
}

func TestServeContextCancelsActiveRunStreamImmediately(t *testing.T) {
	runner := &streamingCancelRunner{
		canceledCh: make(chan error, 1),
		closeOnEnd: true,
	}
	tokenPath := filepath.Join(t.TempDir(), "server-token")
	s := New(ServerDeps{Runner: runner, ProjectDir: "/proj", TokenPath: tokenPath})
	tok, err := s.loadToken()
	if err != nil {
		t.Fatalf("loadToken: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	srvCtx, srvCancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- s.ServeContext(srvCtx, ln)
	}()

	req, err := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/run",
		strings.NewReader(`{"session_id":"s-shut","prompt":"stream"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /run failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// Read the first NDJSON event to guarantee /run is actively streaming.
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() || !strings.Contains(sc.Text(), "chunk-1") {
		t.Fatalf("expected initial chunk-1 event, got %q (err=%v)", sc.Text(), sc.Err())
	}

	cancelStart := time.Now()
	srvCancel()

	select {
	case err := <-runner.canceledCh:
		if err == nil {
			t.Fatal("expected non-nil cancellation error on runner ctx")
		}
	case <-time.After(time.Second):
		t.Fatal("runner ctx was not cancelled promptly on ServeContext shutdown")
	}

	select {
	case err := <-serveErr:
		elapsed := time.Since(cancelStart)
		if err != nil {
			t.Fatalf("ServeContext returned error: %v", err)
		}
		if elapsed >= time.Second {
			t.Fatalf("ServeContext shutdown took %v, want < 1s", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeContext did not return promptly after cancellation")
	}
}

func TestHandleRunExitsPromptlyOnClientDisconnectWithStuckRunner(t *testing.T) {
	runner := &streamingCancelRunner{
		canceledCh: make(chan error, 1),
		closeOnEnd: false, // simulate a runner that does not close evs immediately
	}
	t.Cleanup(func() {
		if runner.evs != nil {
			close(runner.evs)
		}
	})

	tokenPath := filepath.Join(t.TempDir(), "server-token")
	s := New(ServerDeps{Runner: runner, ProjectDir: "/proj", TokenPath: tokenPath})
	tok, err := s.loadToken()
	if err != nil {
		t.Fatalf("loadToken: %v", err)
	}

	handlerDone := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		s.Handler().ServeHTTP(w, r)
	}))
	defer ts.Close()

	reqCtx, reqCancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, ts.URL+"/run",
		strings.NewReader(`{"session_id":"s-disc","prompt":"stream"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("POST /run failed: %v", err)
	}
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() || !strings.Contains(sc.Text(), "chunk-1") {
		t.Fatalf("expected initial chunk-1 event, got %q (err=%v)", sc.Text(), sc.Err())
	}

	// Disconnect client mid-stream while runner keeps evs open.
	discStart := time.Now()
	reqCancel()
	_ = resp.Body.Close()

	select {
	case <-handlerDone:
		if elapsed := time.Since(discStart); elapsed >= 500*time.Millisecond {
			t.Fatalf("handleRun took %v to exit after client disconnect, want < 500ms", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handleRun stayed blocked on open evs channel after client disconnect")
	}
}

func TestSameProjectDirCanonicalizesSymlinksAndRejectsOtherDir(t *testing.T) {
	tmp := t.TempDir()
	realProj := filepath.Join(tmp, "real-proj")
	otherProj := filepath.Join(tmp, "other-proj")
	if err := os.MkdirAll(realProj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherProj, 0o755); err != nil {
		t.Fatal(err)
	}
	linkProj := filepath.Join(tmp, "link-proj")
	if err := os.Symlink(realProj, linkProj); err != nil {
		t.Skipf("os.Symlink unavailable: %v", err)
	}

	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateSession(&schema.Session{ID: "s-real", ProjectDir: realProj, TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSession(&schema.Session{ID: "s-other", ProjectDir: otherProj, TimeCreated: nowMs(), TimeUpdated: nowMs()}); err != nil {
		t.Fatal(err)
	}

	// Server scoped to the symlinked alias must allow the real-path session and forbid otherProj.
	s, tok := newTestServer(t, &fakeAgent{}, st, linkProj)

	recOK := httptest.NewRecorder()
	reqOK := httptest.NewRequest(http.MethodGet, "/sessions/s-real", nil)
	reqOK.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("GET /sessions/s-real via symlink ProjectDir = %d, want 200 (body=%s)", recOK.Code, recOK.Body.String())
	}

	recForb := httptest.NewRecorder()
	reqForb := httptest.NewRequest(http.MethodGet, "/sessions/s-other", nil)
	reqForb.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(recForb, reqForb)
	if recForb.Code != http.StatusForbidden {
		t.Fatalf("GET /sessions/s-other = %d, want 403 (body=%s)", recForb.Code, recForb.Body.String())
	}
}

func TestHandleSessionSubDistinguishesNotFoundFromStoreError(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	s, tok := newTestServer(t, &fakeAgent{}, st, tmp)

	// Missing session ID returns 404 not_found.
	rec404 := httptest.NewRecorder()
	req404 := httptest.NewRequest(http.MethodGet, "/sessions/does-not-exist", nil)
	req404.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("missing session status = %d, want 404 (body=%s)", rec404.Code, rec404.Body.String())
	}
	var errResp map[string]string
	if err := json.Unmarshal(rec404.Body.Bytes(), &errResp); err != nil {
		t.Fatal(err)
	}
	if errResp["error"] != "not_found" {
		t.Fatalf("missing session error = %q, want not_found", errResp["error"])
	}

	// Closed store returns 500 session_lookup_failed instead of masking as 404.
	_ = st.Close()
	rec500 := httptest.NewRecorder()
	req500 := httptest.NewRequest(http.MethodGet, "/sessions/does-not-exist", nil)
	req500.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec500, req500)
	if rec500.Code != http.StatusInternalServerError {
		t.Fatalf("closed store status = %d, want 500 (body=%s)", rec500.Code, rec500.Body.String())
	}
	errResp = nil
	if err := json.Unmarshal(rec500.Body.Bytes(), &errResp); err != nil {
		t.Fatal(err)
	}
	if errResp["error"] != "session_lookup_failed" {
		t.Fatalf("closed store error = %q, want session_lookup_failed", errResp["error"])
	}
}
