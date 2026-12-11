package ai

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/test/mockapi"
)

// collect drains an event channel until close.
func collect(ch chan schema.AiEvent) []schema.AiEvent {
	var out []schema.AiEvent
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func cfgFor(baseURL, typ string) ProviderConfig {
	return ProviderConfig{
		Type:    typ,
		Name:    "mock",
		BaseURL: baseURL,
		APIKey:  "test-key",
		Models: map[string]schema.ModelPrice{
			"m-1": {Input: 3, Output: 15, ContextWindow: 200000, DefaultMaxTokens: 4096},
		},
	}
}

func textDeltas(evs []schema.AiEvent) string {
	var b strings.Builder
	for _, ev := range evs {
		if ev.Type == "text_delta" {
			b.WriteString(ev.Text)
		}
	}
	return b.String()
}

func stopOf(evs []schema.AiEvent) schema.StopReason {
	var stop schema.StopReason
	for _, ev := range evs {
		if ev.Type == "end" {
			stop = ev.StopReason
		}
	}
	return stop
}

func firstToolCall(evs []schema.AiEvent) *schema.AiEvent {
	for i := range evs {
		if evs[i].Type == "tool_call" {
			return &evs[i]
		}
	}
	return nil
}

func usageOf(evs []schema.AiEvent) *schema.Usage {
	var u *schema.Usage
	for _, ev := range evs {
		if ev.Type == "usage" {
			u = ev.Usage
		}
	}
	return u
}

func chatReq() ChatRequest {
	return ChatRequest{
		Model:    "m-1",
		Messages: []schema.Message{{ID: "u1", Role: schema.RoleUser, Parts: []schema.Part{{ID: "p1", Type: schema.PartText, Text: "hi"}}}},
	}
}

// ---- anthropic ----

func TestAnthropicMultiChunkText(t *testing.T) {
	sc := mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_creation_input_tokens":5,"cache_read_input_tokens":2}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo "}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"world"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
			`{"type":"message_stop"}`,
		},
	}}}
	mock := mockapi.MockAnthropic(sc)
	defer mock.Close()

	p, err := NewProvider(cfgFor(mock.URL, "anthropic"))
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(mustChat(t, p, chatReq()))
	if got := textDeltas(evs); got != "Hello world" {
		t.Fatalf("text = %q", got)
	}
	if stopOf(evs) != schema.StopEndTurn {
		t.Fatalf("stop = %v", stopOf(evs))
	}
	u := usageOf(evs)
	if u == nil || u.Input != 10 || u.Output != 7 || u.CacheCreation != 5 || u.CacheRead != 2 {
		t.Fatalf("usage = %+v", u)
	}
	if u.Cost == 0 {
		t.Fatalf("cost not computed")
	}
}

func TestAnthropicToolCallAndInvalidArgs(t *testing.T) {
	sc := mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":9}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"Paris\"}"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":12}}`,
			`{"type":"message_stop"}`,
		},
	}}}
	mock := mockapi.MockAnthropic(sc)
	defer mock.Close()
	p, _ := NewProvider(cfgFor(mock.URL, "anthropic"))
	evs := collect(mustChat(t, p, chatReq()))

	tc := firstToolCall(evs)
	if tc == nil {
		t.Fatal("no tool_call event")
	}
	if tc.CallID != "toolu_1" || tc.Tool != "get_weather" {
		t.Fatalf("tool call = %+v", *tc)
	}
	m, ok := tc.Args.(map[string]any)
	if !ok || m["city"] != "Paris" {
		t.Fatalf("args = %+v", tc.Args)
	}
	if stopOf(evs) != schema.StopToolUse {
		t.Fatalf("stop = %v", stopOf(evs))
	}

	// Invalid JSON args.
	sc2 := mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":9}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t2","name":"bad"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\": oops"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
			`{"type":"message_stop"}`,
		},
	}}}
	mock2 := mockapi.MockAnthropic(sc2)
	defer mock2.Close()
	p2, _ := NewProvider(cfgFor(mock2.URL, "anthropic"))
	evs2 := collect(mustChat(t, p2, chatReq()))
	tc2 := firstToolCall(evs2)
	if tc2 == nil || tc2.InvalidArgs != "{\"city\": oops" || tc2.Args != nil {
		t.Fatalf("invalid args event = %+v", tc2)
	}
}

func TestAnthropicCacheControlPlacement(t *testing.T) {
	mock := mockapi.MockAnthropic(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":1}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			`{"type":"message_stop"}`,
		},
	}}})
	defer mock.Close()

	req := ChatRequest{
		Model:  "m-1",
		System: "be terse",
		Tools: []ToolDef{
			{Name: "tool_a", Description: "a", Parameters: map[string]any{"type": "object"}},
			{Name: "tool_b", Description: "b", Parameters: map[string]any{"type": "object"}},
		},
		Messages: []schema.Message{
			{ID: "m1", Role: schema.RoleUser, Parts: []schema.Part{{ID: "p1", Type: schema.PartText, Text: "one"}}},
			{ID: "m2", Role: schema.RoleAssistant, Parts: []schema.Part{{ID: "p2", Type: schema.PartText, Text: "two"}}},
			{ID: "m3", Role: schema.RoleUser, Parts: []schema.Part{{ID: "p3", Type: schema.PartText, Text: "three"}}},
		},
	}
	p, _ := NewProvider(cfgFor(mock.URL, "anthropic"))
	collect(mustChat(t, p, req))

	var body map[string]any
	if err := json.Unmarshal(mock.LastBody(), &body); err != nil {
		t.Fatal(err)
	}
	sys := body["system"].([]any)
	if cc, _ := sys[0].(map[string]any)["cache_control"].(map[string]any); cc == nil || cc["type"] != "ephemeral" {
		t.Fatalf("system cache_control missing: %v", sys[0])
	}
	tools := body["tools"].([]any)
	if _, has := tools[0].(map[string]any)["cache_control"]; has {
		t.Fatal("tools[0] must not carry cache_control")
	}
	if cc, _ := tools[1].(map[string]any)["cache_control"].(map[string]any); cc == nil {
		t.Fatal("last tool def missing cache_control")
	}
	msgs := body["messages"].([]any)
	if _, has := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)["cache_control"]; has {
		t.Fatal("first message block must not carry cache_control")
	}
	for _, i := range []int{len(msgs) - 2, len(msgs) - 1} {
		blocks := msgs[i].(map[string]any)["content"].([]any)
		last := blocks[len(blocks)-1].(map[string]any)
		if cc, _ := last["cache_control"].(map[string]any); cc == nil || cc["type"] != "ephemeral" {
			t.Fatalf("message %d last block missing cache_control", i)
		}
	}
	if got := body["anthropic_beta"]; got != nil {
		_ = got
	}
}

