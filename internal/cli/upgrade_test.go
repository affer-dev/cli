package cli

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
	wantPrefix := "afference/"
	if !strings.HasPrefix(gotUA, wantPrefix) || gotUA != "afference/"+Version {
		t.Fatalf("User-Agent = %q, want %q", gotUA, "afference/"+Version)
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

func TestCmdUpgradeHelpFlags(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		var out, errBuf bytes.Buffer
		c := &CLI{Stdout: &out, Stderr: &errBuf}
		code := c.cmdUpgrade([]string{flag})
		if code != ExitOK {
			t.Fatalf("cmdUpgrade(%q) = %d, want ExitOK (%d); stderr=%q", flag, code, ExitOK, errBuf.String())
		}
		if !strings.Contains(out.String(), "afference upgrade [--check] [--offline]") {
			t.Fatalf("cmdUpgrade(%q) stdout = %q, missing usage", flag, out.String())
		}
		if errBuf.Len() != 0 {
			t.Fatalf("cmdUpgrade(%q) unexpected stderr: %q", flag, errBuf.String())
		}
	}
}

func TestParseSemverAndCompareStrictPrereleaseAndBuild(t *testing.T) {
	if allDigits("") {
		t.Fatal("allDigits(\"\") must return false")
	}

	invalid := []string{
		"1.0.0-alpha..1",
		"1.0.0-.1",
		"1.0.0-1.",
		"1.0.0+",
		"1.0.0+build..1",
	}
	for _, v := range invalid {
		if _, ok := parseSemver(v); ok {
			t.Errorf("parseSemver(%q) = ok, want invalid", v)
		}
		if got := semverCompare(v, "1.0.0"); got != -2 {
			t.Errorf("semverCompare(%q, 1.0.0) = %d, want -2", v, got)
		}
	}

	valid := []struct {
		a, b string
		want int
	}{
		{"1.0.0-rc.1", "1.0.0", -1},
		{"1.0.0+build.1", "1.0.0", 0},
		{"1.0.0-2", "1.0.0-10", -1},
	}
	for _, tc := range valid {
		if got := semverCompare(tc.a, tc.b); got != tc.want {
			t.Errorf("semverCompare(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestCmdUpgradeHandlesBetaVersion(t *testing.T) {
	tag := "v1.2.3"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"` + tag + `"}`))
	}))
	defer srv.Close()
	old := githubAPIBase
	githubAPIBase = srv.URL
	defer func() { githubAPIBase = old }()

	// --check against a newer semver release
	{
		var out, errBuf bytes.Buffer
		c := &CLI{Stdout: &out, Stderr: &errBuf}
		code := c.cmdUpgrade([]string{"--check"})
		if code != ExitOK {
			t.Fatalf("cmdUpgrade(--check) = %d, want ExitOK; stderr=%q", code, errBuf.String())
		}
		want := "update available: " + Version + " -> 1.2.3"
		if !strings.Contains(out.String(), want) {
			t.Fatalf("cmdUpgrade(--check) stdout = %q, want %q", out.String(), want)
		}
	}

	// Default output (without --check) includes afference CLI name
	{
		var out, errBuf bytes.Buffer
		c := &CLI{Stdout: &out, Stderr: &errBuf}
		code := c.cmdUpgrade(nil)
		if code != ExitOK {
			t.Fatalf("cmdUpgrade(nil) = %d, want ExitOK; stderr=%q", code, errBuf.String())
		}
		want := "update available: afference " + Version + " -> 1.2.3"
		if !strings.Contains(out.String(), want) {
			t.Fatalf("cmdUpgrade(nil) stdout = %q, want %q", out.String(), want)
		}
	}

	// Identical tag reports up to date
	tag = "v" + Version
	{
		var out, errBuf bytes.Buffer
		c := &CLI{Stdout: &out, Stderr: &errBuf}
		code := c.cmdUpgrade([]string{"--check"})
		if code != ExitOK {
			t.Fatalf("cmdUpgrade(same) = %d, want ExitOK; stderr=%q", code, errBuf.String())
		}
		want := "afference " + Version + " is up to date"
		if !strings.Contains(out.String(), want) {
			t.Fatalf("cmdUpgrade(same) stdout = %q, want %q", out.String(), want)
		}
	}
}

func TestFetchLatestReleaseContextCancellationAbortsPromptly(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	old := githubAPIBase
	githubAPIBase = srv.URL
	defer func() { githubAPIBase = old }()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	start := time.Now()
	got := fetchLatestReleaseContext(ctx)
	elapsed := time.Since(start)

	if got != "" {
		t.Fatalf("fetchLatestReleaseContext(canceled) = %q, want empty", got)
	}
	if elapsed >= time.Second {
		t.Fatalf("context cancellation took %v, want < 1s", elapsed)
	}
}

func TestFetchLatestReleaseReusesKeepAliveConnection(t *testing.T) {
	var newConns atomic.Int32
	var reqCount atomic.Int32

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		switch n {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"rate limited","detail":"` + strings.Repeat("a", 512) + `"}`))
		case 2:
			_, _ = w.Write([]byte(`{"tag_name":"v3.1.4"}   ` + "\n"))
		default:
			_, _ = w.Write([]byte(`{"tag_name":"v3.1.5"}`))
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	old := githubAPIBase
	githubAPIBase = srv.URL
	defer func() { githubAPIBase = old }()

	ctx := context.Background()
	if got := fetchLatestReleaseContext(ctx); got != "" {
		t.Fatalf("call 1 (503) = %q, want empty", got)
	}
	if got := fetchLatestReleaseContext(ctx); got != "3.1.4" {
		t.Fatalf("call 2 (200) = %q, want 3.1.4", got)
	}
	if got := fetchLatestReleaseContext(ctx); got != "3.1.5" {
		t.Fatalf("call 3 (200) = %q, want 3.1.5", got)
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected 1 reused TCP connection across 3 requests (503 + 200 + 200), got %d", got)
	}
}
