package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// cmdUpgrade implements `afference upgrade` with prerelease-aware semver.
func (c *CLI) cmdUpgrade(args []string) int {
	checkOnly := false
	for _, a := range args {
		switch a {
		case "--check":
			checkOnly = true
		case "--offline":
			c.Offline = true
		case "-h", "--help":
			fmt.Fprintln(c.out(), "usage: afference upgrade [--check] [--offline]")
			return ExitOK
		default:
			fmt.Fprintf(c.err(), "afference upgrade: unknown flag %q\n", a)
			return ExitUsage
		}
	}
	if cfg, err := c.loadConfig(); c.Offline || (err == nil && cfg != nil && cfg.Offline) {
		fmt.Fprintln(c.err(), "afference upgrade: remote release check blocked in offline mode")
		return ExitError
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	latest := fetchLatestReleaseContext(ctx)
	if latest == "" {
		fmt.Fprintln(c.err(), "afference upgrade: unable to determine the latest release (offline?)")
		return ExitError
	}
	cmp := semverCompare(latest, Version)
	if cmp == -2 {
		_, latestOK := parseSemver(latest)
		_, curOK := parseSemver(Version)
		if latestOK && !curOK {
			cmp = 1
		} else {
			fmt.Fprintf(c.err(), "afference upgrade: unable to compare versions (%q vs %q)\n", latest, Version)
			return ExitError
		}
	}
	if cmp <= 0 {
		fmt.Fprintf(c.out(), "afference %s is up to date (latest %s)\n", Version, latest)
		return ExitOK
	}
	if checkOnly {
		fmt.Fprintf(c.out(), "update available: %s -> %s\n", Version, latest)
		return ExitOK
	}
	fmt.Fprintf(c.out(), "update available: afference %s -> %s\n", Version, latest)
	fmt.Fprintln(c.out(), "download the new release from https://github.com/affer-dev/affer-cli/releases/latest")
	return ExitOK
}

// githubAPIBase is the GitHub API root; a variable so tests can point it at a
// local server.
var githubAPIBase = "https://api.github.com"

var upgradeHTTPClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
	},
}

// fetchLatestRelease queries the GitHub releases API for the latest tag.
func fetchLatestRelease() string {
	return fetchLatestReleaseContext(context.Background())
}

// fetchLatestReleaseContext queries the GitHub releases API for the latest tag
// using the supplied context and a reusable keep-alive HTTP client.
func fetchLatestReleaseContext(ctx context.Context) string {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubAPIBase+"/repos/affer-dev/affer-cli/releases/latest", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "afference/"+Version)
	resp, err := upgradeHTTPClient.Do(req)
	if err != nil {
		return ""
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var body struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&body); err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(body.TagName), "v")
}

// semverCompare compares two semver strings with prerelease ordering:
// a prerelease sorts BELOW its release (1.0.0-rc.1 < 1.0.0).
// Returns -1 if a < b, 0 if equal, 1 if a > b. Unparseable strings
// compare by string equality only.
func semverCompare(a, b string) int {
	pa, ok1 := parseSemver(a)
	pb, ok2 := parseSemver(b)
	if !ok1 || !ok2 {
		if a == b {
			return 0
		}
		return -2 // indeterminate; callers treat nonzero as "different"
	}
	for i := 0; i < 3; i++ {
		if pa.nums[i] != pb.nums[i] {
			if pa.nums[i] < pb.nums[i] {
				return -1
			}
			return 1
		}
	}
	// Same core: prerelease < release; both empty -> equal.
	switch {
	case pa.pre == pb.pre:
		return 0
	case pa.pre == "":
		return 1 // release > prerelease
	case pb.pre == "":
		return -1
	}
	return comparePrerelease(pa.pre, pb.pre)
}

type semverParts struct {
	nums [3]int
	pre  string
}

func parseSemver(s string) (semverParts, bool) {
	var p semverParts
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		build := s[i+1:]
		if build == "" {
			return p, false
		}
		for _, id := range strings.Split(build, ".") {
			if id == "" {
				return p, false
			}
		}
		s = s[:i] // build metadata ignored for ordering
	}
	core, pre, hasPre := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return p, false
	}
	for i, part := range parts {
		if !allDigits(part) {
			return p, false
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return p, false
		}
		p.nums[i] = n
	}
	if hasPre {
		if pre == "" {
			return p, false
		}
		for _, id := range strings.Split(pre, ".") {
			if id == "" {
				return p, false
			}
		}
		p.pre = pre
	}
	return p, true
}

func allDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// comparePrerelease orders dot-separated identifiers: numeric < alpha,
// numeric compared numerically, alpha lexically, fewer fields < more
// when all prior fields equal.
func comparePrerelease(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		aNum := allDigits(as[i])
		bNum := allDigits(bs[i])
		switch {
		case aNum && bNum:
			if c := compareDecimalStrings(as[i], bs[i]); c != 0 {
				return c
			}
		case aNum && !bNum:
			return -1 // numeric identifiers sort below alphanumeric
		case !aNum && bNum:
			return 1
		default:
			if as[i] != bs[i] {
				if as[i] < bs[i] {
					return -1
				}
				return 1
			}
		}
	}
	switch {
	case len(as) == len(bs):
		return 0
	case len(as) < len(bs):
		return -1
	default:
		return 1
	}
}

// compareDecimalStrings compares two non-empty ASCII digit strings numerically
// without integer overflow.
func compareDecimalStrings(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