func TestAnthropicThinkingAndReplay(t *testing.T) {
	mock := mockapi.MockAnthropic(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":1}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			`{"type":"message_stop"}`,
		},
	}}})
	defer mock.Close()

	req := chatReq()
	req.System = "sys"
	req.ThinkingBudget = 2048
	p, _ := NewProvider(cfgFor(mock.URL, "anthropic"))
	collect(mustChat(t, p, req))

	var body map[string]any
	json.Unmarshal(mock.LastBody(), &body)
	th, _ := body["thinking"].(map[string]any)
	if th == nil || th["type"] != "enabled" || th["budget_tokens"].(float64) != 2048 {
		t.Fatalf("thinking = %v", body["thinking"])
	}
	if _, ok := body["max_tokens"]; !ok {
		t.Fatal("max_tokens missing")
	}
}

// ---- openai ----

func TestOpenAIMultiChunkText(t *testing.T) {
	sc := mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"choices":[{"delta":{"content":"He"}}]}`,
			`{"choices":[{"delta":{"content":"llo"}}]}`,
			`{"choices":[{"delta":{"reasoning_content":"thinking..."}}]}`,
			`{"choices":[{"delta":{"content":"!"},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":25,"prompt_tokens_details":{"cached_tokens":40}}}`,
			`[DONE]`,
		},
	}}}
	mock := mockapi.MockOpenAI(sc)
	defer mock.Close()
	p, _ := NewProvider(cfgFor(mock.URL, "openai-compatible"))
	evs := collect(mustChat(t, p, chatReq()))

	if got := textDeltas(evs); got != "Hello!" {
		t.Fatalf("text = %q", got)
	}
	if stopOf(evs) != schema.StopEndTurn {
		t.Fatalf("stop = %v", stopOf(evs))
	}
	// Reasoning must never leak into assistant text content.
	if textDeltas(evs) != strings.Join([]string{"He", "llo", "!"}, "") {
		t.Fatal("unexpected text")
	}
	var sawReason bool
	for _, ev := range evs {
		if ev.Type == "reasoning_delta" && ev.Text == "thinking..." {
			sawReason = true
		}
	}
	if !sawReason {
		t.Fatal("reasoning_delta missing")
	}
	u := usageOf(evs)
	if u == nil || u.Input != 60 || u.Output != 25 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestOpenAIStitchingByIDWhenIndexReused(t *testing.T) {
	sc := mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"get","arguments":"{\"a\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"get_weather","arguments":"1}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_b","function":{"name":"g","arguments":"{\"b\":2}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`[DONE]`,
		},
	}}}
	mock := mockapi.MockOpenAI(sc)
	defer mock.Close()
	p, _ := NewProvider(cfgFor(mock.URL, "openai-compatible"))
	evs := collect(mustChat(t, p, chatReq()))

	var calls []schema.AiEvent
	for _, ev := range evs {
		if ev.Type == "tool_call" {
			calls = append(calls, ev)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 tool calls, got %d", len(calls))
	}
	if calls[0].CallID != "call_a" || calls[0].Tool != "get_weather" {
		t.Fatalf("call 0 = %+v", calls[0])
	}
	if m, _ := calls[0].Args.(map[string]any); m == nil || m["a"].(float64) != 1 {
		t.Fatalf("call 0 args = %v", calls[0].Args)
	}
	if calls[1].CallID != "call_b" || calls[1].Tool != "g" {
		t.Fatalf("call 1 = %+v", calls[1])
	}
	if stopOf(evs) != schema.StopToolUse {
		t.Fatalf("stop = %v", stopOf(evs))
	}
}

func TestOpenAIMaxCompletionTokens(t *testing.T) {
	for _, tc := range []struct{ model, key string }{
		{"o3-mini", "max_completion_tokens"},
		{"o1", "max_completion_tokens"},
		{"gpt-5", "max_completion_tokens"},
		{"gpt-4o", "max_tokens"},
	} {
		mock := mockapi.MockOpenAI(mockapi.Scenario{Responses: []mockapi.Response{{
			Events: []string{`{"choices":[{"delta":{},"finish_reason":"stop"}]}`, `[DONE]`},
		}}})
		req := chatReq()
		req.Model = tc.model
		p, _ := NewProvider(ProviderConfig{Type: "openai-compatible", Name: "m", BaseURL: mock.URL, APIKey: "k"})
		collect(mustChat(t, p, req))
		var body map[string]any
		json.Unmarshal(mock.LastBody(), &body)
		if _, ok := body[tc.key]; !ok {
			t.Fatalf("model %s: expected key %s in %v", tc.model, tc.key, body)
		}
		if _, ok := body["stream_options"].(map[string]any)["include_usage"]; !ok {
			t.Fatal("stream_options.include_usage missing")
		}
		mock.Close()
	}
}

