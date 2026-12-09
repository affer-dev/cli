package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/affer-dev/affer/internal/version"
)

const (
	fetchMaxBytes           = 5 * 1024 * 1024
	fetchDefaultTimeout     = 20 * time.Second
	fetchMaxTimeout         = 30 * time.Second
	fetchConnectTimeout     = 10 * time.Second
	fetchHeaderTimeout      = 15 * time.Second
	fetchCacheTTL           = 15 * time.Minute
	fetchCacheMax           = 64
	fetchCacheMaxBytes      = 16 * 1024 * 1024
	fetchCacheMaxEntryBytes = 2 * 1024 * 1024
	fetchUA                 = "affer/" + version.Version
	defaultSearchEndpoint   = "https://html.duckduckgo.com/html/"
)

// testAllowedAddr is set only in unit tests to permit dialing a specific
// httptest.Server host:port while keeping all other loopback/private/link-local
// addresses blocked.
var (
	testAllowedAddr      string
	fetchTimeoutOverride time.Duration
)

// ErrBlockedFetchAddr is returned when a fetch target is, or resolves to, a
// loopback, link-local, or private address. The fetch tool never talks to
// those by default: they host local services and cloud metadata endpoints.
var ErrBlockedFetchAddr = errors.New("fetch: target address is loopback, link-local, or private")

// fetchCache is a byte- and count-bounded LRU with TTL.
type fetchCache struct {
	mu            sync.Mutex
	entries       map[string]fetchEntry
	order         []string
	totalBytes    int
	maxEntries    int // optional override for tests; defaults to fetchCacheMax
	maxBytes      int // optional override for tests; defaults to fetchCacheMaxBytes
	maxEntryBytes int // optional override for tests; defaults to fetchCacheMaxEntryBytes
}

type fetchEntry struct {
	body      string
	mime      string
	stamp     time.Time
	redirects []string
	size      int
}

var fetchLRU = &fetchCache{entries: map[string]fetchEntry{}}

func fetchEntrySize(key, body, mime string, redirects []string) int {
	sz := len(key) + len(body) + len(mime)
	for _, r := range redirects {
		sz += len(r)
	}
	return sz
}

func (c *fetchCache) limits() (maxEntries, maxBytes, maxEntryBytes int) {
	maxEntries = c.maxEntries
	if maxEntries <= 0 {
		maxEntries = fetchCacheMax
	}
	maxBytes = c.maxBytes
	if maxBytes <= 0 {
		maxBytes = fetchCacheMaxBytes
	}
	maxEntryBytes = c.maxEntryBytes
	if maxEntryBytes <= 0 {
		maxEntryBytes = fetchCacheMaxEntryBytes
	}
	return maxEntries, maxBytes, maxEntryBytes
}

func (c *fetchCache) deleteEntryLocked(key string) {
	if e, ok := c.entries[key]; ok {
		c.totalBytes -= e.size
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
		delete(c.entries, key)
	}
}

func (c *fetchCache) removeOrderKeyLocked(key string) {
	for i, k := range c.order {
		if k == key {
			copy(c.order[i:], c.order[i+1:])
			c.order[len(c.order)-1] = ""
			c.order = c.order[:len(c.order)-1]
			return
		}
	}
}

func (c *fetchCache) sweepExpiredLocked() {
	kept := c.order[:0]
	for _, k := range c.order {
		e, ok := c.entries[k]
		if !ok || time.Since(e.stamp) > fetchCacheTTL {
			c.deleteEntryLocked(k)
			continue
		}
		kept = append(kept, k)
	}
	clear(c.order[len(kept):])
	c.order = kept
}

func (c *fetchCache) get(key string) (string, string, []string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || time.Since(e.stamp) > fetchCacheTTL {
		c.deleteEntryLocked(key)
		c.removeOrderKeyLocked(key)
		return "", "", nil, false
	}
	c.removeOrderKeyLocked(key)
	c.order = append(c.order, key)
	return e.body, e.mime, append([]string(nil), e.redirects...), true
}

