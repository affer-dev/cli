package local

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

// CapabilityProfile encodes local model limits and behavior used to adapt prompt
// budgets, compaction thresholds, and tool guidance without cloud assumptions.
type CapabilityProfile struct {
	Provider              string  `json:"provider"`
	ModelID               string  `json:"modelId"`
	Family                string  `json:"family"`
	ParameterSize         string  `json:"parameterSize,omitempty"`
	Quantization          string  `json:"quantization,omitempty"`
	ContextWindow         int     `json:"contextWindow"`
	DefaultMaxTokens      int     `json:"defaultMaxTokens"`
	SupportsTools         bool    `json:"supportsTools"`
	SupportsThinking      bool    `json:"supportsThinking"`
	SupportsVision        bool    `json:"supportsVision"`
	RecommendedMapBudget  int     `json:"recommendedMapBudget"`
	CompactThresholdRatio float64 `json:"compactThresholdRatio"`
	Source                string  `json:"source"` // "probe" | "heuristic"
}

// ResolveProfile blends live server probe data (when non-nil) with local model
// family capability defaults and adapts budgets cleanly to context size.
func ResolveProfile(provider, modelID string, probed *DiscoveredModel, configuredMapBudget int) CapabilityProfile {
	base := heuristicForModel(modelID)
	base.Provider = provider
	base.ModelID = modelID
	base.Source = "heuristic"

	if probed != nil {
		base.Source = "probe"
		if probed.Family != "" {
			base.Family = probed.Family
		}
		if probed.ParameterSize != "" {
			base.ParameterSize = probed.ParameterSize
		}
		if probed.Quantization != "" {
			base.Quantization = probed.Quantization
		}
		if probed.ContextWindow > 0 {
			base.ContextWindow = probed.ContextWindow
		}
		if probed.ToolsKnown {
			base.SupportsTools = probed.SupportsTools
		}
		if probed.SupportsThinking {
			base.SupportsThinking = true
		}
		if probed.SupportsVision {
			base.SupportsVision = true
		}
	}

	if base.DefaultMaxTokens <= 0 || base.DefaultMaxTokens > base.ContextWindow/2 {
		maxTok := base.ContextWindow / 4
		if maxTok > 8192 {
			maxTok = 8192
		}
		if maxTok < 1024 {
			maxTok = 1024
		}
		base.DefaultMaxTokens = maxTok
	}
	base.RecommendedMapBudget = AdaptMapBudget(base.ContextWindow, configuredMapBudget)
	base.CompactThresholdRatio = CompactRatio(base.ContextWindow)
	return base
}

func heuristicForModel(modelID string) CapabilityProfile {
	low := strings.ToLower(strings.TrimSpace(modelID))
	switch {
	case strings.Contains(low, "qwen3"):
		return CapabilityProfile{Family: "qwen3", ContextWindow: 40960, DefaultMaxTokens: 8192, SupportsTools: true, SupportsThinking: true}
	case strings.Contains(low, "qwen2.5-coder"), strings.Contains(low, "qwen2.5"):
		return CapabilityProfile{Family: "qwen2.5", ContextWindow: 32768, DefaultMaxTokens: 8192, SupportsTools: true}
	case strings.Contains(low, "deepseek-r1"):
		return CapabilityProfile{Family: "deepseek-r1", ContextWindow: 65536, DefaultMaxTokens: 8192, SupportsTools: false, SupportsThinking: true}
	case strings.Contains(low, "deepseek"):
		return CapabilityProfile{Family: "deepseek", ContextWindow: 65536, DefaultMaxTokens: 8192, SupportsTools: true}
	case strings.Contains(low, "llama4"), strings.Contains(low, "llama-4"):
		return CapabilityProfile{Family: "llama4", ContextWindow: 131072, DefaultMaxTokens: 8192, SupportsTools: true, SupportsVision: true}
	case strings.Contains(low, "llama3.2"):
		return CapabilityProfile{Family: "llama3.2", ContextWindow: 32768, DefaultMaxTokens: 4096, SupportsTools: true}
	case strings.Contains(low, "llama3"), strings.Contains(low, "llama-3"):
		return CapabilityProfile{Family: "llama3", ContextWindow: 131072, DefaultMaxTokens: 8192, SupportsTools: true}
	case strings.Contains(low, "gemma4"), strings.Contains(low, "gemma-4"):
		return CapabilityProfile{Family: "gemma4", ContextWindow: 131072, DefaultMaxTokens: 8192, SupportsTools: true, SupportsThinking: true, SupportsVision: true}
	case strings.Contains(low, "gemma3"), strings.Contains(low, "gemma-3"):
		return CapabilityProfile{Family: "gemma3", ContextWindow: 32768, DefaultMaxTokens: 4096, SupportsTools: false, SupportsVision: true}
	case strings.Contains(low, "codestral"), strings.Contains(low, "devstral"), strings.Contains(low, "mistral"):
		return CapabilityProfile{Family: "mistral", ContextWindow: 32768, DefaultMaxTokens: 8192, SupportsTools: true}
	case strings.Contains(low, "phi4"), strings.Contains(low, "phi-4"), strings.Contains(low, "phi3"):
		return CapabilityProfile{Family: "phi", ContextWindow: 16384, DefaultMaxTokens: 4096, SupportsTools: false}
	case strings.Contains(low, "gpt-oss"):
		return CapabilityProfile{Family: "gpt-oss", ContextWindow: 131072, DefaultMaxTokens: 8192, SupportsTools: true, SupportsThinking: true}
	default:
		return CapabilityProfile{Family: "local", ContextWindow: 16384, DefaultMaxTokens: 4096, SupportsTools: true}
	}
}

