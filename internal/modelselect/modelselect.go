// Package modelselect resolves the active model reference from explicit
// configuration, connected providers, and recent model history without imposing
// a hard-coded fallback provider/model when nothing is connected.
package modelselect

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/local"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
)

const (
	maxRecentModels = 8
	maxStateBytes   = 64 * 1024
)

var stateMu sync.Mutex

// State mirrors the persisted <dataDir>/tui-state.json structure shared across
// TUI and CLI for recent model, favorites, and permission mode memory.
type State struct {
	Recent       []string `json:"recent,omitempty"`
	Favorites    []string `json:"favorites,omitempty"`
	LastModel    string   `json:"lastModel,omitempty"`
	LastPermMode string   `json:"lastPermMode,omitempty"`
}

// ResolveOptions configures active model selection.
type ResolveOptions struct {
	ExplicitModel string
	Cfg           *config.Config
	DataDir       string
	SessionModels []string // candidate model refs from recent sessions, newest first
}

// StatePath returns <dataDir>/tui-state.json, or "" when dataDir is empty.
func StatePath(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return ""
	}
	return filepath.Join(dataDir, "tui-state.json")
}

// LoadState reads <dataDir>/tui-state.json (bounded at 64 KiB); missing,
// oversized, or invalid files return zero State.
func LoadState(dataDir string) State {
	stateMu.Lock()
	defer stateMu.Unlock()
	return loadStateLocked(dataDir)
}