func (c *fetchCache) put(key, body, mime string, redirects ...string) {
	sz := fetchEntrySize(key, body, mime, redirects)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]fetchEntry{}
	}
	c.sweepExpiredLocked()
	c.deleteEntryLocked(key)
	c.removeOrderKeyLocked(key)
	maxEntries, maxBytes, maxEntryBytes := c.limits()
	if sz > maxEntryBytes || sz > maxBytes {
		return
	}
	c.entries[key] = fetchEntry{
		body:      body,
		mime:      mime,
		stamp:     time.Now(),
		redirects: append([]string(nil), redirects...),
		size:      sz,
	}
	c.totalBytes += sz
	c.order = append(c.order, key)
	for (len(c.entries) > maxEntries || c.totalBytes > maxBytes) && len(c.order) > 0 {
		oldest := c.order[0]
		c.order[0] = ""
		c.order = c.order[1:]
		c.deleteEntryLocked(oldest)
	}
}

var (
	reTitle         = regexp.MustCompile(`(?is)<title\b[^>]*>(.*?)</title>`)
	reComment       = regexp.MustCompile(`(?s)<!--.*?-->`)
	reSelfSVG       = regexp.MustCompile(`(?is)<svg\b[^>]*/>`)
	reTag           = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpaces        = regexp.MustCompile(`\n{3,}`)
	reMarkdownPunct = regexp.MustCompile(`[*_#>\[\]()]`)
	reMultiSpace    = regexp.MustCompile(`[ \t\r\n]+`)
	reLink          = regexp.MustCompile(`(?is)<a\s[^>]*href\s*=\s*["']([^"']*)["'][^>]*>(.*?)</a>`)
	reBold          = regexp.MustCompile(`(?is)<(?:b|strong)\b[^>]*>(.*?)</(?:b|strong)>`)
	reItalic        = regexp.MustCompile(`(?is)<(?:i|em)\b[^>]*>(.*?)</(?:i|em)>`)
	rePre           = regexp.MustCompile(`(?is)<pre\b[^>]*>(.*?)</pre>`)
	reCode          = regexp.MustCompile(`(?is)<code\b[^>]*>(.*?)</code>`)
	reListItem      = regexp.MustCompile(`(?is)<li\b[^>]*>(.*?)</li>`)
	reListEnd       = regexp.MustCompile(`(?is)</(ul|ol)>`)
	reBreak         = regexp.MustCompile(`(?is)<br\s*/?>`)
	reBlockEnd      = regexp.MustCompile(`(?is)</(p|div|section|article|blockquote|tr|table)>`)
	reHeadingTags   = func() []*regexp.Regexp {
		out := make([]*regexp.Regexp, 6)
		for i := range out {
			tag := fmt.Sprintf("h%d", i+1)
			out[i] = regexp.MustCompile(`(?is)<` + tag + `\b[^>]*>(.*?)</` + tag + `>`)
		}
		return out
	}()
	reStripBlocks = func() []*regexp.Regexp {
		tags := []string{"script", "style", "nav", "footer", "aside", "header", "svg", "title"}
		out := make([]*regexp.Regexp, len(tags))
		for i, t := range tags {
			out[i] = regexp.MustCompile(`(?is)<` + t + `\b[^>]*>.*?</` + t + `>`)
		}
		return out
	}()

	reAnchorTag  = regexp.MustCompile(`(?is)<a\b([^>]*)>(.*?)</a>`)
	reHrefAttr   = regexp.MustCompile(`(?is)\bhref\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
	reClassAttr  = regexp.MustCompile(`(?is)\bclass\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	reDDGSnippet = regexp.MustCompile(`(?is)<(?:a|div|td|span)\b[^>]*\bclass\s*=\s*["'][^"']*(?:result__snippet|result-snippet)[^"']*["'][^>]*>(.*?)</(?:a|div|td|span)>`)
)

func extractHTMLTitle(html string) string {
	m := reTitle.FindStringSubmatch(html)
	if len(m) < 2 {
		return ""
	}
	t := reTag.ReplaceAllString(m[1], "")
	t = stdhtml.UnescapeString(t)
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(t, " "))
}

func stripHTMLBoilerplate(html string) string {
	s := reComment.ReplaceAllString(html, "")
	s = reSelfSVG.ReplaceAllString(s, "")
	for _, re := range reStripBlocks {
		s = re.ReplaceAllString(s, "")
	}
	return s
}