func TestOpenAIToolResultReplay(t *testing.T) {
	mock := mockapi.MockOpenAI(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{`{"choices":[{"delta":{},"finish_reason":"stop"}]}`, `[DONE]`},
	}}})
	defer mock.Close()
	req := ChatRequest{
		Model: "m-1",
		Messages: []schema.Message{
			{ID: "a", Role: schema.RoleAssistant, Parts: []schema.Part{
				{ID: "r", Type: schema.PartReasoning, Text: "secret reasoning"},
				{ID: "t", Type: schema.PartToolCall, CallID: "c1", Tool: "f", Args: map[string]any{"x": 1}},
			}},
			{ID: "u", Role: schema.RoleUser, Parts: []schema.Part{
				{ID: "tr", Type: schema.PartToolResult, CallID: "c1", Tool: "f", Output: "result text"},
			}},
		},
	}
	p, _ := NewProvider(cfgFor(mock.URL, "openai-compatible"))
	collect(mustChat(t, p, req))

	var body struct {
		Messages []map[string]any `json:"messages"`
	}
	json.Unmarshal(mock.LastBody(), &body)
	for _, m := range body.Messages {
		if m["role"] == "assistant" {
			if c, _ := m["content"].(string); strings.Contains(c, "secret reasoning") {
				t.Fatal("reasoning text leaked into assistant content")
			}
			tcs, _ := m["tool_calls"].([]any)
			if len(tcs) != 1 {
				t.Fatalf("tool_calls = %v", m["tool_calls"])
			}
		}
		if m["role"] == "tool" {
			if m["tool_call_id"] != "c1" || m["content"] != "result text" {
				t.Fatalf("tool message = %v", m)
			}
		}
	}
}

// ---- gemini ----

func TestGeminiTextAndUsageThoughtsSum(t *testing.T) {
	sc := mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"candidates":[{"content":{"parts":[{"text":"He","thoughtSignature":"sigA"}]}}],"usageMetadata":{"promptTokenCount":100}}`,
			`{"candidates":[{"content":{"parts":[{"text":"llo","thought":false},{"text":"pondering","thought":true}]}}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":30,"thoughtsTokenCount":20}}`,
			`{"candidates":[{"content":{"parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":30,"thoughtsTokenCount":20}}`,
		},
	}}}
	mock := mockapi.MockGemini(sc)
	defer mock.Close()
	p, _ := NewProvider(cfgFor(mock.URL, "gemini"))
	evs := collect(mustChat(t, p, chatReq()))

	if got := textDeltas(evs); got != "Hello" {
		t.Fatalf("text = %q", got)
	}
	if stopOf(evs) != schema.StopEndTurn {
		t.Fatalf("stop = %v", stopOf(evs))
	}
	u := usageOf(evs)
	if u == nil || u.Input != 100 || u.Output != 50 {
		t.Fatalf("usage = %+v", u)
	}
	var sigSeen bool
	for _, ev := range evs {
		if ev.Type == "text_delta" && ev.ExtraContent != nil {
			m := ev.ExtraContent.(map[string]any)
			g := m["google"].(map[string]any)
			if g["thought_signature"] == "sigA" {
				sigSeen = true
			}
		}
	}
	if !sigSeen {
		t.Fatal("thoughtSignature not preserved in ExtraContent")
	}
}

func TestGeminiTwoFunctionCallsDistinctIDs(t *testing.T) {
	sc := mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f1","args":{"a":1}}},{"functionCall":{"name":"f2","args":{"b":2}}}]}}]}`,
			`{"candidates":[{"content":{"parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":6}}`,
		},
	}}}
	mock := mockapi.MockGemini(sc)
	defer mock.Close()
	p, _ := NewProvider(cfgFor(mock.URL, "gemini"))
	evs := collect(mustChat(t, p, chatReq()))

	var calls []schema.AiEvent
	for _, ev := range evs {
		if ev.Type == "tool_call" {
			calls = append(calls, ev)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 tool calls, got %d", len(calls))
	}
	if calls[0].CallID == calls[1].CallID {
		t.Fatalf("duplicate call ids: %s", calls[0].CallID)
	}
	for _, c := range calls {
		if !strings.HasPrefix(c.CallID, "call_g_") || len(c.CallID) != len("call_g_")+12 {
			t.Fatalf("bad call id %q", c.CallID)
		}
	}
	if calls[0].Tool != "f1" || calls[1].Tool != "f2" {
		t.Fatalf("tools = %s,%s", calls[0].Tool, calls[1].Tool)
	}
}

func TestGeminiThoughtSignatureReplay(t *testing.T) {
	mock := mockapi.MockGemini(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{`{"candidates":[{"content":{"parts":[]},"finishReason":"STOP"}]}`},
	}}})
	defer mock.Close()
	req := ChatRequest{
		Model: "m-1",
		Messages: []schema.Message{
			{ID: "a", Role: schema.RoleAssistant, Parts: []schema.Part{
				{ID: "tc", Type: schema.PartToolCall, CallID: "call_g_abc", Tool: "f",
					Args:         map[string]any{"x": 1},
					ExtraContent: map[string]any{"google": map[string]any{"thought_signature": "sig123"}},
				},
			}},
			{ID: "u", Role: schema.RoleUser, Parts: []schema.Part{
				{ID: "tr", Type: schema.PartToolResult, CallID: "call_g_abc", Tool: "f", Output: "ok"},
			}},
		},
	}
	p, _ := NewProvider(cfgFor(mock.URL, "gemini"))
	collect(mustChat(t, p, req))
	body := string(mock.LastBody())
	if !strings.Contains(body, `"thoughtSignature":"sig123"`) {
		t.Fatalf("thoughtSignature not replayed: %s", body)
	}
	if !strings.Contains(body, `"functionResponse"`) || !strings.Contains(body, `"result":"ok"`) {
		t.Fatalf("functionResponse missing: %s", body)
	}
}

