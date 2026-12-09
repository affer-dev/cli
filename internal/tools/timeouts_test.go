package tools

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestToolTimeoutBounds(t *testing.T) {
	if bashDefaultTimeout != 60*time.Second {
		t.Fatalf("bashDefaultTimeout = %s, want 60s", bashDefaultTimeout)
	}
	if fetchDefaultTimeout > 30*time.Second || fetchMaxTimeout > 30*time.Second {
		t.Fatalf("fetch timeouts too high: default=%s max=%s", fetchDefaultTimeout, fetchMaxTimeout)
	}
	if walkTimeBudget >= 10*time.Second {
		t.Fatalf("walkTimeBudget = %s, want < 10s", walkTimeBudget)
	}
}

func TestBashTimeoutEnforcedAndPreservesPartialOutput(t *testing.T) {
	dir := t.TempDir()
	ctx := &Context{Root: dir}
	reg := NewRegistry()

	start := time.Now()
	res := reg.Run(ctx, "bash", `{"command":"printf 'PARTIAL_STDOUT_MARKER\\n'; sleep 5","timeout":200}`)
	elapsed := time.Since(start)

	if !res.IsErr {
		t.Fatalf("expected timeout error, got success: %q", res.Output)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("bash timeout took too long: %s", elapsed)
	}
	if !strings.Contains(res.Output, "PARTIAL_STDOUT_MARKER") {
		t.Fatalf("expected partial stdout to be preserved on timeout, got:\n%s", res.Output)
	}
	if !strings.Contains(strings.ToLower(res.Output), "timed out") {
		t.Fatalf("expected timed out notice, got:\n%s", res.Output)
	}
}

func TestFetchTimeoutEnforcedFast(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-done:
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
		_, _ = w.Write([]byte("too late"))
	}))
	defer func() {
		close(done)
		srv.Close()
	}()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	origAddr := testAllowedAddr
	origOverride := fetchTimeoutOverride
	testAllowedAddr = u.Host
	fetchTimeoutOverride = 120 * time.Millisecond
	defer func() {
		testAllowedAddr = origAddr
		fetchTimeoutOverride = origOverride
	}()

	ctx := &Context{Root: t.TempDir()}
	reg := NewRegistry()

	start := time.Now()
	res := reg.Run(ctx, "fetch", fmt.Sprintf(`{"url":%q,"format":"raw"}`, srv.URL+"/slow"))
	elapsed := time.Since(start)

	if !res.IsErr {
		t.Fatalf("expected fetch timeout error, got success: %q", res.Output)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("fetch timeout took too long: %s", elapsed)
	}
}