func loadStateLocked(dataDir string) State {
	p := StatePath(dataDir)
	if p == "" {
		return State{}
	}
	f, err := os.Open(p)
	if err != nil {
		return State{}
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	_ = f.Close()
	if err != nil || len(raw) > maxStateBytes {
		return State{}
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return State{}
	}
	return st
}

// SaveState writes State atomically (0o600, trailing newline, fsync + replace)
// into <dataDir>/tui-state.json.
func SaveState(dataDir string, st State) {
	stateMu.Lock()
	defer stateMu.Unlock()
	saveStateLocked(dataDir, st)
}

func saveStateLocked(dataDir string, st State) {
	p := StatePath(dataDir)
	if p == "" {
		return
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(dir, ".tui-state-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpName, p); err != nil {
		// Windows refuses os.Rename over an existing destination; swap via a
		// same-directory backup and roll back on failure.
		bakName := tmpName + ".bak"
		if bakErr := os.Rename(p, bakName); bakErr != nil {
			return
		}
		if renErr := os.Rename(tmpName, p); renErr != nil {
			_ = os.Rename(bakName, p)
			return
		}
		_ = os.Remove(bakName)
	}
}

// RecordRecentModel records ref as LastModel and prepends it to Recent.
func RecordRecentModel(dataDir, ref string) {
	ref = strings.TrimSpace(ref)
	if ref == "" || dataDir == "" {
		return
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	st := loadStateLocked(dataDir)
	st.LastModel = ref
	next := []string{ref}
	for _, r := range st.Recent {
		if r != ref && r != "" {
			next = append(next, r)
		}
		if len(next) >= maxRecentModels {
			break
		}
	}
	st.Recent = next
	saveStateLocked(dataDir, st)
}

// IsProviderKnown reports whether provider is either an enabled built-in preset
// in ai.Presets or an enabled custom provider configured in cfg.Providers.
func IsProviderKnown(cfg *config.Config, provider string) bool {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return false
	}
	if cfg != nil {
		if cp, ok := cfg.Providers[provider]; ok && cp != nil {
			return !cp.Disabled
		}
	}
	_, isPreset := ai.Presets[provider]
	return isPreset
}

// IsProviderConnected reports whether provider has resolved auth (or is an
// enabled no-auth local preset like ollama).
func IsProviderConnected(cfg *config.Config, auth config.AuthStore, provider string) bool {
	provider = strings.TrimSpace(provider)
	if !IsProviderKnown(cfg, provider) {
		return false
	}
	baseURL := ""
	if p, ok := ai.Presets[provider]; ok {
		baseURL = p.BaseURL
	}
	if cfg != nil {
		if cp, ok := cfg.Providers[provider]; ok && cp != nil {
			if cp.Disabled {
				return false
			}
			if cp.BaseURL != "" {
				baseURL = cp.BaseURL
			}
		}
		if cfg.Offline && local.CheckEndpointAllowed(baseURL, true) != nil {
			return false
		}
	}
	if p, ok := ai.Presets[provider]; ok && p.NoAuth {
		if cfg != nil {
			if cp, ok := cfg.Providers[provider]; ok && cp != nil && !cp.Disabled && len(cp.Models) > 0 {
				return true
			}
		}
		return false
	}
	return config.ResolveKey(provider, cfg, auth, paths.AuthPath()).Key != ""
}

// IsModelConnected reports whether modelRef identifies a provider/model whose
// provider is currently connected/usable.
func IsModelConnected(cfg *config.Config, auth config.AuthStore, modelRef string) bool {
	prov, mid := ai.ParseModelRef(strings.TrimSpace(modelRef))
	if prov == "" || mid == "" {
		return false
	}
	return IsProviderConnected(cfg, auth, prov)
}

// PickModelForProvider chooses the best model for provider: its most recently
// used model from state/sessions first, then custom config models, then the
// curated provider starter/catalog model.
func PickModelForProvider(cfg *config.Config, dataDir, provider string, sessionModels []string) string {
	st := LoadState(dataDir)
	var catalog map[string]schema.ModelPrice
	var catalogLoaded bool
	return pickModelForProviderCached(cfg, dataDir, provider, sessionModels, st, &catalog, &catalogLoaded)
}

func pickModelForProviderCached(cfg *config.Config, dataDir, provider string, sessionModels []string, st State, catalog *map[string]schema.ModelPrice, catalogLoaded *bool) string {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return ""
	}
	prefix := provider + "/"

	if strings.HasPrefix(st.LastModel, prefix) && hasModelID(st.LastModel) {
		return st.LastModel
	}
	for _, r := range st.Recent {
		if strings.HasPrefix(r, prefix) && hasModelID(r) {
			return r
		}
	}
	for _, s := range sessionModels {
		if strings.HasPrefix(s, prefix) && hasModelID(s) {
			return s
		}
	}
	if cfg != nil {
		if cp, ok := cfg.Providers[provider]; ok && cp != nil && !cp.Disabled && len(cp.Models) > 0 {
			return provider + "/" + cp.Models[0]
		}
	}
	if def := ai.DefaultModelForProvider(provider); def != "" {
		return def
	}
	if !*catalogLoaded {
		*catalog = ai.LoadCatalog(dataDir)
		*catalogLoaded = true
	}
	if len(*catalog) > 0 {
		var matches []string
		for k := range *catalog {
			if strings.HasPrefix(k, prefix) {
				matches = append(matches, k)
			}
		}
		sort.Strings(matches)
		if len(matches) > 0 {
			return matches[0]
		}
	}
	return ""
}

// ResolveInitial resolves the active model reference without falling back to an
// unconfigured baked-in model:
//  1. Explicit override (flag / session model)
//  2. Configured cfg.Model (if explicitly set in affer.json or AFFER_MODEL)
//  3. Most recent connected model in tui-state.json (LastModel, then Recent)
//  4. Most recent connected model in prior sessions (SessionModels)
//  5. Starter/configured model for a connected provider (API-key presets first,
//     then configured custom providers)
//  6. Empty string "" when nothing is configured or connected
func ResolveInitial(opts ResolveOptions) string {
	if exp := strings.TrimSpace(opts.ExplicitModel); exp != "" {
		return exp
	}
	cfg := opts.Cfg
	auth, _ := config.LoadAuth(paths.AuthPath())
	if auth == nil {
		auth = config.AuthStore{}
	}
	if cfg != nil && !cfg.Model.IsZero() && cfg.Model.String() != config.DefaultModel {
		if IsProviderKnown(cfg, cfg.Model.Provider) && (!cfg.Offline || IsModelConnected(cfg, auth, cfg.Model.String())) {
			return cfg.Model.String()
		}
	}

	// Load tui-state.json once and model-catalog.json lazily at most once per ResolveInitial.
	st := LoadState(opts.DataDir)
	var catalog map[string]schema.ModelPrice
	var catalogLoaded bool
	if IsModelConnected(cfg, auth, st.LastModel) {
		return st.LastModel
	}
	for _, r := range st.Recent {
		if IsModelConnected(cfg, auth, r) {
			return r
		}
	}

	// Next prefer recent connected models seen in saved sessions.
	for _, sm := range opts.SessionModels {
		if IsModelConnected(cfg, auth, sm) {
			return sm
		}
	}

	// Next pick the first connected preset provider (only providers with an API key,
	// so passive no-auth presets like ollama don't eclipse unconfigured state unless
	// explicitly used or configured in cfg.Providers).
	for _, prov := range []string{"gemini", "openai", "openrouter", "anthropic", "groq", "deepseek"} {
		if !IsProviderConnected(cfg, auth, prov) {
			continue
		}
		if chosen := pickModelForProviderCached(cfg, opts.DataDir, prov, opts.SessionModels, st, &catalog, &catalogLoaded); chosen != "" {
			return chosen
		}
	}

	// Finally check custom providers defined in cfg.Providers.
	var customNames []string
	for name, pc := range cfgProviders(cfg) {
		if pc != nil && !pc.Disabled {
			customNames = append(customNames, name)
		}
	}
	sort.Strings(customNames)
	for _, name := range customNames {
		pc := cfgProviders(cfg)[name]
		if cfg != nil && cfg.Offline && local.CheckEndpointAllowed(pc.BaseURL, true) != nil {
			continue
		}
		hasKey := config.ResolveKey(name, cfg, auth, paths.AuthPath()).Key != ""
		hasLocal := pc.BaseURL != "" && (ai.Presets[name].NoAuth || len(pc.Models) > 0)
		if (hasKey || hasLocal) && len(pc.Models) > 0 {
			return pickModelForProviderCached(cfg, opts.DataDir, name, opts.SessionModels, st, &catalog, &catalogLoaded)
		}
	}

	if cfg != nil && cfg.Offline {
		for _, prov := range []string{"ollama", "llamacpp", "vllm"} {
			cp := cfgProviders(cfg)[prov]
			if cp != nil && cp.Disabled {
				continue
			}
			if chosen := pickModelForProviderCached(cfg, opts.DataDir, prov, opts.SessionModels, st, &catalog, &catalogLoaded); chosen != "" {
				return chosen
			}
		}
	}

	return ""
}

func cfgProviders(cfg *config.Config) map[string]*config.ProviderConfig {
	if cfg == nil {
		return nil
	}
	return cfg.Providers
}

func hasModelID(ref string) bool {
	prov, mid := ai.ParseModelRef(strings.TrimSpace(ref))
	return prov != "" && mid != ""
}