func TestGeminiThinkingRetryOnce(t *testing.T) {
	sc := mockapi.Scenario{Responses: []mockapi.Response{
		{Status: 400, Body: `{"error":{"message":"Thinking config is not supported for this model"}}`},
		{Events: []string{`{"candidates":[{"content":{"parts":[]},"finishReason":"STOP"}]}`}},
	}}
	mock := mockapi.MockGemini(sc)
	defer mock.Close()
	req := chatReq()
	req.ThinkingBudget = 1024
	p, _ := NewProvider(cfgFor(mock.URL, "gemini"))
	evs := collect(mustChat(t, p, req))
	if stopOf(evs) != schema.StopEndTurn {
		t.Fatalf("stop = %v", stopOf(evs))
	}
	if mock.Count() != 2 {
		t.Fatalf("attempts = %d", mock.Count())
	}
	if strings.Contains(string(mock.LastBody()), "thinkingConfig") {
		t.Fatal("second attempt must omit thinkingConfig")
	}
}

// ---- retry / truncation / overflow ----

func TestRetry429ThenSuccess(t *testing.T) {
	oldBase := retryBaseDelay
	retryBaseDelay = 10 * time.Millisecond
	defer func() { retryBaseDelay = oldBase }()

	sc := mockapi.Scenario{Responses: []mockapi.Response{
		{Status: 429, Body: `rate limit exceeded`},
		{Events: []string{`{"type":"message_start","message":{"usage":{"input_tokens":3}}}`, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`}},
	}}
	mock := mockapi.MockAnthropic(sc)
	defer mock.Close()
	p, _ := NewProvider(cfgFor(mock.URL, "anthropic"))
	start := time.Now()
	evs := collect(mustChat(t, p, chatReq()))
	if stopOf(evs) != schema.StopEndTurn {
		t.Fatalf("stop = %v", stopOf(evs))
	}
	if mock.Count() != 2 {
		t.Fatalf("attempts = %d", mock.Count())
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("retry wait unbounded")
	}
}

func TestRetry429HonorsRetryAfter(t *testing.T) {
	oldBase := retryBaseDelay
	retryBaseDelay = 10 * time.Millisecond
	defer func() { retryBaseDelay = oldBase }()

	sc := mockapi.Scenario{Responses: []mockapi.Response{
		{Status: 429, RetryAfter: "1", Body: `{"error":{"message":"slow down"}}`},
		{Events: []string{`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`}},
	}}
	mock := mockapi.MockAnthropic(sc)
	defer mock.Close()
	p, _ := NewProvider(cfgFor(mock.URL, "anthropic"))
	start := time.Now()
	evs := collect(mustChat(t, p, chatReq()))
	if stopOf(evs) != schema.StopEndTurn {
		t.Fatalf("stop = %v", stopOf(evs))
	}
	if mock.Count() != 2 {
		t.Fatalf("attempts = %d", mock.Count())
	}
	if el := time.Since(start); el < 900*time.Millisecond {
		t.Fatalf("Retry-After not honored, elapsed %v", el)
	} else if el > 10*time.Second {
		t.Fatalf("wait unbounded: %v", el)
	}
}

func TestTruncatedOnEOFAllAdapters(t *testing.T) {
	// anthropic: no message_delta
	mockA := mockapi.MockAnthropic(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`},
	}}})
	defer mockA.Close()
	p, _ := NewProvider(cfgFor(mockA.URL, "anthropic"))
	if stopOf(collect(mustChat(t, p, chatReq()))) != schema.StopTruncated {
		t.Fatal("anthropic: expected truncated")
	}

	// openai: no finish_reason, no [DONE]
	mockO := mockapi.MockOpenAI(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{`{"choices":[{"delta":{"content":"partial"}}]}`},
	}}})
	defer mockO.Close()
	p2, _ := NewProvider(cfgFor(mockO.URL, "openai-compatible"))
	if stopOf(collect(mustChat(t, p2, chatReq()))) != schema.StopTruncated {
		t.Fatal("openai: expected truncated")
	}

	// gemini: no finishReason
	mockG := mockapi.MockGemini(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{`{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`},
	}}})
	defer mockG.Close()
	p3, _ := NewProvider(cfgFor(mockG.URL, "gemini"))
	if stopOf(collect(mustChat(t, p3, chatReq()))) != schema.StopTruncated {
		t.Fatal("gemini: expected truncated")
	}
}

func TestContextOverflowAdaptation(t *testing.T) {
	sc := mockapi.Scenario{Responses: []mockapi.Response{
		{Status: 400, Body: `{"error":{"type":"invalid_request_error","message":"prompt is 155000 tokens, maximum context length is 160000 tokens. Please reduce"}}`},
		{Events: []string{`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`}},
	}}
	mock := mockapi.MockAnthropic(sc)
	defer mock.Close()
	cfg := cfgFor(mock.URL, "anthropic")
	cfg.Models["m-1"] = schema.ModelPrice{Input: 3, Output: 15, ContextWindow: 160000, DefaultMaxTokens: 4096}
	p, _ := NewProvider(cfg)
	evs := collect(mustChat(t, p, chatReq()))
	if stopOf(evs) != schema.StopEndTurn {
		t.Fatalf("stop = %v", stopOf(evs))
	}
	if mock.Count() != 2 {
		t.Fatalf("attempts = %d", mock.Count())
	}
	var body map[string]any
	json.Unmarshal(mock.LastBody(), &body)
	if body["max_tokens"].(float64) != 4000 { // 160000 - 155000 - 1000
		t.Fatalf("max_tokens after adaptation = %v", body["max_tokens"])
	}
}

// ---- fail-fast / pre-clamp ----