// htmlToMarkdown converts HTML to clean Markdown, stripping boilerplate tags
// and preserving headings, links, lists, and pre/code blocks.
func htmlToMarkdown(html string) string {
	return convertHTML(html, true)
}

// htmlToText converts HTML to clean plain text without Markdown syntax.
func htmlToText(html string) string {
	return convertHTML(html, false)
}

func convertHTML(html string, asMarkdown bool) string {
	s := stripHTMLBoilerplate(html)
	// headings (h6..h1)
	for i := len(reHeadingTags) - 1; i >= 0; i-- {
		re := reHeadingTags[i]
		prefix := ""
		if asMarkdown {
			prefix = strings.Repeat("#", i+1) + " "
		}
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			inner := reTag.ReplaceAllString(re.FindStringSubmatch(m)[1], "")
			return "\n\n" + prefix + strings.TrimSpace(inner) + "\n\n"
		})
	}
	// pre blocks before inline code so <pre><code>...</code></pre> does not double-wrap backticks
	s = rePre.ReplaceAllStringFunc(s, func(m string) string {
		inner := rePre.FindStringSubmatch(m)[1]
		inner = reTag.ReplaceAllString(inner, "")
		inner = strings.Trim(inner, "\r\n")
		if asMarkdown {
			return "\n\n```\n" + inner + "\n```\n\n"
		}
		return "\n\n" + inner + "\n\n"
	})
	s = reCode.ReplaceAllStringFunc(s, func(m string) string {
		inner := reTag.ReplaceAllString(reCode.FindStringSubmatch(m)[1], "")
		if asMarkdown {
			return "`" + inner + "`"
		}
		return inner
	})
	// links
	if asMarkdown {
		s = reLink.ReplaceAllStringFunc(s, func(m string) string {
			sub := reLink.FindStringSubmatch(m)
			href := strings.TrimSpace(sub[1])
			text := strings.TrimSpace(reTag.ReplaceAllString(sub[2], ""))
			if text == "" {
				text = href
			}
			if href == "" || strings.HasPrefix(strings.ToLower(href), "javascript:") {
				return text
			}
			return "[" + text + "](" + href + ")"
		})
	} else {
		s = reLink.ReplaceAllString(s, "$2")
	}
	// bold / italic
	if asMarkdown {
		s = reBold.ReplaceAllString(s, "**$1**")
		s = reItalic.ReplaceAllString(s, "_$1_")
	}
	// list items and blocks
	s = reListItem.ReplaceAllStringFunc(s, func(m string) string {
		inner := strings.TrimSpace(reListItem.FindStringSubmatch(m)[1])
		return "- " + inner + "\n"
	})
	s = reListEnd.ReplaceAllString(s, "\n\n")
	s = reBreak.ReplaceAllString(s, "\n")
	s = reBlockEnd.ReplaceAllString(s, "\n\n")
	s = reTag.ReplaceAllString(s, "")
	s = stdhtml.UnescapeString(s)
	s = reSpaces.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

var (
	blockedFetchPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),      // "This network" (RFC 1122; routes to loopback on Linux)
		netip.MustParsePrefix("100.64.0.0/10"),  // CGNAT (Tailscale, Alibaba Cloud metadata 100.100.100.200)
		netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
		netip.MustParsePrefix("198.18.0.0/15"),  // Benchmarking
		netip.MustParsePrefix("240.0.0.0/4"),    // Reserved & limited broadcast (255.255.255.255)
		netip.MustParsePrefix("64:ff9b:1::/48"), // Local-use NAT64 (RFC 8215)
	}
	nat64WellKnownPrefix = netip.MustParsePrefix("64:ff9b::/96")
	blockedInternalHosts = []string{
		"localhost",
		"metadata.google.internal",
		"metadata.goog",
		"host.docker.internal",
	}
)

func blockedFetchAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() || addr.IsPrivate() {
		return true
	}
	for _, pfx := range blockedFetchPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	if addr.Is6() && nat64WellKnownPrefix.Contains(addr) {
		b := addr.As16()
		v4 := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		return blockedFetchAddr(v4)
	}
	return false
}

func blockedFetchIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	return blockedFetchAddr(addr)
}

func blockedFetchHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	for _, blocked := range blockedInternalHosts {
		if h == blocked || strings.HasSuffix(h, "."+blocked) {
			return true
		}
	}
	if addr, ok := parseFetchAddr(h); ok {
		return blockedFetchAddr(addr)
	}
	return false
}

func blockedFetchURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	if testAllowedAddr != "" && u.Host == testAllowedAddr {
		return false
	}
	return blockedFetchHost(u.Hostname())
}

// fetchDialControl rejects connections to blocked IPs after DNS resolution.
func fetchDialControl(network, address string, _ syscall.RawConn) error {
	if testAllowedAddr != "" && address == testAllowedAddr {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	if addr, ok := parseFetchAddr(host); ok && blockedFetchAddr(addr) {
		return ErrBlockedFetchAddr
	}
	return nil
}

func parseFetchAddr(host string) (netip.Addr, bool) {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if i := strings.IndexByte(h, '%'); i >= 0 {
		h = h[:i]
	}
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr, true
}

// newFetchClient builds the fetch HTTP client: a dialer-level SSRF guard plus
// a redirect policy that re-validates scheme, host, and permission rules on
// every hop (at most 5).
func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

var sharedFetchTransport = &http.Transport{
	DialContext: (&net.Dialer{
		Timeout:   fetchConnectTimeout,
		KeepAlive: 30 * time.Second,
		Control:   fetchDialControl,
	}).DialContext,
	TLSHandshakeTimeout:   fetchConnectTimeout,
	ResponseHeaderTimeout: fetchHeaderTimeout,
	MaxIdleConns:          32,
	MaxIdleConnsPerHost:   8,
	IdleConnTimeout:       60 * time.Second,
	ForceAttemptHTTP2:     true,
}

func newFetchClient(timeout time.Duration, checkRedirect func(string) error) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: sharedFetchTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("stopped after 5 redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to non-http(s) scheme %q", req.URL.Scheme)
			}
			if blockedFetchURL(req.URL) {
				return ErrBlockedFetchAddr
			}
			if checkRedirect != nil {
				if err := checkRedirect(req.URL.String()); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func registerFetch(r *Registry) {
	r.add(Def{
		Name: "fetch",
		Description: "Fetch a web page or HTTP resource over HTTP/HTTPS (5MB cap, 15m cache, SSRF-protected). " +
			"Strips boilerplate (<nav>, <footer>, <aside>, <header>, <svg>, <script>, <style>) and extracts the HTML <title>. " +
			"Examples:\n" +
			`  {"url": "https://go.dev/doc/effective_go"}` + "\n" +
			`  {"url": "https://example.com/api/data.json", "format": "raw", "timeout_s": 10}` + "\n" +
			"Return shape: \"HTTP <status> (<content-type>)\\n[Title: <title>\\n\\n]<body content>\".",
		Params: objSchema(map[string]any{
			"url":       strP("HTTP or HTTPS URL to fetch (loopback, private, and link-local addresses are blocked)."),
			"format":    map[string]any{"type": "string", "enum": []any{"markdown", "text", "raw"}, "description": "Output format: \"markdown\" (default, converts HTML to clean Markdown), \"text\" (plain text), or \"raw\" (unmodified response body)."},
			"timeout_s": map[string]any{"type": "integer", "description": "Request timeout in seconds, 1..30 (default 20)."},
		}, "url"),
	}, func(ctx *Context, args map[string]any) Result {
		if ctx != nil && ctx.Offline {
			return Result{IsErr: true, Output: "fetch: blocked in offline mode"}
		}
		rawURL := strings.TrimSpace(argStr(args, "url"))
		format := strings.ToLower(strings.TrimSpace(argStr(args, "format")))
		if format == "" {
			format = "markdown"
		}
		switch format {
		case "markdown", "text", "raw", "html":
		default:
			return Result{IsErr: true, Output: fmt.Sprintf("fetch: invalid format %q (expected markdown, text, or raw)", format)}
		}
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return Result{IsErr: true, Output: "fetch: invalid URL (only http/https URLs with a host are allowed)"}
		}
		if blockedFetchURL(u) {
			return Result{IsErr: true, Output: ErrBlockedFetchAddr.Error()}
		}
		timeout := fetchDefaultTimeout
		if v, ok := argInt(args, "timeout_s"); ok && v >= 1 {
			timeout = minDuration(time.Duration(v)*time.Second, fetchMaxTimeout)
		}
		if fetchTimeoutOverride > 0 {
			timeout = fetchTimeoutOverride
		}
		key := format + "|" + rawURL
		if body, _, redirects, ok := fetchLRU.get(key); ok {
			for _, target := range redirects {
				if ctx != nil && ctx.CheckRedirect != nil {
					if err := ctx.CheckRedirect(target); err != nil {
						return Result{IsErr: true, Output: "cached redirect blocked: " + err.Error()}
					}
				}
			}
			return Result{Output: fmt.Sprintf("[cached]\n%s", body)}
		}
		cctx, cancel := context.WithTimeout(ctx.GoContext(), timeout)
		defer cancel()
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return Result{IsErr: true, Output: "fetch: request build error: " + err.Error()}
		}
		req.Header.Set("User-Agent", fetchUA)
		req.Header.Set("Accept", "text/html,application/json,text/plain,*/*")
		var redirects []string
		client := newFetchClient(timeout, func(target string) error {
			if ctx != nil && ctx.CheckRedirect != nil {
				if err := ctx.CheckRedirect(target); err != nil {
					return err
				}
			}
			redirects = append(redirects, target)
			return nil
		})
		resp, err := client.Do(req)
		if err != nil {
			return Result{IsErr: true, Output: "fetch: " + err.Error()}
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return Result{IsErr: true, Output: fmt.Sprintf("fetch: HTTP %d (%s) from %s", resp.StatusCode, http.StatusText(resp.StatusCode), rawURL)}
		}
		limited := io.LimitReader(resp.Body, fetchMaxBytes+1)
		data, err := io.ReadAll(limited)
		if err != nil {
			return Result{IsErr: true, Output: "fetch: read error: " + err.Error()}
		}
		body := string(data)
		truncatedNote := ""
		if len(data) > fetchMaxBytes {
			body = utf8Prefix(body, fetchMaxBytes)
			truncatedNote = "\n[content truncated at 5MB]"
		}
		ct := resp.Header.Get("Content-Type")
		isHTML := strings.Contains(strings.ToLower(ct), "html") || looksLikeHTML(body)
		title := ""
		switch format {
		case "raw", "html":
			// unmodified body
		case "text":
			if isHTML {
				title = extractHTMLTitle(body)
				body = htmlToText(body)
			}
		default: // markdown
			if isHTML {
				title = extractHTMLTitle(body)
				body = htmlToMarkdown(body)
			}
		}
		var header strings.Builder
		fmt.Fprintf(&header, "HTTP %d (%s)", resp.StatusCode, ct)
		if title != "" {
			fmt.Fprintf(&header, "\nTitle: %s\n", title)
		}
		out := fmt.Sprintf("%s\n%s%s", header.String(), body, truncatedNote)
		fetchLRU.put(key, out, "", redirects...)
		return Result{Output: out}
	})

	registerWebSearch(r)
}

