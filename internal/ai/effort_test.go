package ai

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/test/mockapi"
)

func wireObject(t *testing.T, data []byte, err error) map[string]any {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestEffortBudgetsAndProviderDefaults(t *testing.T) {
	previous := 0
	for _, effort := range []string{"minimal", "low", "medium", "high", "xhigh", "max"} {
		budget := ThinkingBudget(effort, 32768)
		if budget <= previous || budget >= 32768 {
			t.Fatalf("effort %s has invalid budget %d after %d", effort, budget, previous)
		}
		previous = budget
	}
	for _, max := range []int{1025, 2048, 4096, 8192} {
		if budget := ThinkingBudget("max", max); budget < 1024 || budget >= max {
			t.Fatalf("budget %d must fit within maxTokens=%d", budget, max)
		}
	}
	if ThinkingBudget("", 8192) != 0 || ThinkingBudget("high", 1024) != 0 {
		t.Fatal("unset effort and insufficient token limits must not enable manual thinking")
	}
	openai := newOpenAIProvider(ProviderConfig{})
	data, err := openai.buildBody(ChatRequest{Model: "model"}, nil, 4096)
	body := wireObject(t, data, err)
	if body["reasoning_effort"] != nil || body["reasoning"] != nil {
		t.Fatalf("unset effort changed provider defaults: %v", body)
	}
}

func TestEffortReachesProviderWireRequests(t *testing.T) {
	req := ChatRequest{Model: "model", MaxTokens: 16384, ReasoningEffort: "high", ThinkingBudget: ThinkingBudget("high", 16384)}
	openai := newOpenAIProvider(ProviderConfig{Name: "openai"})
	data, err := openai.buildBody(req, nil, req.MaxTokens)
	body := wireObject(t, data, err)
	if body["reasoning_effort"] != "high" {
		t.Fatalf("OpenAI effort missing: %v", body)
	}
	router := newOpenAIProvider(ProviderConfig{Name: "openrouter"})
	req.ReasoningEffort = "max"
	data, err = router.buildBody(req, nil, req.MaxTokens)
	body = wireObject(t, data, err)
	if body["reasoning"].(map[string]any)["effort"] != "max" || body["reasoning_effort"] != nil {
		t.Fatalf("OpenRouter effort must use its reasoning object: %v", body)
	}
	req.ReasoningEffort = "high"
	anthropic := newAnthropicProvider(ProviderConfig{})
	req.Model = "claude-sonnet-4-5"
	data, err = anthropic.buildBody(req, nil, req.MaxTokens, true)
	body = wireObject(t, data, err)
	thinking := body["thinking"].(map[string]any)
	if thinking["type"] != "enabled" || thinking["budget_tokens"] != float64(req.ThinkingBudget) {
		t.Fatalf("manual Claude thinking missing: %v", body)
	}
	req.Model = "claude-sonnet-4-6"
	data, err = anthropic.buildBody(req, nil, req.MaxTokens, true)
	body = wireObject(t, data, err)
	if body["thinking"].(map[string]any)["type"] != "adaptive" ||
		body["output_config"].(map[string]any)["effort"] != "high" {
		t.Fatalf("adaptive Claude thinking missing: %v", body)
	}
	gemini := newGeminiProvider(ProviderConfig{})
	req.Model = "gemini-2.5-flash-lite"
	data, err = gemini.buildBody(req, nil, req.MaxTokens, true)
	body = wireObject(t, data, err)
	tc := body["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if tc["thinkingBudget"] != float64(req.ThinkingBudget) {
		t.Fatalf("Gemini budget missing: %v", body)
	}
	req.Model = "gemini-3-pro-preview"
	data, err = gemini.buildBody(req, nil, req.MaxTokens, true)
	body = wireObject(t, data, err)
	tc = body["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if tc["thinkingLevel"] != "HIGH" || tc["thinkingBudget"] != nil {
		t.Fatalf("Gemini 3 must use a thinking level instead of budget: %v", body)
	}
}

func TestAdaptiveEffortModelLimits(t *testing.T) {
	for _, tc := range []struct{ model, effort, want string }{
		{"claude-opus-4-6", "max", "max"},
		{"claude-sonnet-4-6", "max", "max"},
		{"claude-sonnet-4-6", "minimal", "low"},
		{"claude-opus-4-6", "xhigh", "high"},
		{"claude-opus-4-7", "xhigh", "xhigh"},
		{"claude-sonnet-4-5", "high", ""},
		{"claude-3-7-sonnet-latest", "high", ""},
	} {
		if got := claudeOutputEffort(tc.model, tc.effort); got != tc.want {
			t.Errorf("%s/%s: got %q, want %q", tc.model, tc.effort, got, tc.want)
		}
	}
}

func TestOpenAIModelEffortContracts(t *testing.T) {
	for _, tc := range []struct{ provider, model, effort, want string }{
		{"openai", "gpt-4o", "high", ""},
		{"openai", "gpt-4.1-2025-04-14", "max", ""},
		{"openai", "o3-mini", "minimal", "low"},
		{"openai", "o4-mini", "ultra", "high"},
		{"openai", "gpt-5", "minimal", "minimal"},
		{"openai", "gpt-5", "max", "high"},
		{"openai", "gpt-5.1", "minimal", "low"},
		{"openai", "gpt-5.2", "ultra", "xhigh"},
		{"openai", "gpt-5-pro", "low", "high"},
		{"openai", "gpt-5.5-pro", "low", "medium"},
		{"openai", "gpt-5.6-sol", "max", "max"},
		{"openai", "gpt-6.2-sol", "max", "max"},
		{"openai", "gpt-6.2-astra", "ultra", "max"},
		{"openai", "gpt-6.1-sol", "minimal", "low"},
		{"openai", "gpt-6.1-terra", "none", "none"},
		{"openrouter", "anthropic/claude-sonnet-5.5", "ultra", "max"},
		{"openai", "gpt-99-future", "xhigh", "xhigh"},
		{"openai", "gpt-4.99-future", "max", "max"},
		{"custom", "new-reasoner", "ultra", "max"},
	} {
		if got := openAIReasoningEffort(tc.provider, tc.model, tc.effort); got != tc.want {
			t.Errorf("%s/%s/%s: got %q, want %q", tc.provider, tc.model, tc.effort, got, tc.want)
		}
	}
}

func TestCurrentClaudeThinkingContracts(t *testing.T) {
	p := newAnthropicProvider(ProviderConfig{})
	for _, model := range []string{"claude-sonnet-5-5", "claude-opus-5-5", "claude-haiku-5-5", "claude-fable-5-2", "claude-mythos-5-2", "claude-future-9"} {
		for _, effort := range []string{"", "xhigh", "ultra"} {
			req := ChatRequest{Model: model, ThinkingBudget: 2048, ReasoningEffort: effort}
			data, err := p.buildBody(req, nil, 32768, true)
			body := wireObject(t, data, err)
			thinking := body["thinking"].(map[string]any)
			if thinking["type"] != "adaptive" || thinking["budget_tokens"] != nil {
				t.Fatalf("%s/%s: adaptive-only model used manual thinking: %v", model, effort, body)
			}
			if effort != "" && body["output_config"].(map[string]any)["effort"] != apiEffort(effort) {
				t.Fatalf("%s/%s: effort missing: %v", model, effort, body)
			}
		}
		data, err := p.buildBody(ChatRequest{Model: model}, nil, 32768, false)
		if body := wireObject(t, data, err); body["thinking"] != nil || body["output_config"] != nil {
			t.Fatalf("unset effort changed %s defaults: %v", model, body)
		}
	}
}

func TestGeminiModelThinkingContracts(t *testing.T) {
	p := newGeminiProvider(ProviderConfig{})
	for _, tc := range []struct{ model, effort, want string }{
		{"gemini-4-hydrogen", "ultra", "XHIGH"},
		{"gemini-4-neon", "xhigh", "XHIGH"},
		{"gemini-4-carbon", "max", "HIGH"},
		{"gemini-4-argon", "minimal", "LOW"},
		{"gemini-3.8-flash", "minimal", "LOW"},
		{"gemini-3.1-pro-preview", "medium", "MEDIUM"},
		{"gemini-3-pro-preview", "medium", "HIGH"},
		{"gemini-3-flash-preview", "minimal", "MINIMAL"},
		{"gemini-2.5-pro", "minimal", "LOW"},
		{"gemini-2.5-flash", "minimal", "MINIMAL"},
		{"gemini-99-future", "xhigh", "XHIGH"},
		{"gemini-99-future", "ultra", "XHIGH"},
	} {
		req := ChatRequest{Model: tc.model, ReasoningEffort: tc.effort, ThinkingBudget: 8192}
		data, err := p.buildBody(req, nil, 65536, true)
		body := wireObject(t, data, err)
		thinking := body["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
		if thinking["thinkingLevel"] != tc.want || thinking["thinkingBudget"] != nil {
			t.Errorf("%s/%s: got %v, want level %s without budget", tc.model, tc.effort, thinking, tc.want)
		}
	}
	data, err := p.buildBody(ChatRequest{Model: "gemini-4-hydrogen"}, nil, 65536, false)
	if body := wireObject(t, data, err); body["generationConfig"].(map[string]any)["thinkingConfig"] != nil {
		t.Fatalf("unset effort changed Gemini defaults: %v", body)
	}
}

func TestGeminiExplicitEffortErrorDoesNotDowngrade(t *testing.T) {
	mock := mockapi.MockGemini(mockapi.Scenario{Responses: []mockapi.Response{
		{Status: 400, Body: `{"error":{"message":"Thinking level not supported"}}`},
		{Events: []string{`{"candidates":[{"finishReason":"STOP"}]}`}},
	}})
	defer mock.Close()
	p := newGeminiProvider(cfgFor(mock.URL, "gemini"))
	req := ChatRequest{Model: "gemini-4-hydrogen", ReasoningEffort: "high"}
	evs := collect(mustChat(t, p, req))
	if mock.Count() != 1 || stopOf(evs) != "" {
		t.Fatalf("explicit effort was silently retried: requests=%d events=%+v", mock.Count(), evs)
	}
	if len(evs) == 0 || evs[0].Type != "error" || !strings.Contains(evs[0].Message, "Thinking level") {
		t.Fatalf("thinking failure not surfaced: %+v", evs)
	}
}

func TestGeminiSignaturesReplayAndIncompleteTools(t *testing.T) {
	p := newGeminiProvider(ProviderConfig{})
	for _, finish := range []string{"STOP", "MAX_TOKENS", "CONTINUATION", ""} {
		payload := `{"candidates":[{"content":{"parts":[{"text":"final","thoughtSignature":"final-sig"},{"text":"","thought":true,"thoughtSignature":"thought-sig"},{"functionCall":{"name":"first","args":{}},"thoughtSignature":"call-sig"},{"functionCall":{"name":"second","args":{}}}]}}]}`
		end := ""
		if finish != "" {
			end = `data: {"candidates":[{"finishReason":"` + finish + `"}]}\n\n`
			end = strings.ReplaceAll(end, `\n`, "\n")
		}
		ch := make(chan schema.AiEvent, 32)
		p.stream(context.Background(), io.NopCloser(strings.NewReader("data: "+payload+"\n\n"+end)), schema.ModelPrice{}, nil, ch)
		close(ch)
		evs := collect(ch)
		var parts []schema.Part
		calls := 0
		for _, ev := range evs {
			switch ev.Type {
			case "text_delta":
				parts = append(parts, schema.Part{Type: schema.PartText, Text: ev.Text, ExtraContent: ev.ExtraContent})
			case "reasoning_delta":
				parts = append(parts, schema.Part{Type: schema.PartReasoning, Text: ev.Text, ExtraContent: ev.ExtraContent})
			case "tool_call":
				calls++
				parts = append(parts, schema.Part{Type: schema.PartToolCall, Tool: ev.Tool, Args: ev.Args, ExtraContent: ev.ExtraContent})
			}
		}
		if finish != "STOP" {
			if calls != 0 {
				t.Fatalf("%s released incomplete tools: %+v", finish, evs)
			}
			if finish == "CONTINUATION" && (stopOf(evs) != "" || evs[len(evs)-1].Type != "error") {
				t.Fatalf("continuation reported normal completion: %+v", evs)
			}
			continue
		}
		if calls != 2 {
			t.Fatalf("complete parallel calls missing: %+v", evs)
		}
		data, err := p.buildBody(ChatRequest{}, []schema.Message{{Role: schema.RoleAssistant, Parts: parts}}, 65536, false)
		body := wireObject(t, data, err)
		for _, sig := range []string{"final-sig", "thought-sig", "call-sig"} {
			if strings.Count(string(data), sig) != 1 {
				t.Fatalf("signature %q lost or duplicated: %v", sig, body)
			}
		}
	}
}

func TestGeminiUnknownPricingUsage(t *testing.T) {
	mock := mockapi.MockGemini(mockapi.Scenario{Responses: []mockapi.Response{{Events: []string{
		`{"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3},"candidates":[{"finishReason":"STOP"}]}`,
	}}}})
	defer mock.Close()
	provider := newGeminiProvider(cfgFor(mock.URL, "gemini"))
	for _, ev := range collect(mustChat(t, provider, ChatRequest{Model: "unpriced-model"})) {
		if ev.Type == "usage" && (ev.Usage == nil || !ev.Usage.PricingUnknown || ev.Usage.Cost != 0) {
			t.Fatalf("missing model price presented as free: %+v", ev.Usage)
		}
	}

	p := newGeminiProvider(ProviderConfig{})
	ch := make(chan schema.AiEvent, 8)
	payload := "data: {\"usageMetadata\":{\"promptTokenCount\":2,\"candidatesTokenCount\":3}}\n\n" +
		"data: {\"usageMetadata\":{\"promptTokenCount\":5,\"candidatesTokenCount\":7},\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n"
	p.stream(context.Background(), io.NopCloser(strings.NewReader(payload)), schema.ModelPrice{PricingUnknown: true}, nil, ch)
	close(ch)
	count := 0
	for _, ev := range collect(ch) {
		if ev.Type == "usage" {
			if ev.Usage == nil || !ev.Usage.PricingUnknown || ev.Usage.Cost != 0 {
				t.Fatalf("unknown billing presented as verified: %+v", ev.Usage)
			}
			wantInput := []int{2, 5}[count]
			if ev.Usage.Input != wantInput {
				t.Fatalf("usage event mutated after delivery: got %+v, want input=%d", ev.Usage, wantInput)
			}
			count++
		}
	}
	if count != 2 {
		t.Fatalf("usage events=%d, want 2", count)
	}
}

func TestSupportedMaxAndEffectiveEffort(t *testing.T) {
	reason := schema.ModelPrice{CanReason: true}
	noReason := schema.ModelPrice{CanReason: false}

	// Non-reasoning models return empty SupportedEfforts and "" EffectiveEffort.
	for _, tc := range []struct {
		provider, model string
		price           schema.ModelPrice
	}{
		{"openai", "gpt-4o", noReason},
		{"openai", "gpt-4.1", noReason},
		{"openai", "gpt-4.1-2025-04-14", reason}, // explicit non-reasoning contract wins
		{"gemini", "gemini-2.0-flash", noReason},
		{"openai", "unknown-non-reasoner", noReason},
		{"openrouter", "openai/gpt-4o", noReason},
	} {
		if got := SupportedEfforts(tc.provider, tc.model, tc.price); len(got) != 0 {
			t.Errorf("%s/%s: SupportedEfforts = %v, want empty", tc.provider, tc.model, got)
		}
		if got := MaxEffort(tc.provider, tc.model, tc.price); got != "" {
			t.Errorf("%s/%s: MaxEffort = %q, want empty", tc.provider, tc.model, got)
		}
		if got := EffectiveEffort(tc.provider, tc.model, "high", tc.price); got != "" {
			t.Errorf("%s/%s: EffectiveEffort(high) = %q, want empty", tc.provider, tc.model, got)
		}
		if got := EffectiveEffort(tc.provider, tc.model, "ultra", tc.price); got != "" {
			t.Errorf("%s/%s: EffectiveEffort(ultra) = %q, want empty", tc.provider, tc.model, got)
		}
	}

	// Tiered reasoning models: never advertise "ultra", clamp "ultra" to MaxEffort.
	for _, tc := range []struct {
		provider, model string
		price           schema.ModelPrice
		wantMax         string
		req, wantEff    string
	}{
		{"openai", "o4-mini", reason, "high", "ultra", "high"},
		{"openai", "o3-mini", reason, "high", "max", "high"},
		{"anthropic", "claude-opus-4-5", reason, "high", "ultra", "high"},
		{"gemini", "gemini-3.8-flash", reason, "high", "xhigh", "high"},
		{"openai", "gpt-5.2", reason, "xhigh", "ultra", "xhigh"},
		{"gemini", "gemini-4-hydrogen", reason, "xhigh", "ultra", "xhigh"},
		{"anthropic", "claude-opus-5", reason, "max", "ultra", "max"},
		{"openai", "gpt-6.2-astra", reason, "max", "ultra", "max"},
		{"openrouter", "anthropic/claude-sonnet-5.5", reason, "max", "ultra", "max"},
		{"anthropic", "claude-opus-4-6", reason, "max", "xhigh", "high"},
	} {
		levels := SupportedEfforts(tc.provider, tc.model, tc.price)
		if len(levels) == 0 {
			t.Fatalf("%s/%s: expected non-empty SupportedEfforts", tc.provider, tc.model)
		}
		for _, lv := range levels {
			if lv == "ultra" {
				t.Errorf("%s/%s: SupportedEfforts must never contain ultra: %v", tc.provider, tc.model, levels)
			}
		}
		if got := MaxEffort(tc.provider, tc.model, tc.price); got != tc.wantMax {
			t.Errorf("%s/%s: MaxEffort = %q, want %q (levels=%v)", tc.provider, tc.model, got, tc.wantMax, levels)
		}
		if got := EffectiveEffort(tc.provider, tc.model, tc.req, tc.price); got != tc.wantEff {
			t.Errorf("%s/%s req=%q: EffectiveEffort = %q, want %q", tc.provider, tc.model, tc.req, got, tc.wantEff)
		}
	}
}

func TestThinkingBudgetPreservesOutputHeadroom(t *testing.T) {
	// At maxTokens=8192, headroom = min(4096, 8192/4) = 2048 -> budget <= 6144.
	if b := ThinkingBudget("max", 8192); b != 6144 {
		t.Fatalf("ThinkingBudget(max, 8192) = %d, want 6144 (2048 output headroom)", b)
	}
	// At maxTokens=32768, headroom = min(4096, 32768/4) = 4096 -> ultra(32768) clamps to 28672.
	if b := ThinkingBudget("ultra", 32768); b != 28672 {
		t.Fatalf("ThinkingBudget(ultra, 32768) = %d, want 28672 (4096 output headroom)", b)
	}
}
