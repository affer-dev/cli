package config

import (
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

// AuthStore maps provider names to API keys.
type AuthStore map[string]string

// LoadAuth reads the auth.json store at path, enforcing 0600 file mode:
// if the file has group/other permission bits set they are tightened to
// 0600 before reading. A missing file yields an empty store.
const maxAuthFileBytes = 1 << 20 // 1 MiB

func LoadAuth(path string) (AuthStore, error) {
	store := AuthStore{}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return store, nil
		}
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("read %s: not a regular file", path)
	}
	if info.Size() > maxAuthFileBytes {
		return nil, fmt.Errorf("read %s: file exceeds %d-byte limit", path, maxAuthFileBytes)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			if err := os.Chmod(path, 0o600); err != nil {
				return nil, fmt.Errorf("tighten auth file mode: %w", err)
			}
		}
	}
	data, err := readBoundedRegularFile(path, maxAuthFileBytes)
	if err != nil {
		return nil, err
	}
	root, perr := parseJSONC(data)
	if perr != nil {
		return nil, fmt.Errorf("parse %s: %v", path, perr)
	}
	if root.Kind != schema.KindObject {
		return nil, fmt.Errorf("parse %s: auth store must be a JSON object", path)
	}
	for _, k := range root.Keys {
		if v := root.Props[k]; v != nil && v.Kind == kindString {
			store[k] = v.Str
		}
	}
	return store, nil
}

// SaveAuth writes the auth.json store atomically with mode 0600.
func SaveAuth(path string, store AuthStore) error {
	var sb strings.Builder
	sb.WriteString("{\n")
	keys := sortedKeys(store)
	for i, k := range keys {
		keyJSON, _ := jsonQuote(k)
		valJSON, _ := jsonQuote(store[k])
		sb.WriteString("  " + keyJSON + ": " + valJSON)
		if i < len(keys)-1 {
			sb.WriteByte(',')
		}
		sb.WriteByte('\n')
	}
	sb.WriteString("}\n")
	return atomicWrite(path, []byte(sb.String()), 0o600)
}

// ResolveResult reports where a key came from.
type ResolveResult struct {
	Key string
	// Err reports an unreadable or malformed auth store. Callers that need a
	// key should surface this instead of falling through to a generic "no key".
	Err error
	// Literal is true when the key came from the apiKey field in the
	// config file, so the caller can warn about a plaintext secret.
	Literal bool
}

// presetProviderEnvs maps provider name/type prefixes in deterministic order.
var presetProviderEnvs = []struct {
	prefix string
	envs   []string
}{
	{"anthropic", []string{"ANTHROPIC_API_KEY"}},
	{"openai", []string{"OPENAI_API_KEY"}},
	{"gemini", []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}},
	{"google", []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}},
	{"groq", []string{"GROQ_API_KEY"}},
	{"deepseek", []string{"DEEPSEEK_API_KEY"}},
	{"openrouter", []string{"OPENROUTER_API_KEY"}},
}

var envNameReplacer = strings.NewReplacer("-", "_", ".", "_", "/", "_", " ", "_")

// providerEnvCandidates returns the environment variable names to probe
// for a provider, in priority order: the AFFER_<PROVIDER>_API_KEY
// override first, then preset variables for the provider name and its
// configured type.
func providerEnvCandidates(provider string, cfg *Config) []string {
	upper := strings.ToUpper(envNameReplacer.Replace(provider))
	var out []string
	seen := map[string]bool{}
	add := func(names ...string) {
		for _, n := range names {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	add("AFFER_" + upper + "_API_KEY")

	matches := func(s string) []string {
		lower := strings.ToLower(s)
		for _, entry := range presetProviderEnvs {
			if lower == entry.prefix || strings.HasPrefix(lower, entry.prefix) {
				return entry.envs
			}
		}
		return nil
	}
	add(matches(provider)...)
	if cfg != nil {
		if p, ok := cfg.Providers[provider]; ok && p != nil {
			add(matches(string(p.Type))...)
		}
	}
	return out
}

// ResolveKey resolves the API key for provider: the
// AFFER_<PROVIDER>_API_KEY env var, then preset provider env vars, then
// auth.json, then the literal apiKey in the config (flagged via
// Literal so the caller can warn).
func ResolveKey(provider string, cfg *Config, auth AuthStore, path string) ResolveResult {
	get := os.Getenv
	for _, env := range providerEnvCandidates(provider, cfg) {
		if v := get(env); v != "" {
			return ResolveResult{Key: v}
		}
	}
	if auth == nil && path != "" {
		loaded, err := LoadAuth(path)
		if err != nil {
			return ResolveResult{Err: err}
		}
		auth = loaded
	}
	if auth != nil {
		if v, ok := auth[provider]; ok && v != "" {
			return ResolveResult{Key: v}
		}
	}
	if cfg != nil {
		if p, ok := cfg.Providers[provider]; ok && p != nil && p.APIKey != "" {
			if envVarRe.MatchString(p.APIKey) {
				expanded := expandEnvVars(p.APIKey, get)
				if expanded == "" {
					return ResolveResult{}
				}
				return ResolveResult{Key: expanded, Literal: false}
			}
			return ResolveResult{Key: p.APIKey, Literal: true}
		}
	}
	return ResolveResult{}
}
