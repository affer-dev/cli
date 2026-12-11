package tools

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestBlockedFetchHost(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.1.2.3", "::1", "0.0.0.0",
		"localhost", "foo.localhost",
		"169.254.169.254", "10.1.2.3", "172.16.0.1", "192.168.1.1",
		"fe80::1", "fc00::1",
		"fe80::1%eth0", "::1%1", "fc00::1%eth0",
	}
	for _, h := range blocked {
		if !blockedFetchHost(h) {
			t.Errorf("%q must be blocked", h)
		}
	}
	for _, h := range []string{"93.184.216.34", "8.8.8.8", "example.com", ""} {
		if blockedFetchHost(h) {
			t.Errorf("%q must not be blocked", h)
		}
	}
}

func TestFetchToolBlocksLoopback(t *testing.T) {
	ctx, _ := newTestCtx(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer ts.Close()
	for _, u := range []string{ts.URL, "http://localhost:8080/"} {
		res := run(t, ctx, "fetch", `{"url":"`+u+`"}`)
		if !res.IsErr || !strings.Contains(res.Output, "loopback, link-local, or private") {
			t.Errorf("%s must be blocked, got err=%v out=%q", u, res.IsErr, res.Output)
		}
	}
}

func TestFetchClientRedirectPolicy(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ts.Close()
	client := newFetchClient(2*time.Second, nil)

	req, _ := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err := client.CheckRedirect(req, []*http.Request{{URL: req.URL}}); !errors.Is(err, ErrBlockedFetchAddr) {
		t.Fatalf("redirect to loopback must be blocked, got %v", err)
	}

	ftpReq, _ := http.NewRequest(http.MethodGet, "ftp://example.com/x", nil)
	if err := client.CheckRedirect(ftpReq, nil); err == nil || !strings.Contains(err.Error(), "non-http(s)") {
		t.Fatalf("non-http redirect must be blocked, got %v", err)
	}

	var seen string
	cb := newFetchClient(2*time.Second, func(u string) error { seen = u; return nil })
	allow, _ := http.NewRequest(http.MethodGet, "https://example.com/ok", nil)
	if err := cb.CheckRedirect(allow, nil); err != nil {
		t.Fatalf("public redirect rejected: %v", err)
	}
	if seen != "https://example.com/ok" {
		t.Fatalf("permission callback not called, saw %q", seen)
	}

	via := make([]*http.Request, 5)
	if err := cb.CheckRedirect(allow, via); err == nil || !strings.Contains(err.Error(), "5 redirects") {
		t.Fatalf("redirect cap not enforced, got %v", err)
	}

	blockedCB := newFetchClient(2*time.Second, func(u string) error { return errors.New("deny rule") })
	if err := blockedCB.CheckRedirect(allow, nil); err == nil || !strings.Contains(err.Error(), "deny rule") {
		t.Fatalf("permission callback error not propagated, got %v", err)
	}
}

func TestFetchDialBlocksScopedPrivateIPv6(t *testing.T) {
	for _, addr := range []string{"[fe80::1%eth0]:80", "[::1%1]:80", "[fc00::1%eth0]:443"} {
		if err := fetchDialControl("tcp", addr, nil); !errors.Is(err, ErrBlockedFetchAddr) {
			t.Errorf("scoped private address %q bypassed dial guard: %v", addr, err)
		}
	}
}

func TestFetchCacheRechecksRedirectPermissions(t *testing.T) {
	ctx, _ := newTestCtx(t)
	url := "https://cache-policy.invalid/" + t.Name()
	fetchLRU.put("markdown|"+url, "previously permitted content", "text/plain", "https://blocked.invalid/final")
	ctx.CheckRedirect = func(target string) error { return errors.New("redirect is no longer allowed") }
	res := auditRun(t, ctx, "fetch", map[string]any{"url": url})
	if !res.IsErr || !strings.Contains(res.Output, "cached redirect blocked") || strings.Contains(res.Output, "previously permitted content") {
		t.Fatalf("cache bypassed changed redirect rules: %+v", res)
	}
}

func allowTestServer(t *testing.T, ts *httptest.Server) {
	t.Helper()
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse test server url: %v", err)
	}
	prev := testAllowedAddr
	testAllowedAddr = u.Host
	t.Cleanup(func() { testAllowedAddr = prev })
}

