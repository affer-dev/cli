package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFetchLatestReleaseUsesAFFERCLIRepoAndLimitsBody(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if strings.Contains(r.URL.Path, "/repos/affer-dev/affer/") {
			t.Errorf("old repository used: %s", r.URL.Path)
		}
		if strings.Contains(r.URL.Path, "/pad") {
			_, _ = w.Write([]byte(`{"tag_name":"v9.9.9","pad":"` + strings.Repeat("x", 200*1024) + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"tag_name":"v1.2.3"}`))
	}))
	defer srv.Close()
	old := githubAPIBase
	githubAPIBase = srv.URL
	defer func() { githubAPIBase = old }()

	if got := fetchLatestRelease(); got != "1.2.3" {
		t.Fatalf("latest = %q, want 1.2.3", got)
	}
	if !strings.HasPrefix(gotPath, "/repos/affer-dev/affer-cli/") {
		t.Fatalf("unexpected API path %q", gotPath)
	}

	// A response body beyond 64KB must not be decoded.
	githubAPIBase = srv.URL + "/pad"
	if got := fetchLatestRelease(); got != "" {
		t.Fatalf("oversized body decoded to %q, want empty", got)
	}
}

func TestFetchLatestReleaseSendsUserAgent(t *testing.T) {
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		_, _ = w.Write([]byte(`{"tag_name":"v2.0.0"}`))
	}))
	defer srv.Close()
	old := githubAPIBase
	githubAPIBase = srv.URL
	defer func() { githubAPIBase = old }()

	if got := fetchLatestRelease(); got != "2.0.0" {
		t.Fatalf("latest = %q, want 2.0.0", got)
	}
	wantPrefix := "affer/"
	if !strings.HasPrefix(gotUA, wantPrefix) || gotUA != "affer/"+Version {
		t.Fatalf("User-Agent = %q, want %q", gotUA, "affer/"+Version)
	}
}

func TestSemverCompareOverflowAndBigPrerelease(t *testing.T) {
	// Overflow-sized core version numbers must be treated as unparseable (-2).
	if got := semverCompare("99999999999999999999999999999.0.0", "1.0.0"); got != -2 {
		t.Fatalf("overflow core semverCompare = %d, want -2", got)
	}

	// Arbitrary-length numeric prerelease identifiers compare accurately without overflow.
	if got := semverCompare("1.0.0-99999999999999999999", "1.0.0-100000000000000000000"); got != -1 {
		t.Fatalf("big numeric prerelease compare = %d, want -1", got)
	}
	if got := semverCompare("1.0.0-100000000000000000000", "1.0.0-99999999999999999999"); got != 1 {
		t.Fatalf("big numeric prerelease reverse compare = %d, want 1", got)
	}
	if got := semverCompare("1.0.0-0042", "1.0.0-42"); got != 0 {
		t.Fatalf("leading-zero prerelease compare = %d, want 0", got)
	}
}
