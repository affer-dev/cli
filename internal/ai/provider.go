// Package ai implements provider adapters (anthropic, openai-compatible,
// gemini) behind a single streaming Provider interface, plus SSE parsing,
// retry/backoff, context-overflow adaptation, message normalization and
// the model-price catalog.
package ai

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

// RetryInfo describes one scheduled retry attempt after a transient failure.
type RetryInfo struct {
	Attempt     int
	MaxAttempts int
	StatusCode  int
	Wait        time.Duration
	Reason      string
}

// ChatRequest is a single chat completion request. Model is a bare model
// id (no provider prefix).
type ChatRequest struct {
	Model           string
	Messages        []schema.Message
	Tools           []ToolDef
	System          string
	MaxTokens       int
	ThinkingBudget  int
	ReasoningEffort string
	// CacheKey is a stable per-session routing hint for supported providers.
	CacheKey string
	OnRetry  func(RetryInfo)
	OnStatus func(string)
}

// ThinkingBudget maps the configured effort to a bounded token budget for
// budget-based adapters. An unset effort preserves the provider's defaults.
func ThinkingBudget(effort string, maxTokens int) int {
	budget := map[string]int{
		"minimal": 1024, "low": 2048, "medium": 4096,
		"high": 8192, "xhigh": 16384, "max": 24576, "ultra": 32768,
	}[effort]
	if budget == 0 || maxTokens <= 1024 {
		return 0
	}
	headroom := maxTokens / 4
	if headroom > 4096 {
		headroom = 4096
	}
	if headroom < 1024 {
		headroom = 1024
	}
	if available := maxTokens - headroom; budget > available {
		budget = available
		if budget < 1024 {
			budget = 1024
		}
	}
	return budget
}

// ToolDef describes a callable tool exposed to the model.
type ToolDef struct {
	Name        string
	Description string
	Parameters  map[string]any
}

// ProviderConfig describes one provider endpoint.
type ProviderConfig struct {
	Type     string                       `json:"type"` // anthropic | openai-responses | openai-compatible | gemini
	Name     string                       `json:"name,omitempty"`
	BaseURL  string                       `json:"baseURL"`
	APIKey   string                       `json:"apiKey,omitempty"`
	Headers  map[string]string            `json:"headers,omitempty"`
	Models   map[string]schema.ModelPrice `json:"models,omitempty"`
	Disabled bool                         `json:"disabled,omitempty"`
	// NoAuth marks endpoints that never need a key (e.g. ollama).
	NoAuth bool `json:"noAuth,omitempty"`
	// EnvVar is the environment variable holding the API key; used for
	// fail-fast error hints.
	EnvVar string `json:"envVar,omitempty"`
}

// Provider is one streaming chat backend.
type Provider interface {
	Chat(ctx context.Context, req ChatRequest) (chan schema.AiEvent, error)
	Close() error
}

// Presets are the built-in provider configurations keyed by preset name.
var Presets = map[string]ProviderConfig{
	"anthropic":  {Type: "anthropic", Name: "anthropic", BaseURL: "https://api.anthropic.com", EnvVar: "ANTHROPIC_API_KEY"},
	"openai":     {Type: "openai-responses", Name: "openai", BaseURL: "https://api.openai.com/v1", EnvVar: "OPENAI_API_KEY"},
	"gemini":     {Type: "gemini", Name: "gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta", EnvVar: "GEMINI_API_KEY"},
	"groq":       {Type: "openai-compatible", Name: "groq", BaseURL: "https://api.groq.com/openai/v1", EnvVar: "GROQ_API_KEY"},
	"deepseek":   {Type: "openai-compatible", Name: "deepseek", BaseURL: "https://api.deepseek.com", EnvVar: "DEEPSEEK_API_KEY"},
	"openrouter": {Type: "openai-compatible", Name: "openrouter", BaseURL: "https://openrouter.ai/api/v1", EnvVar: "OPENROUTER_API_KEY"},
	"ollama":     {Type: "openai-compatible", Name: "ollama", BaseURL: "http://localhost:11434/v1", NoAuth: true},
	"llamacpp":   {Type: "openai-compatible", Name: "llamacpp", BaseURL: "http://localhost:8080/v1", NoAuth: true},
	"vllm":       {Type: "openai-compatible", Name: "vllm", BaseURL: "http://localhost:8000/v1", NoAuth: true},
}

// ParseModelRef splits a "provider/id" model reference into its parts.
// A reference without "/" has an empty provider.
func ParseModelRef(ref string) (providerName, modelID string) {
	i := strings.Index(ref, "/")
	if i < 0 {
		return "", ref
	}
	return ref[:i], ref[i+1:]
}

// NewProvider builds a Provider from cfg. Unknown types yield an error.
func NewProvider(cfg ProviderConfig) (Provider, error) {
	if cfg.BaseURL == "" && cfg.Type == "gemini" {
		cfg.BaseURL = Presets["gemini"].BaseURL
	}
	if cfg.BaseURL == "" {
		return nil, fmt.Errorf("ai: provider %q: baseURL is required", cfg.Name)
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("ai: provider %q: invalid baseURL %q", cfg.Name, cfg.BaseURL)
	}
	typ := cfg.Type
	if typ == "gemini" && strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/openai") {
		typ = "openai-compatible"
	}
	switch typ {
	case "anthropic":
		return newAnthropicProvider(cfg), nil
	case "openai-compatible":
		return newOpenAIProvider(cfg), nil
	case "openai-responses":
		return newResponsesProvider(cfg), nil
	case "gemini":
		return newGeminiProvider(cfg), nil
	default:
		return nil, fmt.Errorf("ai: unknown provider type %q", cfg.Type)
	}
}

// baseProvider carries configuration and learned per-model output ceilings
// shared across concurrent Chat calls.
type baseProvider struct {
	cfg              ProviderConfig
	learnedMaxMu     sync.Mutex
	learnedMaxTokens map[string]int
}

func (b *baseProvider) learnedMaxTokensFor(model string) int {
	if model == "" {
		return 0
	}
	b.learnedMaxMu.Lock()
	defer b.learnedMaxMu.Unlock()
	return b.learnedMaxTokens[model]
}

func (b *baseProvider) recordLearnedMaxTokens(model string, capTok int) {
	if model == "" || capTok < minMaxTokens {
		return
	}
	b.learnedMaxMu.Lock()
	defer b.learnedMaxMu.Unlock()
	if b.learnedMaxTokens == nil {
		b.learnedMaxTokens = map[string]int{}
	}
	if prev, ok := b.learnedMaxTokens[model]; !ok || capTok < prev {
		b.learnedMaxTokens[model] = capTok
	}
}

func (b *baseProvider) Close() error { return nil }

// envKey returns the environment variable name to hint at in fail-fast
// errors.
func (b *baseProvider) envKey() string {
	if b.cfg.EnvVar != "" {
		return b.cfg.EnvVar
	}
	switch b.cfg.Type {
	case "anthropic":
		return "ANTHROPIC_API_KEY"
	case "gemini":
		return "GEMINI_API_KEY"
	default:
		return "OPENAI_API_KEY"
	}
}