func looksLikeHTML(s string) bool {
	trimmed := strings.TrimSpace(utf8Prefix(s, 512))
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "<!doctype html") ||
		strings.HasPrefix(lower, "<html") ||
		strings.Contains(lower, "<head") ||
		strings.Contains(lower, "<body")
}

type searchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

func registerWebSearch(r *Registry) {
	r.add(Def{
		Name: "web_search",
		Description: "Search the web and return compact numbered Markdown results (title, URL, and snippet). " +
			"Uses DuckDuckGo HTML search by default, or AFFER_SEARCH_ENDPOINT if configured. SSRF-protected.\n" +
			"Examples:\n" +
			`  {"query": "golang io.LimitReader example"}` + "\n" +
			`  {"query": "http.NewRequestWithContext", "limit": 3, "domains": ["pkg.go.dev", "go.dev"]}` + "\n" +
			"Return shape:\n" +
			"  1. [Result Title](https://example.com/page)\n" +
			"     Concise snippet from the page...",
		Params: objSchema(map[string]any{
			"query":   strP("Search query string (required)."),
			"limit":   map[string]any{"type": "integer", "description": "Maximum number of results to return, clamped to 1..10 (default 5)."},
			"domains": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional allowed domains filter (e.g. [\"go.dev\", \"pkg.go.dev\"]). Matches exact host or subdomains. Also accepts a comma-separated string."},
		}, "query"),
	}, func(ctx *Context, args map[string]any) Result {
		if ctx != nil && ctx.Offline {
			return Result{IsErr: true, Output: "web_search: blocked in offline mode"}
		}
		query := strings.TrimSpace(argStr(args, "query"))
		if query == "" {
			return Result{IsErr: true, Output: "web_search: query is required"}
		}
		limit := 5
		if v, ok := argInt(args, "limit"); ok {
			limit = v
		}
		if limit < 1 {
			limit = 1
		} else if limit > 10 {
			limit = 10
		}
		domains := parseDomainsArg(args["domains"])

		endpoint := strings.TrimSpace(os.Getenv("AFFER_SEARCH_ENDPOINT"))
		if endpoint == "" {
			endpoint = defaultSearchEndpoint
		}
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return Result{IsErr: true, Output: fmt.Sprintf("web_search: invalid search endpoint %q", endpoint)}
		}
		if blockedFetchURL(u) {
			return Result{IsErr: true, Output: ErrBlockedFetchAddr.Error()}
		}
		q := u.Query()
		q.Set("q", query)
		u.RawQuery = q.Encode()

		timeout := fetchDefaultTimeout
		if fetchTimeoutOverride > 0 {
			timeout = fetchTimeoutOverride
		}
		cctx, cancel := context.WithTimeout(ctx.GoContext(), timeout)
		defer cancel()

		req, err := http.NewRequestWithContext(cctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return Result{IsErr: true, Output: "web_search: request build error: " + err.Error()}
		}
		req.Header.Set("User-Agent", fetchUA)
		req.Header.Set("Accept", "text/html,application/json,text/plain,*/*")

		client := newFetchClient(timeout, func(target string) error {
			if ctx != nil && ctx.CheckRedirect != nil {
				return ctx.CheckRedirect(target)
			}
			return nil
		})

		resp, err := client.Do(req)
		if err != nil {
			return Result{IsErr: true, Output: "web_search: " + err.Error()}
		}
		defer resp.Body.Close()

		if resp.StatusCode >= 400 {
			return Result{IsErr: true, Output: fmt.Sprintf("web_search: HTTP %d (%s) from search endpoint", resp.StatusCode, http.StatusText(resp.StatusCode))}
		}

		data, err := io.ReadAll(io.LimitReader(resp.Body, fetchMaxBytes+1))
		if err != nil {
			return Result{IsErr: true, Output: "web_search: read error: " + err.Error()}
		}
		body := string(data)
		if len(body) > fetchMaxBytes {
			body = utf8Prefix(body, fetchMaxBytes)
		}

		results, err := parseSearchResponse(resp.Header.Get("Content-Type"), body)
		if err != nil {
			return Result{IsErr: true, Output: "web_search: " + err.Error()}
		}

		filtered := filterSearchResults(results, domains, limit)
		if len(filtered) == 0 {
			return Result{Output: fmt.Sprintf("No results found for %q.", query)}
		}

		var b strings.Builder
		for i, res := range filtered {
			if i > 0 {
				b.WriteString("\n")
			}
			title := res.Title
			if title == "" {
				title = res.URL
			}
			fmt.Fprintf(&b, "%d. [%s](%s)\n", i+1, title, res.URL)
			if res.Snippet != "" {
				fmt.Fprintf(&b, "   %s\n", res.Snippet)
			}
		}
		return Result{Output: truncatedOutput(strings.TrimSpace(b.String()), ReplaySafeBytes)}
	})
}

