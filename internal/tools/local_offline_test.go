package tools

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOfflineBlocksNetToolsBeforeDial(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body>should not be reached</body></html>"))
	}))
	defer srv.Close()

	t.Setenv("AFFER_SEARCH_ENDPOINT", srv.URL+"/search")
	reg := NewRegistry()
	ctx := &Context{Root: t.TempDir(), Offline: true}

	fetchRes := reg.Run(ctx, "fetch", `{"url":"`+srv.URL+`/page"}`)
	if !fetchRes.IsErr || !strings.Contains(fetchRes.Output, "blocked in offline mode") {
		t.Fatalf("expected offline error from fetch, got: %+v", fetchRes)
	}

	searchRes := reg.Run(ctx, "web_search", `{"query":"local llm inference"}`)
	if !searchRes.IsErr || !strings.Contains(searchRes.Output, "blocked in offline mode") {
		t.Fatalf("expected offline error from web_search, got: %+v", searchRes)
	}

	if hits.Load() != 0 {
		t.Fatalf("expected zero HTTP hits in offline mode, got %d", hits.Load())
	}
}