func TestFailFastMissingKeyNonLocal(t *testing.T) {
	p, err := NewProvider(ProviderConfig{
		Type: "anthropic", Name: "anthropic",
		BaseURL: "https://api.anthropic.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := p.Chat(context.Background(), chatReq())
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(ch)
	if len(evs) == 0 || evs[0].Type != "error" {
		t.Fatalf("events = %+v", evs)
	}
	if !strings.Contains(evs[0].Message, "ANTHROPIC_API_KEY") {
		t.Fatalf("hint = %q", evs[0].Message)
	}
}

func TestNoFailFastForLocalhost(t *testing.T) {
	old := retryBaseDelay
	retryBaseDelay = time.Millisecond
	defer func() { retryBaseDelay = old }()

	// Port 1: nothing listening, so a real HTTP attempt fails fast with a
	// network error rather than a missing-key error.
	p, err := NewProvider(ProviderConfig{Type: "anthropic", Name: "local", BaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := p.Chat(context.Background(), chatReq())
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(ch)
	if len(evs) == 0 || evs[0].Type != "error" {
		t.Fatalf("events = %+v", evs)
	}
	if strings.Contains(evs[0].Message, "ANTHROPIC_API_KEY") {
		t.Fatalf("localhost must not fail-fast on missing key: %q", evs[0].Message)
	}
}

func TestPreClampAndStatus413(t *testing.T) {
	// Input alone exceeds context -> 413 error event, no HTTP request.
	mock := mockapi.MockAnthropic(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`},
	}}})
	defer mock.Close()

	cfg := cfgFor(mock.URL, "anthropic")
	cfg.Models["m-1"] = schema.ModelPrice{ContextWindow: 100, DefaultMaxTokens: 50}
	p, _ := NewProvider(cfg)

	huge := strings.Repeat("x", 4000)
	req := ChatRequest{Model: "m-1", Messages: []schema.Message{
		{ID: "u", Role: schema.RoleUser, Parts: []schema.Part{{ID: "p", Type: schema.PartText, Text: huge}}},
	}}
	evs := collect(mustChat(t, p, req))
	if len(evs) == 0 || evs[0].Type != "error" || evs[0].Status != 413 {
		t.Fatalf("events = %+v", evs)
	}
	if mock.Count() != 0 {
		t.Fatal("no HTTP request should be made on 413")
	}
}

// A gateway that rejects the prompt as too long must surface 413 even when it
// answers 400 (openai-compatible proxies), so the agent compacts and retries.
func TestOpenAIOverflowReports413(t *testing.T) {
	mock := mockapi.MockOpenAI(mockapi.Scenario{Responses: []mockapi.Response{{
		Status: 400,
		Body:   `{"error":{"message":"prompt is too long: 210000 tokens > 200000 maximum","type":"invalid_request_error"}}`,
	}}})
	defer mock.Close()
	p, _ := NewProvider(cfgFor(mock.URL, "openai-compatible"))
	evs := collect(mustChat(t, p, chatReq()))
	if len(evs) == 0 || evs[0].Type != "error" || evs[0].Status != 413 {
		t.Fatalf("overflow must report 413, got %+v", evs)
	}
	if !IsContextOverflow(evs[0].Message) {
		t.Fatalf("message not recognized as overflow: %q", evs[0].Message)
	}
}

// ---- replay cap ----

func TestReplayCapToolResult(t *testing.T) {
	mock := mockapi.MockAnthropic(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`},
	}}})
	defer mock.Close()

	output := strings.Repeat("a", 20000)
	req := ChatRequest{Model: "m-1", Messages: []schema.Message{
		{ID: "u", Role: schema.RoleUser, Parts: []schema.Part{
			{ID: "tr", Type: schema.PartToolResult, CallID: "c1", Tool: "f", Output: output},
		}},
	}}
	p, _ := NewProvider(cfgFor(mock.URL, "anthropic"))
	collect(mustChat(t, p, req))

	var body struct {
		Messages []struct {
			Content []struct {
				Type    string `json:"type"`
				Content string `json:"content"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(mock.LastBody(), &body); err != nil {
		t.Fatal(err)
	}
	wire := body.Messages[0].Content[0].Content
	if len(wire) > 12000 {
		t.Fatalf("wire output too long: %d", len(wire))
	}
	if !strings.Contains(wire, "[... omitted ") {
		t.Fatal("omission marker missing")
	}
	if !strings.HasPrefix(wire, "aaa") || !strings.HasSuffix(wire, "aaa") {
		t.Fatal("head/tail not preserved")
	}
	// The stored message was never mutated.
	if len(req.Messages[0].Parts[0].Output) != 20000 {
		t.Fatal("storage mutated")
	}
}

// ---- normalization ----

func TestNormalizeInsertsSyntheticToolResult(t *testing.T) {
	msgs := []schema.Message{
		{ID: "u1", Role: schema.RoleUser, Parts: []schema.Part{{ID: "p", Type: schema.PartText, Text: "go"}}},
		{ID: "a1", Role: schema.RoleAssistant, Parts: []schema.Part{
			{ID: "t1", Type: schema.PartToolCall, CallID: "c1", Tool: "f"},
		}},
		{ID: "u2", Role: schema.RoleUser, Parts: []schema.Part{{ID: "p2", Type: schema.PartText, Text: "next"}}},
	}
	out := normalizeMessages(msgs)
	if len(out) != 3 {
		t.Fatalf("len = %d", len(out))
	}
	res := out[2].Parts
	if len(res) == 0 || res[0].Type != schema.PartToolResult {
		t.Fatalf("parts = %+v", out[2].Parts)
	}
	if res[0].CallID != "c1" || !res[0].IsError {
		t.Fatalf("synthetic = %+v", res[0])
	}
	// Original untouched.
	if len(msgs[2].Parts) != 1 {
		t.Fatal("input mutated")
	}
	if !strings.Contains(out[2].Parts[0].Text, res[0].Output) && res[0].Output == "" {
		t.Fatal("empty output")
	}

	// Trailing assistant tool_call with no following message appends a user message.
	out2 := normalizeMessages(msgs[:2])
	if len(out2) != 3 || out2[2].Role != schema.RoleUser {
		t.Fatalf("out2 = %+v", out2)
	}
	if out2[2].Parts[0].CallID != "c1" || !out2[2].Parts[0].IsError {
		t.Fatalf("synthetic2 = %+v", out2[2].Parts[0])
	}

	// Matching results are not duplicated.
	msgs3 := []schema.Message{
		{ID: "a", Role: schema.RoleAssistant, Parts: []schema.Part{
			{ID: "t", Type: schema.PartToolCall, CallID: "c1", Tool: "f"},
		}},
		{ID: "u", Role: schema.RoleUser, Parts: []schema.Part{
			{ID: "r", Type: schema.PartToolResult, CallID: "c1", Output: "ok"},
		}},
	}
	out3 := normalizeMessages(msgs3)
	if len(out3) != 2 || len(out3[1].Parts) != 1 {
		t.Fatalf("out3 = %+v", out3)
	}
}

// ---- sse reader ----

func TestSSEReaderCRLFAndComments(t *testing.T) {
	raw := ": keepalive\r\n\r\nevent: message\r\ndata: {\"a\":1}\r\n\r\ndata: line1\ndata: line2\n\n"
	r := newSSEReader(strings.NewReader(raw))
	d1, err := r.Next()
	if err != nil || d1 != `{"a":1}` {
		t.Fatalf("d1 = %q err %v", d1, err)
	}
	d2, err := r.Next()
	if err != nil || d2 != "line1\nline2" {
		t.Fatalf("d2 = %q err %v", d2, err)
	}
	if _, err := r.Next(); err == nil {
		t.Fatal("expected EOF")
	}
}

// ---- catalog ----

func TestCatalogSaveLoadTTL(t *testing.T) {
	dir := t.TempDir()
	prices := map[string]schema.ModelPrice{"m": {Input: 1, Output: 2, ContextWindow: 128000}}
	if err := SaveCatalog(dir, prices); err != nil {
		t.Fatal(err)
	}
	got := LoadCatalog(dir)
	if got == nil || got["m"].Input != 1 {
		t.Fatalf("got = %+v", got)
	}

	// Stale catalog returns nil.
	raw, _ := os.ReadFile(filepath.Join(dir, "model-catalog.json"))
	var cf map[string]any
	json.Unmarshal(raw, &cf)
	cf["updatedAt"] = time.Now().Add(-13 * time.Hour).Unix()
	fresh, _ := json.Marshal(cf)
	os.WriteFile(filepath.Join(dir, "model-catalog.json"), fresh, 0o644)
	if got := LoadCatalog(dir); got != nil {
		t.Fatalf("stale catalog returned %+v", got)
	}
	if LoadCatalog(filepath.Join(dir, "missing")) != nil {
		t.Fatal("missing dir should be nil")
	}
}

// ---- factory / refs ----

func TestParseModelRefAndPresets(t *testing.T) {
	if p, id := ParseModelRef("anthropic/claude-x"); p != "anthropic" || id != "claude-x" {
		t.Fatalf("got %q %q", p, id)
	}
	if p, id := ParseModelRef("bare"); p != "" || id != "bare" {
		t.Fatalf("got %q %q", p, id)
	}
	for name, want := range map[string]string{
		"anthropic":  "https://api.anthropic.com",
		"openai":     "https://api.openai.com/v1",
		"gemini":     "https://generativelanguage.googleapis.com/v1beta",
		"groq":       "https://api.groq.com/openai/v1",
		"deepseek":   "https://api.deepseek.com",
		"openrouter": "https://openrouter.ai/api/v1",
		"ollama":     "http://localhost:11434/v1",
	} {
		pc, ok := Presets[name]
		if !ok || pc.BaseURL != want {
			t.Fatalf("preset %s = %+v", name, pc)
		}
	}
	if Presets["ollama"].NoAuth != true {
		t.Fatal("ollama must be NoAuth")
	}
	if _, err := NewProvider(ProviderConfig{Type: "bogus", BaseURL: "http://x"}); err == nil {
		t.Fatal("expected error for unknown type")
	}
	if _, err := NewProvider(ProviderConfig{Type: "anthropic"}); err == nil {
		t.Fatal("expected error for missing baseURL")
	}
}

func mustChat(t *testing.T, p Provider, req ChatRequest) chan schema.AiEvent {
	t.Helper()
	ch, err := p.Chat(context.Background(), req)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	return ch
}

func TestTier2Fixes(t *testing.T) {
	// Gemini preset omits baseURL -> defaults cleanly; /openai routes to openai-compatible.
	if _, err := NewProvider(ProviderConfig{Type: "gemini", Name: "g"}); err != nil {
		t.Fatalf("gemini without baseURL should default: %v", err)
	}
	if _, err := NewProvider(ProviderConfig{Type: "anthropic", BaseURL: "ftp://example.com"}); err == nil {
		t.Fatal("expected invalid scheme error")
	}
	gOpenAI, err := NewProvider(ProviderConfig{Type: "gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := gOpenAI.(*openaiProvider); !ok {
		t.Fatalf("expected gemini /openai to route to openaiProvider, got %T", gOpenAI)
	}

	// SSE rejects "data foo" (space instead of colon) and enforces event limit.
	sr := newSSEReader(strings.NewReader("data invalid\n\ndata: ok\n\n"))
	d, err := sr.Next()
	if err != nil || d != "ok" {
		t.Fatalf("sse Next = %q err=%v", d, err)
	}

	// normalizeMessages checks adjacency (only answers in immediately following user msg).
	msgs := []schema.Message{
		{ID: "a1", Role: schema.RoleAssistant, Parts: []schema.Part{{ID: "c1", Type: schema.PartToolCall, CallID: "c1", Tool: "read"}}},
		{ID: "a2", Role: schema.RoleAssistant, Parts: []schema.Part{{ID: "c2", Type: schema.PartToolCall, CallID: "c2", Tool: "read"}}},
		{ID: "u1", Role: schema.RoleUser, Parts: []schema.Part{{ID: "r2", Type: schema.PartToolResult, CallID: "c2", Output: "ok"}}},
	}
	norm := normalizeMessages(msgs)
	if len(norm) != 4 || norm[1].Role != schema.RoleUser || norm[1].Parts[0].CallID != "c1" {
		t.Fatalf("normalizeMessages adjacency failed: %+v", norm)
	}

	// capReplay preserves valid UTF-8.
	utf8Heavy := strings.Repeat("😀", 5000)
	capped := capReplay(utf8Heavy)
	for i, r := range capped {
		if r == '\uFFFD' {
			t.Fatalf("capReplay split UTF-8 rune at %d", i)
		}
	}

	// OpenAI skips trailing empty user message after tool results and sets CacheRead.
	mockO := mockapi.MockOpenAI(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":40}}}`,
			`[DONE]`,
		},
	}}})
	defer mockO.Close()
	po, _ := NewProvider(cfgFor(mockO.URL, "openai-compatible"))
	evs := collect(mustChat(t, po, ChatRequest{
		Model: "m-1",
		Messages: []schema.Message{
			{ID: "a", Role: schema.RoleAssistant, Parts: []schema.Part{{ID: "tc", Type: schema.PartToolCall, CallID: "c1", Tool: "f"}}},
			{ID: "u", Role: schema.RoleUser, Parts: []schema.Part{{ID: "tr", Type: schema.PartToolResult, CallID: "c1", Tool: "f", Output: "ok"}}},
		},
	}))
	if u := usageOf(evs); u == nil || u.CacheRead != 40 || u.Input != 60 {
		t.Fatalf("openai usage = %+v", u)
	}
	var reqBody struct {
		Messages []map[string]any `json:"messages"`
	}
	json.Unmarshal(mockO.LastBody(), &reqBody)
	lastMsg := reqBody.Messages[len(reqBody.Messages)-1]
	if lastMsg["role"] != "tool" {
		t.Fatalf("spurious message after tool role: %+v", reqBody.Messages)
	}

	// Auth header counts as credential in precheck.
	pHdr, err := NewProvider(ProviderConfig{
		Type: "anthropic", BaseURL: "https://api.anthropic.com",
		Headers: map[string]string{"x-api-key": "from-hdr"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, errEv := pHdr.(*anthropicProvider).precheck(chatReq(), schema.ModelPrice{}); errEv != nil {
		t.Fatalf("auth header rejected by precheck: %+v", errEv)
	}
}

func TestQuotaExhaustedAndLongRetryDelayFailFast(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		retryAfter string
		body       string
		wantSubstr string
	}{
		{
			name:   "gemini daily free tier with long retryDelay",
			status: 429,
			body: `{
  "error": {
    "code": 429,
    "message": "You exceeded your current quota. Please retry in 14h54m38s.",
    "status": "RESOURCE_EXHAUSTED",
    "details": [
      {"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier","quotaValue":"20"}]},
      {"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"53678s"}
    ]
  }
}`,
			wantSubstr: "GenerateRequestsPerDayPerProjectPerModel-FreeTier",
		},
		{
			name:   "gemini zero quota limit",
			status: 429,
			body: `{
  "error": {
    "code": 429,
    "message": "Quota exceeded for metric: limit: 0",
    "status": "RESOURCE_EXHAUSTED",
    "details": [{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaValue":"0"}]}]
  }
}`,
			wantSubstr: `"quotaValue":"0"`,
		},
		{
			name:       "openai insufficient_quota",
			status:     429,
			body:       `{"error":{"message":"You exceeded your current quota","type":"insufficient_quota"}}`,
			wantSubstr: "insufficient_quota",
		},
		{
			name:       "long Retry-After header",
			status:     429,
			retryAfter: "3600",
			body:       `{"error":{"message":"rate limit"}}`,
			wantSubstr: "rate limit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockapi.MockGemini(mockapi.Scenario{Responses: []mockapi.Response{
				{Status: tc.status, RetryAfter: tc.retryAfter, Body: tc.body},
				{Events: []string{`{"candidates":[{"content":{"parts":[{"text":"should not retry"}]},"finishReason":"STOP"}]}`}},
			}})
			defer mock.Close()

			p, _ := NewProvider(cfgFor(mock.URL, "gemini"))
			start := time.Now()
			evs := collect(mustChat(t, p, chatReq()))
			elapsed := time.Since(start)
			if elapsed > 2*time.Second {
				t.Fatalf("expected immediate fail-fast, took %v", elapsed)
			}
			if mock.Count() != 1 {
				t.Fatalf("attempts = %d, want 1 (no retries for non-transient/long-delay 429)", mock.Count())
			}
			if len(evs) == 0 || evs[0].Type != "error" || evs[0].Status != 429 || !strings.Contains(evs[0].Message, tc.wantSubstr) {
				t.Fatalf("events = %+v, want 429 error containing %q", evs, tc.wantSubstr)
			}
		})
	}
}