func TestWebSearchRegisteredAndValidation(t *testing.T) {
	reg := NewRegistry()
	if _, ok := reg.Get("web_search"); !ok {
		t.Fatal("web_search must be registered in NewRegistry()")
	}
	ctx, _ := newTestCtx(t)
	res := run(t, ctx, "web_search", `{"query":"   "}`)
	if !res.IsErr || !strings.Contains(res.Output, "query is required") {
		t.Fatalf("expected query required error, got %+v", res)
	}
}

func TestWebSearchJSONAndLimitClamping(t *testing.T) {
	var seenQ string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQ = r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/json")
		var items []string
		for i := 1; i <= 12; i++ {
			items = append(items, fmt.Sprintf(`{"title":"Item %d","url":"https://example.com/%d","snippet":"Snippet %d"}`, i, i, i))
		}
		_, _ = fmt.Fprintf(w, `{"results":[%s]}`, strings.Join(items, ","))
	}))
	defer ts.Close()
	allowTestServer(t, ts)
	t.Setenv("AFFER_SEARCH_ENDPOINT", ts.URL)

	ctx, _ := newTestCtx(t)
	// default limit = 5
	res := run(t, ctx, "web_search", `{"query":"golang context"}`)
	if res.IsErr {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	if seenQ != "golang context" {
		t.Fatalf("expected q=%q, got %q", "golang context", seenQ)
	}
	if !strings.Contains(res.Output, "5. [Item 5](https://example.com/5)") || strings.Contains(res.Output, "6. [Item 6]") {
		t.Fatalf("expected 5 results by default, got:\n%s", res.Output)
	}

	// limit clamped to 10
	res = run(t, ctx, "web_search", `{"query":"golang context","limit":50}`)
	if res.IsErr {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	if !strings.Contains(res.Output, "10. [Item 10](https://example.com/10)") || strings.Contains(res.Output, "11. [Item 11]") {
		t.Fatalf("expected limit clamped to 10, got:\n%s", res.Output)
	}

	// limit clamped to 1
	res = run(t, ctx, "web_search", `{"query":"golang context","limit":0}`)
	if res.IsErr {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	if !strings.Contains(res.Output, "1. [Item 1](https://example.com/1)") || strings.Contains(res.Output, "2. [Item 2]") {
		t.Fatalf("expected limit clamped to 1, got:\n%s", res.Output)
	}
}

func TestWebSearchDDGHTMLAndUddgUnwrapAndDomains(t *testing.T) {
	ddgHTML := `<!doctype html><html><body>
	<div class="result results_links">
		<a rel="nofollow" class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fpkg.go.dev%2Fnet%2Fhttp&amp;rut=123">net/http - <b>Go</b> Packages</a>
		<a class="result__snippet" href="#">Package <b>http</b> provides HTTP client and server implementations.</a>
	</div>
	<div class="result results_links">
		<a href="https://duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.org%2Fother" class="result__a">Other Site</a>
		<div class="result__snippet">Unrelated site snippet.</div>
	</div>
	<div class="result results_links">
		<a class="result-link" href="/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2Feffective_go">Effective Go</a>
		<td class="result-snippet">Tips for writing clear &amp; idiomatic Go code.</td>
	</div>
	</body></html>`

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(ddgHTML))
	}))
	defer ts.Close()
	allowTestServer(t, ts)
	t.Setenv("AFFER_SEARCH_ENDPOINT", ts.URL)

	ctx, _ := newTestCtx(t)
	// All results with uddg= unwrapped
	res := run(t, ctx, "web_search", `{"query":"go http"}`)
	if res.IsErr {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	for _, want := range []string{
		"1. [net/http - Go Packages](https://pkg.go.dev/net/http)",
		"Package http provides HTTP client and server implementations.",
		"2. [Other Site](https://example.org/other)",
		"3. [Effective Go](https://go.dev/doc/effective_go)",
		"Tips for writing clear & idiomatic Go code.",
	} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("missing %q in output:\n%s", want, res.Output)
		}
	}

	// Domain filtering with array (subdomains match go.dev -> pkg.go.dev and go.dev)
	res = run(t, ctx, "web_search", `{"query":"go http","domains":["go.dev"]}`)
	if res.IsErr {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	if !strings.Contains(res.Output, "https://pkg.go.dev/net/http") || !strings.Contains(res.Output, "https://go.dev/doc/effective_go") {
		t.Fatalf("expected go.dev and pkg.go.dev results, got:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "example.org") {
		t.Fatalf("example.org should be filtered out, got:\n%s", res.Output)
	}

	// Domain filtering with comma-separated string
	res = run(t, ctx, "web_search", `{"query":"go http","domains":"example.org, nonmatching.invalid"}`)
	if res.IsErr {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	if !strings.Contains(res.Output, "1. [Other Site](https://example.org/other)") || strings.Contains(res.Output, "go.dev") {
		t.Fatalf("expected only example.org, got:\n%s", res.Output)
	}
}

func TestWebSearchSSRFRedirectBlocking(t *testing.T) {
	// 1. Direct loopback endpoint without testAllowedAddr is blocked
	tsBlocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer tsBlocked.Close()
	t.Setenv("AFFER_SEARCH_ENDPOINT", tsBlocked.URL)
	ctx, _ := newTestCtx(t)
	res := run(t, ctx, "web_search", `{"query":"test"}`)
	if !res.IsErr || !strings.Contains(res.Output, "loopback, link-local, or private") {
		t.Fatalf("loopback endpoint must be blocked, got %+v", res)
	}

	// 2. Redirect to private/metadata IP is blocked
	var redirectTarget string
	tsRedirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget, http.StatusFound)
	}))
	defer tsRedirect.Close()
	allowTestServer(t, tsRedirect)
	t.Setenv("AFFER_SEARCH_ENDPOINT", tsRedirect.URL)

	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data",
		"http://localhost:8080/admin",
	} {
		redirectTarget = target
		res = run(t, ctx, "web_search", `{"query":"test"}`)
		if !res.IsErr || !strings.Contains(res.Output, "loopback, link-local, or private") {
			t.Fatalf("redirect to %s must be blocked, got %+v", target, res)
		}
	}

	// 3. ctx.CheckRedirect is honored on web_search
	redirectTarget = "https://denied.example/search"
	ctx.CheckRedirect = func(u string) error {
		if strings.Contains(u, "denied.example") {
			return errors.New("redirect denied by policy")
		}
		return nil
	}
	res = run(t, ctx, "web_search", `{"query":"test"}`)
	if !res.IsErr || !strings.Contains(res.Output, "redirect denied by policy") {
		t.Fatalf("ctx.CheckRedirect must block redirect, got %+v", res)
	}
}