// AdaptMapBudget scales the repo-map token budget down so constrained local
// models (8k-32k n_ctx) retain headroom for code and conversation turns.
func AdaptMapBudget(contextWindow, configuredBudget int) int {
	if configuredBudget <= 0 {
		return 0
	}
	if contextWindow <= 0 {
		return configuredBudget
	}
	switch {
	case contextWindow <= 8192:
		if configuredBudget > 450 {
			return 450
		}
	case contextWindow <= 16384:
		if configuredBudget > 800 {
			return 800
		}
	case contextWindow <= 32768:
		if configuredBudget > 1200 {
			return 1200
		}
	}
	return configuredBudget
}

// CompactRatio chooses an earlier compaction threshold for small local context
// windows so single large tool outputs do not overflow GGUF slot limits.
func CompactRatio(contextWindow int) float64 {
	if contextWindow > 0 && contextWindow <= 16384 {
		return 0.72
	}
	return 0.80
}

// ToModelPrice converts a resolved CapabilityProfile into zero-cost ModelPrice
// metadata consumed by adapters and context budgeting.
func ToModelPrice(p CapabilityProfile) schema.ModelPrice {
	return schema.ModelPrice{
		ContextWindow:       p.ContextWindow,
		DefaultMaxTokens:    p.DefaultMaxTokens,
		CanReason:           p.SupportsThinking,
		SupportsAttachments: p.SupportsVision,
		PricingUnknown:      false, // local inference carries $0 API cost
	}
}

// PromptHint returns a concise runtime prompt note when local hardware limits
// call for tighter context discipline. Returns "" for unconstrained profiles.
func PromptHint(p CapabilityProfile) string {
	var parts []string
	if p.ContextWindow > 0 && p.ContextWindow <= 16384 {
		parts = append(parts, fmt.Sprintf("Context window is constrained (%d tokens): keep file reads tightly bounded by offset/limit and avoid dumping large outputs.", p.ContextWindow))
	}
	if !p.SupportsTools {
		parts = append(parts, "Native tool calling is disabled in this local model profile: respond with direct guidance or concise patches when tool invocation is unavailable.")
	}
	if len(parts) == 0 {
		return ""
	}
	return "[Local model profile: " + p.ModelID + "]\n" + strings.Join(parts, " ")
}

// EnrichModelPrice probes a reachable local inference endpoint within a short
// bounded timeout and updates ModelPrice and CapabilityProfile from live server
// metadata when available. If probing fails, non-zero fallback dimensions are kept.
func EnrichModelPrice(ctx context.Context, providerName, baseURL, modelID string, fallback schema.ModelPrice, configuredMapBudget int) (schema.ModelPrice, *CapabilityProfile) {
	if !IsLocalProvider(providerName, baseURL) {
		return fallback, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()

	var probed *DiscoveredModel
	if dm, err := ProbeModel(pctx, providerName, baseURL, modelID); err == nil {
		probed = dm
	}
	prof := ResolveProfile(providerName, modelID, probed, configuredMapBudget)
	out := ToModelPrice(prof)
	if probed == nil && fallback.ContextWindow > 0 {
		out.ContextWindow = fallback.ContextWindow
		if fallback.DefaultMaxTokens > 0 {
			out.DefaultMaxTokens = fallback.DefaultMaxTokens
		}
		prof.ContextWindow = out.ContextWindow
		prof.DefaultMaxTokens = out.DefaultMaxTokens
		prof.RecommendedMapBudget = AdaptMapBudget(out.ContextWindow, configuredMapBudget)
		prof.CompactThresholdRatio = CompactRatio(out.ContextWindow)
	}
	out.PricingUnknown = false
	return out, &prof
}
