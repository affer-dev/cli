package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

// A failing session lookup must not skip the /run ownership check.
func TestRunFailsClosedOnSessionLookupError(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close() // every query now errors
	ag := &fakeAgent{events: []schema.AgentEvent{{Type: "complete", Reason: schema.CompleteDone}}}
	s, tok := newTestServer(t, ag, st, "/proj")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(`{"session_id":"x","prompt":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s, want 500", rec.Code, rec.Body.String())
	}
}

func TestRunOversizedBodyReportsTooLarge(t *testing.T) {
	s, tok := newTestServer(t, &fakeAgent{}, nil, "/proj")
	huge := strings.Repeat("x", 1<<20+10)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(`{"session_id":"x","prompt":"`+huge+`"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "body_too_large") {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}