func TestWebSearchBoundedByReplaySafeBytes(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		longSnippet := strings.Repeat("a", 3000)
		var items []string
		for i := 1; i <= 10; i++ {
			items = append(items, fmt.Sprintf(`{"title":"Title %d","url":"https://example.com/%d","snippet":"%s"}`, i, i, longSnippet))
		}
		_, _ = fmt.Fprintf(w, `{"results":[%s]}`, strings.Join(items, ","))
	}))
	defer ts.Close()
	allowTestServer(t, ts)
	t.Setenv("AFFER_SEARCH_ENDPOINT", ts.URL)

	ctx, _ := newTestCtx(t)
	res := run(t, ctx, "web_search", `{"query":"big","limit":10}`)
	if res.IsErr {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	if len(res.Output) > ReplaySafeBytes {
		t.Fatalf("web_search output %d bytes exceeds ReplaySafeBytes (%d)", len(res.Output), ReplaySafeBytes)
	}
}

func TestFetchUpgradedFormatsAndBoilerplateStripping(t *testing.T) {
	pageHTML := `<!doctype html>
<html>
<head><title>My &amp; Page Title</title><style>.x{color:red}</style></head>
<body>
  <header>Site Banner</header>
  <nav><a href="/home">Nav Home</a></nav>
  <aside>Sidebar Ad</aside>
  <svg viewBox="0 0 10 10"><path d="M0 0"/></svg>
  <script>console.log("secret-script")</script>
  <main>
    <h1>Main Heading</h1>
    <p>See <a href="https://example.com/docs">the docs</a> (updated) and inline <code>fmt.Println</code>.</p>
    <ul><li>First item</li><li>Second item</li></ul>
    <pre><code>func main() {}</code></pre>
  </main>
  <footer>Copyright 2026</footer>
</body>
</html>`

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(pageHTML))
	}))
	defer ts.Close()
	allowTestServer(t, ts)

	ctx, _ := newTestCtx(t)

	// 1. Default markdown format
	res := run(t, ctx, "fetch", fmt.Sprintf(`{"url":%q}`, ts.URL))
	if res.IsErr {
		t.Fatalf("markdown fetch failed: %s", res.Output)
	}
	for _, want := range []string{
		"Title: My & Page Title",
		"# Main Heading",
		"[the docs](https://example.com/docs)",
		"`fmt.Println`",
		"- First item",
		"```\nfunc main() {}\n```",
	} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("markdown output missing %q:\n%s", want, res.Output)
		}
	}
	for _, unwanted := range []string{"Site Banner", "Nav Home", "Sidebar Ad", "secret-script", "Copyright 2026", "color:red"} {
		if strings.Contains(res.Output, unwanted) {
			t.Fatalf("markdown output should have stripped %q:\n%s", unwanted, res.Output)
		}
	}

	// 2. Text format
	res = run(t, ctx, "fetch", fmt.Sprintf(`{"url":%q,"format":"text"}`, ts.URL))
	if res.IsErr {
		t.Fatalf("text fetch failed: %s", res.Output)
	}
	if !strings.Contains(res.Output, "Title: My & Page Title") ||
		!strings.Contains(res.Output, "Main Heading") ||
		!strings.Contains(res.Output, "See the docs (updated) and inline fmt.Println.") {
		t.Fatalf("unexpected text output:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "# Main Heading") || strings.Contains(res.Output, "[the docs]") || strings.Contains(res.Output, "Nav Home") {
		t.Fatalf("text output should not contain markdown syntax or boilerplate:\n%s", res.Output)
	}

	// 3. Raw format
	res = run(t, ctx, "fetch", fmt.Sprintf(`{"url":%q,"format":"raw"}`, ts.URL))
	if res.IsErr {
		t.Fatalf("raw fetch failed: %s", res.Output)
	}
	if !strings.Contains(res.Output, "<nav><a href=\"/home\">Nav Home</a></nav>") {
		t.Fatalf("raw output should preserve original HTML:\n%s", res.Output)
	}

	// 4. Invalid format
	res = run(t, ctx, "fetch", fmt.Sprintf(`{"url":%q,"format":"xml"}`, ts.URL))
	if !res.IsErr || !strings.Contains(res.Output, "invalid format") {
		t.Fatalf("expected invalid format error, got %+v", res)
	}
}