func TestRetryInvokesOnRetryCallback(t *testing.T) {
	oldBase := retryBaseDelay
	retryBaseDelay = 10 * time.Millisecond
	defer func() { retryBaseDelay = oldBase }()

	sc := mockapi.Scenario{Responses: []mockapi.Response{
		{Status: 503, Body: `{"error":{"code":503,"message":"This model is currently experiencing high demand.","status":"UNAVAILABLE"}}`},
		{Events: []string{`{"candidates":[{"content":{"parts":[{"text":"recovered"}]},"finishReason":"STOP"}]}`}},
	}}
	mock := mockapi.MockGemini(sc)
	defer mock.Close()

	var retries []RetryInfo
	req := chatReq()
	req.OnRetry = func(info RetryInfo) {
		retries = append(retries, info)
	}
	p, _ := NewProvider(cfgFor(mock.URL, "gemini"))
	evs := collect(mustChat(t, p, req))
	if got := textDeltas(evs); got != "recovered" {
		t.Fatalf("text = %q, want recovered", got)
	}
	if len(retries) != 1 || retries[0].Attempt != 1 || retries[0].StatusCode != 503 || retries[0].Wait <= 0 || retries[0].Reason == "" {
		t.Fatalf("retries = %+v", retries)
	}
}

func TestGeminiInStreamErrorAndBlockReason(t *testing.T) {
	mockErr := mockapi.MockGemini(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{`{"error":{"code":500,"message":"stream backend error","status":"INTERNAL"}}`},
	}}})
	defer mockErr.Close()
	p, _ := NewProvider(cfgFor(mockErr.URL, "gemini"))
	evs := collect(mustChat(t, p, chatReq()))
	if len(evs) == 0 || evs[0].Type != "error" || !strings.Contains(evs[0].Message, "stream backend error") {
		t.Fatalf("in-stream error not surfaced: %+v", evs)
	}

	mockBlk := mockapi.MockGemini(mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{`{"promptFeedback":{"blockReason":"SAFETY"}}`},
	}}})
	defer mockBlk.Close()
	p2, _ := NewProvider(cfgFor(mockBlk.URL, "gemini"))
	evs2 := collect(mustChat(t, p2, chatReq()))
	if len(evs2) == 0 || evs2[0].Type != "error" || !strings.Contains(evs2[0].Message, "prompt blocked: SAFETY") {
		t.Fatalf("blockReason not surfaced: %+v", evs2)
	}
}

