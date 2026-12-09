package ai

import (
	"regexp"
	"slices"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

// Model contracts checked against the providers' reasoning/thinking guides on
// 2026-12-01. Only documented model limits are applied; unknown model IDs retain
// the requested effort so future releases are not silently downgraded.
// https://developers.openai.com/api/docs/guides/reasoning
// https://platform.claude.com/docs/en/build-with-claude/effort
// https://ai.google.dev/gemini-api/docs/thinking
var modelSnapshotSuffix = regexp.MustCompile(`-(?:\d{4}-\d{2}-\d{2}|\d{8})$`)

func effortModelID(model string) string {
	return modelSnapshotSuffix.ReplaceAllString(strings.ToLower(model), "")
}

// ultra is a harness preference, not an API effort value.
func apiEffort(effort string) string {
	if effort == "ultra" {
		return "max"
	}
	return effort
}

func effortRank(level string) int {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "none":
		return 0
	case "minimal":
		return 1
	case "low":
		return 2
	case "medium":
		return 3
	case "high":
		return 4
	case "xhigh":
		return 5
	case "max":
		return 6
	case "ultra":
		return 7
	default:
		return -1
	}
}

// SupportedEfforts returns the ordered reasoning effort levels genuinely
// supported by (provider, model, price). Non-reasoning models return nil.
// "ultra" is never returned because it is not a provider API tier.
func SupportedEfforts(provider, model string, price schema.ModelPrice) []string {
	prov := strings.ToLower(strings.TrimSpace(provider))
	mod := strings.TrimSpace(model)
	if mod == "" {
		return nil
	}

	switch prov {
	case "anthropic":
		id := effortModelID(mod)
		if claudeAdaptiveThinkingModel(mod) {
			switch id {
			case "claude-opus-4-6", "claude-sonnet-4-6", "claude-mythos-preview":
				return []string{"low", "medium", "high", "max"}
			default:
				return []string{"low", "medium", "high", "xhigh", "max"}
			}
		}
		if id == "claude-opus-4-5" {
			return []string{"low", "medium", "high"}
		}
		switch id {
		case "claude-opus-4", "claude-opus-4-0", "claude-opus-4-1",
			"claude-sonnet-4", "claude-sonnet-4-0", "claude-sonnet-4-5", "claude-haiku-4-5":
			return []string{"minimal", "low", "medium", "high"}
		}
		if price.CanReason {
			return []string{"minimal", "low", "medium", "high"}
		}
		return nil

	case "gemini":
		id := geminiThinkingModel(mod)
		switch id {
		case "gemini-4-hydrogen", "gemini-4-neon":
			return []string{"low", "medium", "high", "xhigh"}
		case "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash",
			"gemini-3.1-pro-preview", "gemini-3.1-pro-preview-customtools":
			return []string{"low", "medium", "high"}
		case "gemini-3-pro-preview":
			return []string{"low", "high"}
		case "gemini-3.1-flash-lite-image":
			return []string{"minimal", "high"}
		case "gemini-3.6-flash", "gemini-3.5-flash-lite", "gemini-3.1-flash-lite", "gemini-3-flash-preview":
			return []string{"minimal", "low", "medium", "high"}
		case "gemini-2.5-flash-lite":
			return []string{"minimal", "low", "medium", "high"}
		case "gemini-2.0-flash":
			return nil
		}
		if strings.HasPrefix(id, "gemini-2.0-") || strings.HasPrefix(id, "gemini-1.") {
			return nil
		}
		if price.CanReason {
			return []string{"minimal", "low", "medium", "high", "xhigh"}
		}
		return nil

	case "openrouter":
		if price.CanReason {
			return []string{"minimal", "low", "medium", "high", "xhigh", "max"}
		}
		return nil

	default:
		// OpenAI and OpenAI-compatible providers (groq, deepseek, ollama, custom).
		id := strings.TrimPrefix(effortModelID(mod), "openai/")
		switch id {
		case "o1-mini", "o1-preview",
			"gpt-4", "gpt-4-turbo", "gpt-4-turbo-preview", "gpt-4-vision-preview", "gpt-4-32k",
			"gpt-4o", "gpt-4o-mini", "gpt-4o-search-preview", "gpt-4o-mini-search-preview", "chatgpt-4o-latest",
			"gpt-4.1", "gpt-4.1-mini", "gpt-4.1-nano", "gpt-3.5-turbo", "gpt-3.5-turbo-16k":
			return nil
		case "gpt-5-pro":
			return []string{"high"}
		case "gpt-5.2-pro", "gpt-5.4-pro", "gpt-5.5-pro":
			return []string{"medium", "high", "xhigh"}
		case "o1", "o3", "o3-mini", "o4-mini", "gpt-oss-20b", "gpt-oss-120b",
			"gpt-5.1", "gpt-5.1-codex", "gpt-5.1-codex-mini", "gpt-5-codex":
			return []string{"low", "medium", "high"}
		case "gpt-5", "gpt-5-mini", "gpt-5-nano":
			return []string{"minimal", "low", "medium", "high"}
		case "gpt-5.1-codex-max", "gpt-5.2", "gpt-5.2-codex", "gpt-5.3-codex",
			"gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano", "gpt-5.5":
			return []string{"low", "medium", "high", "xhigh"}
		case "gpt-6-astra", "gpt-6.1-sol", "gpt-6.2-astra", "gpt-6.2-sol",
			"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "gpt-6-sol", "gpt-6-luna", "gpt-6.1-terra":
			return []string{"low", "medium", "high", "xhigh", "max"}
		}
		if price.CanReason {
			if prov == "deepseek" || prov == "groq" || prov == "ollama" {
				return []string{"low", "medium", "high"}
			}
			return []string{"minimal", "low", "medium", "high", "xhigh", "max"}
		}
		return nil
	}
}

