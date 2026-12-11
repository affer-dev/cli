package ai

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/fsutil"
	"github.com/affer-dev/affer/internal/schema"
)

// catalogTTL is how long a saved catalog stays fresh.
const (
	catalogTTL      = 12 * time.Hour
	maxCatalogBytes = 16 << 20
)

type catalogFile struct {
	Version   int                          `json:"version,omitempty"`
	UpdatedAt int64                        `json:"updatedAt"`
	Prices    map[string]schema.ModelPrice `json:"prices"`
}

// LoadCatalog reads dataDir/model-catalog.json, returning nil when the file
// is missing, corrupt or older than the 12h TTL.
type cachedCatalogEntry struct {
	modTimeNano int64
	size        int64
	sum         [32]byte
	updatedAt   int64
	prices      map[string]schema.ModelPrice
}

var (
	catalogCacheMu sync.RWMutex
	catalogCache   = map[string]cachedCatalogEntry{}
)

func cloneCatalogMap(src map[string]schema.ModelPrice) map[string]schema.ModelPrice {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]schema.ModelPrice, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func LoadCatalog(dataDir string) map[string]schema.ModelPrice {
	if dataDir == "" {
		return nil
	}
	catPath := filepath.Join(dataDir, "model-catalog.json")
	info, err := os.Stat(catPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxCatalogBytes {
		return nil
	}
	modNano := info.ModTime().UnixNano()
	size := info.Size()

	// Only trust (mtime, size) without re-reading once the file is older than
	// coarse filesystem timestamp resolution (2s); for fresh writes, verify by
	// content hash so same-millisecond, same-size overwrites never serve stale data.
	canTrustStat := time.Since(info.ModTime()) >= 2*time.Second
	catalogCacheMu.RLock()
	hit, hasHit := catalogCache[catPath]
	catalogCacheMu.RUnlock()
	if hasHit && canTrustStat && hit.modTimeNano == modNano && hit.size == size {
		if hit.updatedAt <= 0 || time.Since(time.Unix(hit.updatedAt, 0)) > catalogTTL {
			return nil
		}
		return cloneCatalogMap(hit.prices)
	}

	raw, _, err := fsutil.ReadBoundedRegularFile(catPath, maxCatalogBytes)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(raw)
	if hasHit && hit.sum == sum {
		if hit.updatedAt <= 0 || time.Since(time.Unix(hit.updatedAt, 0)) > catalogTTL {
			return nil
		}
		return cloneCatalogMap(hit.prices)
	}
	var cf catalogFile
	if err := json.Unmarshal(raw, &cf); err != nil {
		return nil
	}
	if cf.UpdatedAt <= 0 || time.Since(time.Unix(cf.UpdatedAt, 0)) > catalogTTL {
		return nil
	}
	if len(cf.Prices) == 0 {
		return nil
	}
	if cf.Version == 0 {
		// Older catalogs wrote missing prices as zero. Do not reinterpret
		// those placeholders as verified free remote models.
		builtins := AllBuiltinCatalog()
		for ref, price := range cf.Prices {
			if verified, ok := builtins[ref]; ok {
				// The old cache has no provenance: positive prices and token
				// limits may also be stale presets or generic placeholders.
				cf.Prices[ref] = verified
				continue
			}
			if price.Input == 0 && price.Output == 0 && !localOrFreeModel(ref) {
				price.PricingUnknown = true
				cf.Prices[ref] = price
			}
		}
	}
	catalogCacheMu.Lock()
	catalogCache[catPath] = cachedCatalogEntry{
		modTimeNano: modNano,
		size:        size,
		sum:         sum,
		updatedAt:   cf.UpdatedAt,
		prices:      cloneCatalogMap(cf.Prices),
	}
	catalogCacheMu.Unlock()
	return cf.Prices
}

// SaveCatalog writes the price map to dataDir/model-catalog.json atomically.
func SaveCatalog(dataDir string, prices map[string]schema.ModelPrice) error {
	if dataDir == "" {
		return os.ErrInvalid
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	cf := catalogFile{Version: 1, UpdatedAt: time.Now().Unix(), Prices: prices}
	raw, err := json.Marshal(cf)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, "model-catalog-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(name)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		return err
	}
	dst := filepath.Join(dataDir, "model-catalog.json")
	if err := os.Rename(name, dst); err != nil {
		if runtime.GOOS != "windows" {
			return err
		}
		_ = os.Chmod(dst, 0o644)
		backup := name + ".bak"
		if berr := os.Rename(dst, backup); berr == nil {
			if rerr := os.Rename(name, dst); rerr != nil {
				_ = os.Rename(backup, dst)
				return rerr
			}
			_ = os.Remove(backup)
		} else if rerr := os.Rename(name, dst); rerr != nil {
			return rerr
		}
	}
	cleanup = false
	return nil
}

// DefaultModelForProvider returns the recommended starter model ref for a preset provider.
func DefaultModelForProvider(provider string) string {
	switch provider {
	case "anthropic":
		return "anthropic/claude-sonnet-5-5"
	case "gemini":
		return "gemini/gemini-4-hydrogen"
	case "openai":
		return "openai/gpt-6.2-sol"
	case "groq":
		return "groq/openai/gpt-oss-20b"
	case "deepseek":
		return "deepseek/deepseek-chat"
	case "openrouter":
		return "openrouter/anthropic/claude-sonnet-5.5"
	case "ollama":
		return "ollama/llama3.2"
	case "llamacpp":
		return "llamacpp/default"
	case "vllm":
		return "vllm/default"
	default:
		return ""
	}
}

// BuiltinCatalog returns built-in preset model pricing entries for provider.
func BuiltinCatalog(provider string) map[string]schema.ModelPrice {
	out := map[string]schema.ModelPrice{}
	add := func(price schema.ModelPrice, ids ...string) {
		for _, id := range ids {
			out[provider+"/"+id] = price
		}
	}
	switch provider {
	case "anthropic":
		// https://platform.claude.com/docs/en/models/overview
		// Individual model pages publish cache and prompt-length pricing.
		add(schema.ModelPrice{Input: 2, Output: 10, CacheIn: 2.5, CacheOut: 0.1, ContextWindow: 1000000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "claude-sonnet-5-5")
		add(schema.ModelPrice{Input: 4, Output: 20, CacheIn: 5, CacheOut: 0.2, ContextWindow: 1000000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "claude-opus-5-5")
		add(schema.ModelPrice{Input: 0.1, Output: 0.5, CacheIn: 0.125, CacheOut: 0.01, ContextWindow: 1000000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "claude-haiku-5-5")
		add(schema.ModelPrice{Input: 8, Output: 40, CacheIn: 10, CacheOut: 0.2, ContextWindow: 1000000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "claude-fable-5-2", "claude-mythos-5-2")
		add(schema.ModelPrice{Input: 10, Output: 50, CacheIn: 12.5, CacheOut: 0.25, ContextWindow: 1000000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "claude-fable-5-1", "claude-mythos-5-1")
		add(schema.ModelPrice{Input: 10, Output: 50, CacheIn: 12.5, CacheOut: 1, ContextWindow: 1000000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "claude-fable-5", "claude-mythos-5")
		add(schema.ModelPrice{Input: 5, Output: 25, CacheIn: 6.25, CacheOut: 0.5, ContextWindow: 1000000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "claude-opus-5", "claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6")
		add(schema.ModelPrice{Input: 2, Output: 10, CacheIn: 2.5, CacheOut: 0.2, ContextWindow: 1000000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "claude-sonnet-5")
		add(schema.ModelPrice{Input: 3, Output: 15, CacheIn: 3.75, CacheOut: 0.3, ContextWindow: 1000000, DefaultMaxTokens: 8192, CanReason: true, SupportsAttachments: true}, "claude-sonnet-4-6")
		add(schema.ModelPrice{Input: 3, Output: 15, CacheIn: 3.75, CacheOut: 0.3, ContextWindow: 200000, DefaultMaxTokens: 8192, CanReason: true, SupportsAttachments: true}, "claude-sonnet-4-5")
		add(schema.ModelPrice{Input: 5, Output: 25, CacheIn: 6.25, CacheOut: 0.5, ContextWindow: 200000, DefaultMaxTokens: 8192, CanReason: true, SupportsAttachments: true}, "claude-opus-4-5")
		add(schema.ModelPrice{Input: 1, Output: 5, CacheIn: 1.25, CacheOut: 0.1, ContextWindow: 200000, DefaultMaxTokens: 8192, CanReason: true, SupportsAttachments: true}, "claude-haiku-4-5")
	case "openai":
		// Standard short-context USD/MTok, checked 2026-12-01.
		// https://developers.openai.com/api/docs/models/<model-id>
		add(schema.ModelPrice{Input: 8, Output: 40, CacheIn: 10, CacheOut: 0.4, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-6.2-astra")
		add(schema.ModelPrice{Input: 2, Output: 10, CacheIn: 2.5, CacheOut: 0.1, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-6.2-sol", "gpt-6.1-sol")
		add(schema.ModelPrice{Input: 1, Output: 5, CacheIn: 1.25, CacheOut: 0.05, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-6.1-terra")
		add(schema.ModelPrice{Input: 10, Output: 50, CacheIn: 12.5, CacheOut: 1, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-6-astra")
		add(schema.ModelPrice{Input: 2, Output: 10, CacheIn: 2.5, CacheOut: 0.2, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-6-sol")
		add(schema.ModelPrice{Input: 0.1, Output: 0.5, CacheIn: 0.125, CacheOut: 0.01, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-6-luna")
		add(schema.ModelPrice{Input: 5, Output: 30, CacheIn: 6.25, CacheOut: 0.5, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-5.6-sol")
		add(schema.ModelPrice{Input: 2, Output: 12, CacheOut: 0.2, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-5.6-terra")
		add(schema.ModelPrice{Input: 0.2, Output: 1.2, CacheOut: 0.02, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-5.6-luna")
		add(schema.ModelPrice{Input: 5, Output: 30, CacheOut: 0.5, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-5.5")
		add(schema.ModelPrice{Input: 2.5, Output: 15, CacheOut: 0.25, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-5.4")
		add(schema.ModelPrice{Input: 1.75, Output: 14, CacheOut: 0.175, ContextWindow: 400000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-5.2")
		add(schema.ModelPrice{Input: 1.25, Output: 10, CacheOut: 0.125, ContextWindow: 400000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "gpt-5.1", "gpt-5")
		add(schema.ModelPrice{Input: 2.5, Output: 10, CacheOut: 1.25, ContextWindow: 128000, DefaultMaxTokens: 4096, SupportsAttachments: true}, "gpt-4o")
		add(schema.ModelPrice{Input: 2, Output: 8, CacheOut: 0.5, ContextWindow: 1047576, DefaultMaxTokens: 16384, SupportsAttachments: true}, "gpt-4.1")
		add(schema.ModelPrice{Input: 1.1, Output: 4.4, CacheOut: 0.55, ContextWindow: 200000, DefaultMaxTokens: 16384, CanReason: true}, "o3-mini")
		add(schema.ModelPrice{Input: 1.1, Output: 4.4, CacheOut: 0.275, ContextWindow: 200000, DefaultMaxTokens: 16384, CanReason: true, SupportsAttachments: true}, "o4-mini")
	case "gemini":
		// https://ai.google.dev/gemini-api/docs/pricing (Standard paid tier).
		// Gemini 4's 1M context is shared by input, thinking and output.
		add(schema.ModelPrice{Input: 1.5, Output: 7.5, CacheOut: 0.075, ContextWindow: 1048576, DefaultMaxTokens: 65536, CanReason: true, SupportsAttachments: true}, "gemini-4-hydrogen")
		add(schema.ModelPrice{Input: 3, Output: 15, CacheOut: 0.15, ContextWindow: 1048576, DefaultMaxTokens: 65536, CanReason: true, SupportsAttachments: true}, "gemini-4-neon")
		add(schema.ModelPrice{Input: 4, Output: 20, CacheOut: 0.2, ContextWindow: 1048576, DefaultMaxTokens: 65536, CanReason: true, SupportsAttachments: true}, "gemini-4-carbon", "gemini-4-argon")
		flashInput, flashOutput, flashCache := 0.75, 3.75, 0.075
		// Google's published introductory price expires on 2027-01-01.
		if !time.Now().Before(time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)) {
			flashInput, flashOutput, flashCache = 1.5, 7.5, 0.15
		}
		add(schema.ModelPrice{Input: flashInput, Output: flashOutput, CacheOut: flashCache, ContextWindow: 1048576, DefaultMaxTokens: 65536, CanReason: true, SupportsAttachments: true}, "gemini-3.8-flash", "gemini-3.6-flash", "gemini-3.5-flash")
		add(schema.ModelPrice{Input: 0.3, Output: 2.5, CacheOut: 0.03, ContextWindow: 1048576, DefaultMaxTokens: 65536, CanReason: true, SupportsAttachments: true}, "gemini-3.5-flash-lite")
		add(schema.ModelPrice{Input: 2, Output: 12, CacheOut: 0.2, ContextWindow: 1048576, DefaultMaxTokens: 65536, CanReason: true, SupportsAttachments: true}, "gemini-3.1-pro-preview")
		// Effective 2026-12-01, these IDs route to and bill as replacements.
		out["gemini/gemini-2.5-pro"] = out["gemini/gemini-3.8-flash"]
		out["gemini/gemini-2.5-flash"] = out["gemini/gemini-3.5-flash-lite"]
		add(schema.ModelPrice{Input: 0.1, Output: 0.4, CacheOut: 0.01, ContextWindow: 1048576, DefaultMaxTokens: 8192, CanReason: true, SupportsAttachments: true}, "gemini-2.5-flash-lite")
		add(schema.ModelPrice{Input: 0.1, Output: 0.4, CacheOut: 0.025, ContextWindow: 1048576, DefaultMaxTokens: 8192, SupportsAttachments: true}, "gemini-2.0-flash")
	case "groq":
		out["groq/openai/gpt-oss-20b"] = schema.ModelPrice{
			Input: 0.1, Output: 0.5, ContextWindow: 131072, DefaultMaxTokens: 8192,
		}
		out["groq/llama-3.3-70b-versatile"] = schema.ModelPrice{
			Input: 0.59, Output: 0.79, ContextWindow: 128000, DefaultMaxTokens: 8192,
		}
	case "deepseek":
		out["deepseek/deepseek-chat"] = schema.ModelPrice{
			Input: 0.27, Output: 1.1, ContextWindow: 65536, DefaultMaxTokens: 8192,
		}
		out["deepseek/deepseek-reasoner"] = schema.ModelPrice{
			Input: 0.55, Output: 2.19, ContextWindow: 65536, DefaultMaxTokens: 8192,
			CanReason: true,
		}
	case "openrouter":
		// https://openrouter.ai/api/v1/models, checked 2026-12-01.
		add(schema.ModelPrice{Input: 2, Output: 10, CacheIn: 2.5, CacheOut: 0.1, ContextWindow: 1000000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "anthropic/claude-sonnet-5.5")
		add(schema.ModelPrice{Input: 3, Output: 15, CacheIn: 3.75, CacheOut: 0.3, ContextWindow: 1000000, DefaultMaxTokens: 8192, CanReason: true, SupportsAttachments: true}, "anthropic/claude-sonnet-4.5")
		add(schema.ModelPrice{Input: 2, Output: 10, CacheIn: 2.5, CacheOut: 0.1, ContextWindow: 1050000, DefaultMaxTokens: 32768, CanReason: true, SupportsAttachments: true}, "openai/gpt-6.2-sol")
		add(schema.ModelPrice{Input: 1.5, Output: 7.5, CacheOut: 0.075, ContextWindow: 1048576, DefaultMaxTokens: 65536, CanReason: true, SupportsAttachments: true}, "google/gemini-4-hydrogen")
		// Retain older configured IDs; refresh supplies current router rates.
		add(schema.ModelPrice{PricingUnknown: true, ContextWindow: 1048576, DefaultMaxTokens: 8192, CanReason: true, SupportsAttachments: true}, "google/gemini-2.5-pro")
		add(schema.ModelPrice{PricingUnknown: true, ContextWindow: 64000, DefaultMaxTokens: 8192, CanReason: true}, "deepseek/deepseek-r1")
	case "ollama":
		out["ollama/llama3.2"] = schema.ModelPrice{
			ContextWindow: 128000, DefaultMaxTokens: 8192,
		}
		out["ollama/qwen2.5-coder:7b"] = schema.ModelPrice{
			ContextWindow: 32768, DefaultMaxTokens: 8192,
		}
	}
	return out
}

// AllBuiltinCatalog returns built-in model entries across all preset providers.
func AllBuiltinCatalog() map[string]schema.ModelPrice {
	out := map[string]schema.ModelPrice{}
	for name := range Presets {
		for k, v := range BuiltinCatalog(name) {
			out[k] = v
		}
	}
	return out
}

func localOrFreeModel(ref string) bool {
	return strings.HasPrefix(ref, "ollama/") ||
		strings.HasPrefix(ref, "llamacpp/") ||
		strings.HasPrefix(ref, "vllm/") ||
		(strings.HasPrefix(ref, "openrouter/") && strings.HasSuffix(ref, ":free"))
}

func catalogRate(raw string) (float64, bool) {
	rate, err := strconv.ParseFloat(raw, 64)
	rate *= 1e6
	return rate, err == nil && rate >= 0 && !math.IsNaN(rate) && !math.IsInf(rate, 0)
}

// MergeCatalog returns a new map. Partial discovery records must carry
// PricingUnknown; they enrich metadata without replacing verified rates.
// False capability fields in partial records mean "not supplied".
func mergeModelPrice(price, override schema.ModelPrice) schema.ModelPrice {
	if !override.PricingUnknown {
		price.Input, price.Output = override.Input, override.Output
		price.PricingUnknown = false
		if override.CacheIn != 0 || override.Input == 0 {
			price.CacheIn = override.CacheIn
		}
		if override.CacheOut != 0 || override.Input == 0 {
			price.CacheOut = override.CacheOut
		}
	}
	if override.ContextWindow > 0 {
		price.ContextWindow = override.ContextWindow
	}
	if override.DefaultMaxTokens > 0 {
		price.DefaultMaxTokens = override.DefaultMaxTokens
	}
	price.CanReason = price.CanReason || override.CanReason
	price.SupportsAttachments = price.SupportsAttachments || override.SupportsAttachments
	return price
}

func MergeCatalog(base, overrides map[string]schema.ModelPrice) map[string]schema.ModelPrice {
	out := make(map[string]schema.ModelPrice, len(base)+len(overrides))
	for ref, price := range base {
		out[ref] = price
	}
	for ref, override := range overrides {
		price, exists := out[ref]
		if !exists {
			out[ref] = override
			continue
		}
		out[ref] = mergeModelPrice(price, override)
	}
	return out
}

// EffectiveCatalog combines the current verified presets with a fresh disk
// cache, retaining metadata omitted by provider model-list endpoints.
func EffectiveCatalog(dataDir string) map[string]schema.ModelPrice {
	return MergeCatalog(AllBuiltinCatalog(), LoadCatalog(dataDir))
}

// FetchCatalog queries the provider's /models endpoint to discover live models.
// Non-fatal: returns nil on network/auth errors.
func FetchCatalog(ctx context.Context, cfg ProviderConfig) map[string]schema.ModelPrice {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.BaseURL == "" || cfg.Disabled {
		return nil
	}
	provider := cfg.Name
	if provider == "" {
		provider = cfg.Type
	}
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Type == "anthropic" && !strings.HasSuffix(baseURL, "/v1") {
		baseURL += "/v1"
	}
	url := baseURL + "/models"
	if cfg.Type == "gemini" {
		url += "?pageSize=100"
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	if cfg.APIKey != "" {
		switch cfg.Type {
		case "anthropic":
			req.Header.Set("x-api-key", cfg.APIKey)
			req.Header.Set("anthropic-version", "2023-06-01")
		case "gemini":
			req.Header.Set("x-goog-api-key", cfg.APIKey)
		default:
			req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		}
	}
	for key, value := range cfg.Headers {
		req.Header.Set(key, value)
	}
	resp, err := newHTTPClient().Do(req)
	if err != nil {
		return nil
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var body struct {
		Data []struct {
			ID                  string            `json:"id"`
			Pricing             map[string]string `json:"pricing"`
			ContextLength       int               `json:"context_length"`
			MaxOutputTokens     int               `json:"max_output_tokens"`
			MaxCompletionTokens int               `json:"max_completion_tokens"`
			MaxTokens           int               `json:"max_tokens"`
			TopProvider         struct {
				MaxCompletionTokens int `json:"max_completion_tokens"`
			} `json:"top_provider"`
			SupportedParameters []string `json:"supported_parameters"`
			Capabilities        []string `json:"capabilities"`
			Architecture        struct {
				InputModalities []string `json:"input_modalities"`
			} `json:"architecture"`
		} `json:"data"`
		Models []struct {
			Name                       string   `json:"name"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
			InputTokenLimit            int      `json:"inputTokenLimit"`
			OutputTokenLimit           int      `json:"outputTokenLimit"`
			Thinking                   bool     `json:"thinking"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return nil
	}
	out := map[string]schema.ModelPrice{}
	known := BuiltinCatalog(provider)
	if len(known) == 0 && (cfg.Type == "anthropic" || cfg.Type == "gemini") {
		known = map[string]schema.ModelPrice{}
		for ref, price := range BuiltinCatalog(cfg.Type) {
			_, id := ParseModelRef(ref)
			known[provider+"/"+id] = price
		}
	}
	for id, price := range cfg.Models {
		ref := provider + "/" + id
		if base, exists := known[ref]; exists {
			known[ref] = mergeModelPrice(base, price)
		} else {
			known[ref] = price
		}
	}
	addKnownSnapshot := func(id string) {
		ref := provider + "/" + id
		if _, exists := known[ref]; !exists {
			if price, ok := known[provider+"/"+effortModelID(id)]; ok {
				known[ref] = price
			}
		}
	}
	for _, m := range body.Data {
		if m.ID == "" {
			continue
		}
		addKnownSnapshot(m.ID)
		ref := provider + "/" + m.ID
		price := schema.ModelPrice{PricingUnknown: !localOrFreeModel(ref), ContextWindow: m.ContextLength}
		for _, candidate := range []int{m.MaxOutputTokens, m.MaxCompletionTokens, m.MaxTokens, m.TopProvider.MaxCompletionTokens} {
			if candidate > 0 {
				if candidate > 65536 {
					candidate = 65536
				}
				price.DefaultMaxTokens = candidate
				break
			}
		}
		if prompt, ok := m.Pricing["prompt"]; ok {
			input, inputOK := catalogRate(prompt)
			output, outputOK := catalogRate(m.Pricing["completion"])
			if inputOK && outputOK {
				price.Input, price.Output, price.PricingUnknown = input, output, false
				if rate, ok := catalogRate(m.Pricing["input_cache_read"]); ok {
					price.CacheOut = rate
				}
				if rate, ok := catalogRate(m.Pricing["input_cache_write"]); ok {
					price.CacheIn = rate
				}
			}
		}
		for _, param := range m.SupportedParameters {
			if param == "reasoning" || param == "reasoning_effort" || param == "include_reasoning" {
				price.CanReason = true
			}
		}
		for _, cap := range m.Capabilities {
			if strings.EqualFold(cap, "thinking") || strings.EqualFold(cap, "reasoning") {
				price.CanReason = true
			}
		}
		for _, modality := range m.Architecture.InputModalities {
			if modality == "image" || modality == "file" {
				price.SupportsAttachments = true
			}
		}
		if base, exists := known[ref]; exists {
			out[ref] = mergeModelPrice(base, price)
		} else {
			out[ref] = price
		}
		if userCfg, ok := cfg.Models[m.ID]; ok {
			out[ref] = mergeModelPrice(out[ref], userCfg)
		}
	}
	for _, m := range body.Models {
		id := strings.TrimPrefix(m.Name, "models/")
		if id == "" {
			continue
		}
		addKnownSnapshot(id)
		if len(m.SupportedGenerationMethods) > 0 {
			supportsChat := false
			for _, meth := range m.SupportedGenerationMethods {
				if meth == "generateContent" {
					supportsChat = true
					break
				}
			}
			if !supportsChat {
				continue
			}
		}
		ref := provider + "/" + id
		price := schema.ModelPrice{PricingUnknown: true, ContextWindow: m.InputTokenLimit, CanReason: m.Thinking}
		if preset, ok := known[ref]; !ok || m.OutputTokenLimit > 0 && m.OutputTokenLimit < preset.DefaultMaxTokens {
			price.DefaultMaxTokens = m.OutputTokenLimit
			if price.DefaultMaxTokens > 65536 {
				price.DefaultMaxTokens = 65536
			}
		}
		if base, exists := known[ref]; exists {
			out[ref] = mergeModelPrice(base, price)
		} else {
			out[ref] = price
		}
		if userCfg, ok := cfg.Models[id]; ok {
			out[ref] = mergeModelPrice(out[ref], userCfg)
		}
	}
	return out
}