func TestOpenAISplitsConcatenatedToolCallObjectsAndReusedIndexWithoutID(t *testing.T) {
	// 1. Reused index without new ID once prior call JSON object is complete.
	sc1 := mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"ls","arguments":"{\"path\":\"a\"}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read","arguments":"{\"path\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"b\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`[DONE]`,
		},
	}}}
	mock1 := mockapi.MockOpenAI(sc1)
	defer mock1.Close()
	p1, _ := NewProvider(cfgFor(mock1.URL, "openai-compatible"))
	evs1 := collect(mustChat(t, p1, chatReq()))
	var calls1 []schema.AiEvent
	for _, ev := range evs1 {
		if ev.Type == "tool_call" {
			calls1 = append(calls1, ev)
		}
	}
	if len(calls1) != 2 || calls1[0].Tool != "ls" || calls1[1].Tool != "read" || calls1[0].InvalidArgs != "" || calls1[1].InvalidArgs != "" {
		t.Fatalf("expected clean split across reused index: %+v", calls1)
	}

	// 2. Single stream containing concatenated JSON objects inside one accumulator.
	sc2 := mockapi.Scenario{Responses: []mockapi.Response{{
		Events: []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_concat","function":{"name":"read","arguments":"{\"path\":\"package.json\"}{\"path\":\"README.md\",\"limit\":120}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`[DONE]`,
		},
	}}}
	mock2 := mockapi.MockOpenAI(sc2)
	defer mock2.Close()
	p2, _ := NewProvider(cfgFor(mock2.URL, "openai-compatible"))
	evs2 := collect(mustChat(t, p2, chatReq()))
	var calls2 []schema.AiEvent
	for _, ev := range evs2 {
		if ev.Type == "tool_call" {
			calls2 = append(calls2, ev)
		}
	}
	if len(calls2) != 2 || calls2[0].CallID == calls2[1].CallID || calls2[0].InvalidArgs != "" || calls2[1].InvalidArgs != "" {
		t.Fatalf("expected single-chunk concatenated objects to split into 2 distinct tool calls: %+v", calls2)
	}
}