// MaxEffort returns the highest supported reasoning effort level for the model,
// or "" if the model does not support reasoning effort.
func MaxEffort(provider, model string, price schema.ModelPrice) string {
	levels := SupportedEfforts(provider, model, price)
	if len(levels) == 0 {
		return ""
	}
	return levels[len(levels)-1]
}

// EffectiveEffort resolves requested effort against the model's supported
// effort contract, clamping unsupported values (including "ultra") to the
// model's real supported level. Returns "" when requested is empty/default or
// when the model does not support reasoning effort.
func EffectiveEffort(provider, model, requested string, price schema.ModelPrice) string {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "" || req == "default" || req == "auto" || req == "reset" {
		return ""
	}
	levels := SupportedEfforts(provider, model, price)
	if len(levels) == 0 {
		return ""
	}
	if req == "ultra" {
		return levels[len(levels)-1]
	}
	if slices.Contains(levels, req) {
		return req
	}

	// Prefer the provider's exact wire mapping when it lands on a supported level.
	prov := strings.ToLower(strings.TrimSpace(provider))
	var mapped string
	switch prov {
	case "anthropic":
		mapped = claudeOutputEffort(model, req)
	case "gemini":
		mapped = geminiThinkingLevel(model, req)
	default:
		mapped = openAIReasoningEffort(prov, model, req)
	}
	if mapped != "" && slices.Contains(levels, mapped) {
		return mapped
	}

	// Fallback: clamp by canonical effort rank.
	r := effortRank(req)
	if r < 0 {
		return ""
	}
	if r <= effortRank(levels[0]) {
		return levels[0]
	}
	if r >= effortRank(levels[len(levels)-1]) {
		return levels[len(levels)-1]
	}
	best := levels[0]
	for _, lv := range levels {
		if effortRank(lv) <= r {
			best = lv
		}
	}
	return best
}

func openAIReasoningEffort(provider, model, effort string) string {
	effort = apiEffort(effort)
	if effort == "" {
		return ""
	}
	// OpenRouter has its own normalized effort contract, including max.
	// https://openrouter.ai/docs/guides/best-practices/reasoning-tokens
	if provider == "openrouter" {
		return effort
	}
	id := strings.TrimPrefix(effortModelID(model), "openai/")
	switch id {
	case "o1-mini", "o1-preview":
		return ""
	case "gpt-4", "gpt-4-turbo", "gpt-4-turbo-preview", "gpt-4-vision-preview", "gpt-4-32k",
		"gpt-4o", "gpt-4o-mini", "gpt-4o-search-preview", "gpt-4o-mini-search-preview", "chatgpt-4o-latest",
		"gpt-4.1", "gpt-4.1-mini", "gpt-4.1-nano", "gpt-3.5-turbo", "gpt-3.5-turbo-16k":
		return ""
	case "gpt-5-pro":
		return "high"
	case "gpt-5.2-pro", "gpt-5.4-pro", "gpt-5.5-pro":
		switch effort {
		case "none", "minimal", "low":
			return "medium"
		case "max":
			return "xhigh"
		}
	case "o1", "o3", "o3-mini", "o4-mini", "gpt-oss-20b", "gpt-oss-120b",
		"gpt-5.1", "gpt-5.1-codex", "gpt-5.1-codex-mini", "gpt-5-codex":
		switch effort {
		case "minimal":
			return "low"
		case "xhigh", "max":
			return "high"
		case "none":
			if id != "gpt-5.1" {
				return "low"
			}
		}
	case "gpt-5", "gpt-5-mini", "gpt-5-nano":
		switch effort {
		case "none":
			return "minimal"
		case "xhigh", "max":
			return "high"
		}
	case "gpt-5.1-codex-max", "gpt-5.2", "gpt-5.2-codex", "gpt-5.3-codex",
		"gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano", "gpt-5.5":
		if effort == "max" {
			return "xhigh"
		}
		if effort == "minimal" {
			return "low"
		}
	case "gpt-6-astra", "gpt-6.1-sol", "gpt-6.2-astra", "gpt-6.2-sol":
		if effort == "none" || effort == "minimal" {
			return "low"
		}
	case "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "gpt-6-sol", "gpt-6-luna", "gpt-6.1-terra":
		if effort == "minimal" {
			return "low"
		}
	}
	return effort
}