func TestBlockedFetchIPExpandedRanges(t *testing.T) {
	blocked := []string{
		"100.64.0.1",
		"100.100.100.200",
		"192.0.0.1",
		"198.18.0.1",
		"240.0.0.1",
		"255.255.255.255",
		"64:ff9b::169.254.169.254",
		"64:ff9b::100.100.100.200",
		"::ffff:100.64.0.1",
	}
	for _, s := range blocked {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("failed to parse test IP %q", s)
		}
		if !blockedFetchIP(ip) {
			t.Errorf("blockedFetchIP(%q) = false, want true", s)
		}
	}

	allowed := []string{
		"1.1.1.1",
		"93.184.216.34",
		"2606:2800:220:1:248:1893:25c8:1946",
	}
	for _, s := range allowed {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("failed to parse test IP %q", s)
		}
		if blockedFetchIP(ip) {
			t.Errorf("blockedFetchIP(%q) = true, want false", s)
		}
	}
}

func TestBlockedFetchHostMetadataAndInternal(t *testing.T) {
	for _, h := range []string{
		"metadata.google.internal",
		"METADATA.GOOGLE.INTERNAL.",
		"sub.metadata.google.internal",
		"metadata.goog",
		"host.docker.internal",
		"foo.host.docker.internal",
	} {
		if !blockedFetchHost(h) {
			t.Errorf("blockedFetchHost(%q) = false, want true", h)
		}
	}
}

func TestFetchClientReusesSharedTransport(t *testing.T) {
	c1 := newFetchClient(5*time.Second, nil)
	c2 := newFetchClient(10*time.Second, nil)
	if c1.Transport != sharedFetchTransport || c2.Transport != sharedFetchTransport {
		t.Fatalf("expected newFetchClient to reuse sharedFetchTransport")
	}
	if c1.Timeout != 5*time.Second || c2.Timeout != 10*time.Second {
		t.Fatalf("unexpected timeouts: c1=%v c2=%v", c1.Timeout, c2.Timeout)
	}
}