func TestOpenAIDeepSeekPromptCacheHitTokens(t *testing.T) {
	cases := []struct {
		name          string
		usageJSON     string
		wantInput     int
		wantCacheRead int
		wantOutput    int
	}{
		{
			name:          "deepseek_top_level_only",
			usageJSON:     `{"prompt_tokens":1000,"completion_tokens":40,"prompt_cache_hit_tokens":750}`,
			wantInput:     250,
			wantCacheRead: 750,
			wantOutput:    40,
		},
		{
			name:          "fallback_when_details_zero",
			usageJSON:     `{"prompt_tokens":1000,"completion_tokens":30,"prompt_cache_hit_tokens":600,"prompt_tokens_details":{"cached_tokens":0}}`,
			wantInput:     400,
			wantCacheRead: 600,
			wantOutput:    30,
		},
		{
			name:          "details_takes_precedence_when_positive",
			usageJSON:     `{"prompt_tokens":1000,"completion_tokens":20,"prompt_cache_hit_tokens":600,"prompt_tokens_details":{"cached_tokens":800}}`,
			wantInput:     200,
			wantCacheRead: 800,
			wantOutput:    20,
		},
		{
			name:          "clamped_above_prompt_tokens",
			usageJSON:     `{"prompt_tokens":500,"completion_tokens":10,"prompt_cache_hit_tokens":999}`,
			wantInput:     0,
			wantCacheRead: 500,
			wantOutput:    10,
		},
		{
			name:          "negative_clamped_to_zero",
			usageJSON:     `{"prompt_tokens":500,"completion_tokens":10,"prompt_cache_hit_tokens":-100}`,
			wantInput:     500,
			wantCacheRead: 0,
			wantOutput:    10,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := mockapi.Scenario{Responses: []mockapi.Response{{
				Events: []string{
					`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
					`{"choices":[],"usage":` + tc.usageJSON + `}`,
					`[DONE]`,
				},
			}}}
			mock := mockapi.MockOpenAI(sc)
			defer mock.Close()
			p, err := NewProvider(cfgFor(mock.URL, "openai-compatible"))
			if err != nil {
				t.Fatal(err)
			}
			evs := collect(mustChat(t, p, chatReq()))
			u := usageOf(evs)
			if u == nil {
				t.Fatal("missing usage event")
			}
			if u.Input != tc.wantInput || u.CacheRead != tc.wantCacheRead || u.Output != tc.wantOutput {
				t.Fatalf("usage = (in=%d cache=%d out=%d), want (in=%d cache=%d out=%d)",
					u.Input, u.CacheRead, u.Output, tc.wantInput, tc.wantCacheRead, tc.wantOutput)
			}
		})
	}
}