func claudeAdaptiveThinkingModel(model string) bool {
	id := effortModelID(model)
	switch id {
	case "claude-opus-4", "claude-opus-4-0", "claude-opus-4-1", "claude-opus-4-5",
		"claude-sonnet-4", "claude-sonnet-4-0", "claude-sonnet-4-5", "claude-haiku-4-5":
		return false
	}
	if strings.HasPrefix(id, "claude-3") || strings.HasPrefix(id, "claude-2") || strings.HasPrefix(id, "claude-instant") {
		return false
	}
	return strings.HasPrefix(id, "claude-")
}

func claudeOutputEffort(model, effort string) string {
	id := effortModelID(model)
	if effort == "" || !claudeAdaptiveThinkingModel(model) && id != "claude-opus-4-5" {
		return ""
	}
	effort = apiEffort(effort)
	if effort == "minimal" || effort == "none" {
		return "low"
	}
	if id == "claude-opus-4-5" && (effort == "max" || effort == "xhigh") {
		return "high"
	}
	if effort == "xhigh" && (id == "claude-opus-4-6" || id == "claude-sonnet-4-6" || id == "claude-mythos-preview") {
		return "high"
	}
	return effort
}

// The provider routes these deprecated IDs to their replacements as of
// 2026-12-01. Keep accepting the IDs, using the replacement's thinking contract.
func geminiThinkingModel(model string) string {
	switch id := strings.TrimPrefix(strings.ToLower(model), "models/"); id {
	case "gemini-2.5-pro":
		return "gemini-3.8-flash"
	case "gemini-2.5-flash":
		return "gemini-3.5-flash-lite"
	case "gemini-3.5-flash":
		return "gemini-3.6-flash"
	default:
		return id
	}
}

func geminiUsesThinkingBudget(model string) bool {
	return strings.HasPrefix(geminiThinkingModel(model), "gemini-2.5-")
}

func geminiThinkingLevel(model, effort string) string {
	effort = apiEffort(effort)
	id := geminiThinkingModel(model)
	switch id {
	case "gemini-4-hydrogen", "gemini-4-neon":
		if effort == "max" {
			return "xhigh"
		}
		if effort == "minimal" || effort == "none" {
			return "low"
		}
	case "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash", "gemini-3.1-pro-preview", "gemini-3.1-pro-preview-customtools":
		if effort == "max" || effort == "xhigh" {
			return "high"
		}
		if effort == "minimal" || effort == "none" {
			return "low"
		}
	case "gemini-3-pro-preview":
		switch effort {
		case "none", "minimal":
			return "low"
		case "medium", "xhigh", "max":
			return "high"
		}
	case "gemini-3.1-flash-lite-image":
		if effort == "low" || effort == "none" {
			return "minimal"
		}
		if effort == "medium" || effort == "xhigh" || effort == "max" {
			return "high"
		}
	case "gemini-3.6-flash", "gemini-3.5-flash-lite", "gemini-3.1-flash-lite", "gemini-3-flash-preview":
		if effort == "max" || effort == "xhigh" {
			return "high"
		}
		if effort == "none" {
			return "minimal"
		}
	}
	if effort == "max" {
		// MAX is not a generateContent ThinkingLevel enum value. Future
		// models receive XHIGH rather than inheriting an older HIGH cap.
		return "xhigh"
	}
	return effort
}