func TestFetchCacheByteCapAndConcurrentRace(t *testing.T) {
	c := &fetchCache{
		entries:       map[string]fetchEntry{},
		maxEntries:    64,
		maxBytes:      1024,
		maxEntryBytes: 512,
	}

	// Single entry larger than maxEntryBytes must be skipped.
	c.put("too-big", strings.Repeat("a", 600), "")
	if _, _, _, ok := c.get("too-big"); ok {
		t.Fatal("oversized entry should not be cached")
	}
	if c.totalBytes != 0 {
		t.Fatalf("totalBytes = %d, want 0", c.totalBytes)
	}

	// Insert three 400-byte entries; maxBytes=1024 should evict oldest so <= 1024.
	c.put("k1", strings.Repeat("1", 400), "")
	c.put("k2", strings.Repeat("2", 400), "")
	c.put("k3", strings.Repeat("3", 400), "")

	if _, _, _, ok := c.get("k1"); ok {
		t.Fatal("oldest entry k1 should have been evicted by byte cap")
	}
	if _, _, _, ok := c.get("k2"); !ok {
		t.Fatal("k2 should remain cached")
	}
	if _, _, _, ok := c.get("k3"); !ok {
		t.Fatal("k3 should remain cached")
	}
	if c.totalBytes > c.maxBytes {
		t.Fatalf("totalBytes = %d exceeds maxBytes = %d", c.totalBytes, c.maxBytes)
	}

	// Overwriting k2 with a smaller value updates totalBytes accurately.
	c.put("k2", "tiny", "")
	wantBytes := fetchEntrySize("k2", "tiny", "", nil) + fetchEntrySize("k3", strings.Repeat("3", 400), "", nil)
	if c.totalBytes != wantBytes {
		t.Fatalf("totalBytes after overwrite = %d, want %d", c.totalBytes, wantBytes)
	}

	// Concurrent get/put under -race must keep totalBytes consistent and <= maxBytes.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				key := fmt.Sprintf("g%d-k%d", id, i%10)
				c.put(key, strings.Repeat("z", 120+(i%50)), "text/plain")
				c.get(key)
			}
		}(g)
	}
	wg.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()
	sum := 0
	for _, e := range c.entries {
		sum += e.size
	}
	if c.totalBytes != sum {
		t.Fatalf("totalBytes drift: totalBytes=%d sum(entries)=%d", c.totalBytes, sum)
	}
	if c.totalBytes > c.maxBytes {
		t.Fatalf("totalBytes=%d exceeds maxBytes=%d after concurrent puts", c.totalBytes, c.maxBytes)
	}
}

func TestBlockedFetchSSRFZeroNetAndLocalNAT64(t *testing.T) {
	blocked := []string{
		"0.0.0.1",
		"0.127.0.1",
		"[::ffff:0.0.0.1]",
		"64:ff9b:1::1",
	}
	for _, h := range blocked {
		if !blockedFetchHost(h) {
			t.Errorf("blockedFetchHost(%q) = false, want true", h)
		}
		addr, ok := parseFetchAddr(h)
		if !ok {
			t.Fatalf("parseFetchAddr(%q) failed", h)
		}
		if !blockedFetchAddr(addr) {
			t.Errorf("blockedFetchAddr(%q) = false, want true", h)
		}
		dialTarget := h + ":80"
		if strings.Contains(h, ":") && !strings.HasPrefix(h, "[") {
			dialTarget = "[" + h + "]:80"
		}
		if err := fetchDialControl("tcp", dialTarget, nil); !errors.Is(err, ErrBlockedFetchAddr) {
			t.Errorf("fetchDialControl(%q) = %v, want ErrBlockedFetchAddr", dialTarget, err)
		}
	}

	// Public IPs remain allowed.
	pub := netip.MustParseAddr("93.184.216.34")
	if blockedFetchHost("93.184.216.34") || blockedFetchAddr(pub) {
		t.Fatal("public IP 93.184.216.34 was unexpectedly blocked")
	}
	if err := fetchDialControl("tcp", "93.184.216.34:443", nil); err != nil {
		t.Fatalf("fetchDialControl(93.184.216.34:443) = %v, want nil", err)
	}
}

