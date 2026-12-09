// Package procenv provides the unified subprocess runner, credential-scrubbed
// environment construction, cross-platform bash discovery, and process-group
// lifecycle management.
package procenv

import (
	"runtime"
	"sort"
	"strings"
)

// SensitivePatterns lists the case-insensitive substrings scrubbed from
// inherited child-process environments by Filtered and Runner.Prepare unless
// explicitly re-added via Spec.Env:
//
//   - KEY        (e.g. OPENAI_API_KEY, AWS_SECRET_ACCESS_KEY)
//   - TOKEN      (e.g. GITHUB_TOKEN, SLACK_BOT_TOKEN)
//   - SECRET     (e.g. CLIENT_SECRET, JWT_SECRET)
//   - PASSWORD   (e.g. DB_PASSWORD)
//   - PASSPHRASE (e.g. SSH_PASSPHRASE)
//   - CREDENTIAL (e.g. GOOGLE_APPLICATION_CREDENTIALS)
//   - COOKIE     (e.g. SESSION_COOKIE)
//   - AUTH       (e.g. NPM_AUTH_TOKEN, BASIC_AUTH)
var SensitivePatterns = []string{
	"KEY",
	"TOKEN",
	"SECRET",
	"PASSWORD",
	"PASSPHRASE",
	"CREDENTIAL",
	"COOKIE",
	"AUTH",
}

// Filtered returns base without variables matching SensitivePatterns.
// Explicit per-process configuration may re-add a variable after filtering.
func Filtered(base []string) []string {
	out := make([]string, 0, len(base))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if SensitiveName(name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// Merge returns a filtered base environment overridden by explicit values.
func Merge(base []string, explicit map[string]string) []string {
	out := Filtered(base)
	return overlayEnv(out, explicit)
}

// MergePairs overlays KEY=VALUE pairs onto base without re-scrubbing overrides.
// Repeated keys in base are deduplicated (keeping the last value per key) while
// preserving order.
func MergePairs(base, overrides []string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	idx := make(map[string]int, len(base))
	normKey := func(k string) string {
		if runtime.GOOS == "windows" {
			return strings.ToUpper(k)
		}
		return k
	}
	apply := func(entries []string) {
		for _, kv := range entries {
			k, _, _ := strings.Cut(kv, "=")
			nk := normKey(k)
			if pos, ok := idx[nk]; ok {
				out[pos] = kv
			} else {
				idx[nk] = len(out)
				out = append(out, kv)
			}
		}
	}
	apply(base)
	apply(overrides)
	return out
}

func overlayEnv(base []string, explicit map[string]string) []string {
	if len(explicit) == 0 {
		return MergePairs(base, nil)
	}
	keys := make([]string, 0, len(explicit))
	for k := range explicit {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, k+"="+explicit[k])
	}
	return MergePairs(base, pairs)
}

// SensitiveName reports whether name matches any pattern in SensitivePatterns.
func SensitiveName(name string) bool {
	u := strings.ToUpper(name)
	for _, part := range SensitivePatterns {
		if strings.Contains(u, part) {
			return true
		}
	}
	return false
}