func parseDomainsArg(raw any) []string {
	var items []string
	switch v := raw.(type) {
	case string:
		items = strings.Split(v, ",")
	case []string:
		items = v
	case []any:
		for _, elem := range v {
			if s, ok := elem.(string); ok {
				items = append(items, s)
			}
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, item := range items {
		d := strings.ToLower(strings.TrimSpace(item))
		if strings.Contains(d, "://") {
			if u, err := url.Parse(d); err == nil && u.Hostname() != "" {
				d = strings.ToLower(u.Hostname())
			}
		}
		d = strings.TrimPrefix(d, ".")
		d = strings.TrimSuffix(d, ".")
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

func parseSearchResponse(contentType, body string) ([]searchResult, error) {
	trimmed := strings.TrimSpace(body)
	isJSON := strings.Contains(strings.ToLower(contentType), "application/json") || strings.HasPrefix(trimmed, "{")
	if isJSON {
		var payload struct {
			Results []searchResult `json:"results"`
		}
		if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
			return nil, fmt.Errorf("invalid JSON search response: %w", err)
		}
		for i := range payload.Results {
			payload.Results[i].Title = cleanSearchText(payload.Results[i].Title)
			payload.Results[i].URL = unwrapSearchURL(payload.Results[i].URL)
			payload.Results[i].Snippet = cleanSearchText(payload.Results[i].Snippet)
		}
		return payload.Results, nil
	}
	return parseDuckDuckGoHTML(body), nil
}

func parseDuckDuckGoHTML(body string) []searchResult {
	locs := reAnchorTag.FindAllStringSubmatchIndex(body, -1)
	type anchorMatch struct {
		start, end int
		title      string
		url        string
	}
	var anchors []anchorMatch
	for _, loc := range locs {
		attrs := body[loc[2]:loc[3]]
		cls := ""
		if cm := reClassAttr.FindStringSubmatch(attrs); len(cm) >= 3 {
			cls = cm[1] + cm[2]
		}
		if !strings.Contains(cls, "result__a") && !strings.Contains(cls, "result-link") {
			continue
		}
		hm := reHrefAttr.FindStringSubmatch(attrs)
		if len(hm) < 4 {
			continue
		}
		rawHref := hm[1] + hm[2] + hm[3]
		u := unwrapSearchURL(rawHref)
		if u == "" {
			continue
		}
		title := cleanSearchText(reTag.ReplaceAllString(body[loc[4]:loc[5]], ""))
		anchors = append(anchors, anchorMatch{
			start: loc[0],
			end:   loc[1],
			title: title,
			url:   u,
		})
	}

	results := make([]searchResult, 0, len(anchors))
	for i, a := range anchors {
		windowEnd := len(body)
		if i+1 < len(anchors) {
			windowEnd = anchors[i+1].start
		}
		snippet := ""
		if a.end < windowEnd {
			if sm := reDDGSnippet.FindStringSubmatch(body[a.end:windowEnd]); len(sm) >= 2 {
				snippet = cleanSearchText(reTag.ReplaceAllString(sm[1], ""))
			}
		}
		results = append(results, searchResult{
			Title:   a.title,
			URL:     a.url,
			Snippet: snippet,
		})
	}
	return results
}

func unwrapSearchURL(raw string) string {
	s := strings.TrimSpace(stdhtml.UnescapeString(raw))
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "//") {
		s = "https:" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	if uddg := strings.TrimSpace(u.Query().Get("uddg")); uddg != "" {
		if target, err := url.Parse(uddg); err == nil && (target.Scheme == "http" || target.Scheme == "https") && target.Hostname() != "" {
			return target.String()
		}
	}
	if (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" {
		return u.String()
	}
	return ""
}

func cleanSearchText(s string) string {
	s = stdhtml.UnescapeString(s)
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(s, " "))
}

func filterSearchResults(results []searchResult, domains []string, limit int) []searchResult {
	out := make([]searchResult, 0, limit)
	seen := map[string]bool{}
	for _, r := range results {
		if r.URL == "" || seen[r.URL] {
			continue
		}
		u, err := url.Parse(r.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			continue
		}
		if len(domains) > 0 && !matchesAllowedDomain(u.Hostname(), domains) {
			continue
		}
		seen[r.URL] = true
		out = append(out, r)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func matchesAllowedDomain(host string, domains []string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	for _, d := range domains {
		if h == d || strings.HasSuffix(h, "."+d) {
			return true
		}
	}
	return false
}