func TestWebSearchUTF8SafeTruncation(t *testing.T) {
	// Construct an HTML search response whose total length exceeds fetchMaxBytes
	// and places a 4-byte UTF-8 rune ("🚀") right across the fetchMaxBytes cut.
	prefix := `<html><body><a class="result__a" href="https://example.com/1">Title</a><a class="result__snippet">`
	// Pad so a 4-byte rune straddles fetchMaxBytes.
	padLen := fetchMaxBytes - len(prefix) - 2
	body := prefix + strings.Repeat("a", padLen) + "🚀tail</a></body></html>"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()
	allowTestServer(t, ts)
	t.Setenv("AFFER_SEARCH_ENDPOINT", ts.URL)

	ctx, _ := newTestCtx(t)
	res := run(t, ctx, "web_search", `{"query":"utf8"}`)
	if res.IsErr {
		t.Fatalf("web_search unexpected error: %s", res.Output)
	}
	if !utf8.ValidString(res.Output) {
		t.Fatalf("web_search output is not valid UTF-8")
	}
}

func TestFetchCacheEvictionOverwriteAndExpirationClearsOrderSlots(t *testing.T) {
	c := &fetchCache{maxEntries: 2, maxBytes: 1024, maxEntryBytes: 512}
	c.put("k1", "v1", "text/plain")
	c.put("k2", "v2", "text/plain")
	// Overwrite k1 and verify order & entry invariants.
	c.put("k1", "v1-new", "text/plain")
	if got, _, _, ok := c.get("k1"); !ok || got != "v1-new" {
		t.Fatalf("get(k1) = (%q, %v), want (v1-new, true)", got, ok)
	}
	// Evict oldest (k2) by inserting k3.
	c.put("k3", "v3", "text/plain")
	if _, _, _, ok := c.get("k2"); ok {
		t.Fatal("k2 should have been evicted")
	}
	// Expire k1 and trigger sweepExpiredLocked via put.
	c.mu.Lock()
	e := c.entries["k1"]
	e.stamp = time.Now().Add(-fetchCacheTTL - time.Second)
	c.entries["k1"] = e
	c.mu.Unlock()

	c.put("k4", "v4", "text/plain")
	if _, _, _, ok := c.get("k1"); ok {
		t.Fatal("expired k1 should have been swept")
	}
	// Verify backing array slots beyond len(c.order) are zeroed.
	c.mu.Lock()
	full := c.order[:cap(c.order)]
	for i := len(c.order); i < len(full); i++ {
		if full[i] != "" {
			c.mu.Unlock()
			t.Fatalf("backing array slot %d retained evicted key %q", i, full[i])
		}
	}
	c.mu.Unlock()
}

func TestFetch404FollowedBy200ReusesKeepAliveConn(t *testing.T) {
	if sharedFetchTransport.TLSClientConfig == nil || sharedFetchTransport.TLSClientConfig.ClientSessionCache == nil {
		t.Fatal("sharedFetchTransport missing TLS ClientSessionCache")
	}

	var newConns atomic.Int32
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("resource not found: detailed error body\n"))
		case "/ok":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("hello keep-alive"))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	ts.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	ts.Start()
	defer ts.Close()
	allowTestServer(t, ts)

	ctx, _ := newTestCtx(t)
	res404 := run(t, ctx, "fetch", fmt.Sprintf(`{"url":%q,"format":"raw"}`, ts.URL+"/missing"))
	if !res404.IsErr || !strings.Contains(res404.Output, "HTTP 404") {
		t.Fatalf("first fetch = (err=%v, out=%q), want HTTP 404 error", res404.IsErr, res404.Output)
	}

	res200 := run(t, ctx, "fetch", fmt.Sprintf(`{"url":%q,"format":"raw"}`, ts.URL+"/ok"))
	if res200.IsErr || !strings.Contains(res200.Output, "hello keep-alive") {
		t.Fatalf("second fetch = (err=%v, out=%q), want hello keep-alive", res200.IsErr, res200.Output)
	}

	if got := newConns.Load(); got != 1 {
		t.Fatalf("opened %d TCP connections across 404 + 200 fetch calls, want 1 (keep-alive reuse)", got)
	}
}
