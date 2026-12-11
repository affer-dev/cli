package ai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func TestMaxTokensCapAdaptationParsedAndCached(t *testing.T) {
	var seenMax []int
	var mu sync.Mutex
	var rejections atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		seenMax = append(seenMax, body.MaxTokens)
		mu.Unlock()

		if body.MaxTokens > 16384 {
			rejections.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"max_tokens must be <= 16384"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		Name:    "strict-gw",
		Type:    "openai-compatible",
		BaseURL: srv.URL,
		APIKey:  "test-key",
		Models: map[string]schema.ModelPrice{
			"custom-model": {ContextWindow: 200000, DefaultMaxTokens: 131072, PricingUnknown: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	req := ChatRequest{
		Model: "custom-model",
		Messages: []schema.Message{{
			ID: "u1", Role: schema.RoleUser,
			Parts: []schema.Part{{ID: "p1", Type: schema.PartText, Text: "hello"}},
		}},
		MaxTokens: 131072,
	}

	// First request hits 400 once, adapts to 16384, and succeeds.
	evs := collect(mustChat(t, p, req))
	if stopOf(evs) != schema.StopEndTurn || textDeltas(evs) != "ok" {
		t.Fatalf("first call did not recover cleanly: stop=%v text=%q", stopOf(evs), textDeltas(evs))
	}
	if rejections.Load() != 1 {
		t.Fatalf("rejections after first call = %d, want 1", rejections.Load())
	}

	// Second request starts directly at learned 16384 with zero rejections.
	evs2 := collect(mustChat(t, p, req))
	if stopOf(evs2) != schema.StopEndTurn || textDeltas(evs2) != "ok" {
		t.Fatalf("second call failed: stop=%v text=%q", stopOf(evs2), textDeltas(evs2))
	}
	if rejections.Load() != 1 {
		t.Fatalf("rejections after second call = %d, want still 1 (cached cap)", rejections.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenMax) != 3 || seenMax[0] != 131072 || seenMax[1] != 16384 || seenMax[2] != 16384 {
		t.Fatalf("seen max_tokens sequence = %v, want [131072 16384 16384]", seenMax)
	}
}

func TestMaxTokensCapAdaptationHalvesWithoutParseableLimit(t *testing.T) {
	var seenMax []int
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seenMax = append(seenMax, body.MaxTokens)
		mu.Unlock()

		if body.MaxTokens > 8192 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"max_tokens is too large"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"halved-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		Name:    "opaque-gw",
		Type:    "openai-compatible",
		BaseURL: srv.URL,
		APIKey:  "test-key",
		Models: map[string]schema.ModelPrice{
			"custom-model": {ContextWindow: 200000, DefaultMaxTokens: 131072, PricingUnknown: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	req := ChatRequest{
		Model: "custom-model",
		Messages: []schema.Message{{
			ID: "u1", Role: schema.RoleUser,
			Parts: []schema.Part{{ID: "p1", Type: schema.PartText, Text: "hello"}},
		}},
		MaxTokens: 131072,
	}
	evs := collect(mustChat(t, p, req))
	if stopOf(evs) != schema.StopEndTurn || textDeltas(evs) != "halved-ok" {
		t.Fatalf("halving adaptation failed: stop=%v text=%q", stopOf(evs), textDeltas(evs))
	}
	mu.Lock()
	defer mu.Unlock()
	want := []int{131072, 65536, 32768, 16384, 8192}
	if len(seenMax) != len(want) {
		t.Fatalf("seenMax = %v, want %v", seenMax, want)
	}
	for i := range want {
		if seenMax[i] != want[i] {
			t.Fatalf("seenMax[%d] = %d, want %d (full=%v)", i, seenMax[i], want[i], seenMax)
		}
	}
}

func TestPromptOverflowStillNormalizesTo413(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"This model's maximum context length is 128000 tokens. Your prompt is too long: 140000 tokens."}}`))
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		Name:    "overflow-gw",
		Type:    "openai-compatible",
		BaseURL: srv.URL,
		APIKey:  "test-key",
		Models: map[string]schema.ModelPrice{
			"m": {ContextWindow: 128000, DefaultMaxTokens: 4096},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	req := ChatRequest{
		Model: "m",
		Messages: []schema.Message{{
			ID: "u1", Role: schema.RoleUser,
			Parts: []schema.Part{{ID: "p1", Type: schema.PartText, Text: "hi"}},
		}},
		MaxTokens: minMaxTokens,
	}
	evs := collect(mustChat(t, p, req))
	var gotStatus int
	for _, ev := range evs {
		if ev.Type == "error" {
			gotStatus = ev.Status
		}
	}
	if gotStatus != http.StatusRequestEntityTooLarge {
		t.Fatalf("prompt overflow status = %d, want 413", gotStatus)
	}
}

func TestParseMaxTokensCapFormats(t *testing.T) {
	cases := []struct {
		body string
		cur  int
		want int
		ok   bool
	}{
		{"max_tokens must be <= 16384", 131072, 16384, true},
		{"max_completion_tokens at most 8192", 131072, 8192, true},
		{"max_output_tokens maximum of 32768", 131072, 32768, true},
		{"max_tokens must be in [1, 8192]", 131072, 8192, true},
		{"max_tokens 131072 > 8192", 131072, 8192, true},
		{"max_tokens is too large", 131072, 0, false},
		{"max_tokens must be <= 200000", 131072, 0, false},
	}
	for _, tc := range cases {
		got, ok := parseMaxTokensCap(tc.body, tc.cur)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("parseMaxTokensCap(%q, %d) = (%d, %v), want (%d, %v)", tc.body, tc.cur, got, ok, tc.want, tc.ok)
		}
	}
}

func TestLearnedMaxTokensConcurrentRaceFree(t *testing.T) {
	p := newOpenAIProvider(ProviderConfig{Name: "race"})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			p.recordLearnedMaxTokens("m1", 32768-n*1024)
			_ = p.learnedMaxTokensFor("m1")
		}(i)
	}
	wg.Wait()
	if got := p.learnedMaxTokensFor("m1"); got != 32768-15*1024 {
		t.Fatalf("learnedMaxTokensFor(m1) = %d, want %d", got, 32768-15*1024)
	}
}

func TestEstimateInputTokensSkipsUnsignedReasoningAndFinish(t *testing.T) {
	bigReasoning := strings.Repeat("r", 200000) // ~50k tokens if counted
	baseReq := ChatRequest{
		System: "You are helpful.",
		Messages: []schema.Message{
			{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartText, Text: "hi"}}},
			{Role: schema.RoleAssistant, Parts: []schema.Part{
				{Type: schema.PartText, Text: "hello"},
				{Type: schema.PartFinish, Text: strings.Repeat("f", 40000)},
			}},
		},
	}
	withUnsigned := ChatRequest{
		System: baseReq.System,
		Messages: []schema.Message{
			baseReq.Messages[0],
			{Role: schema.RoleAssistant, Parts: []schema.Part{
				{Type: schema.PartReasoning, Text: bigReasoning},
				{Type: schema.PartText, Text: "hello"},
				{Type: schema.PartFinish, Text: strings.Repeat("f", 40000)},
			}},
		},
	}

	baseEst := estimateInputTokens(baseReq)
	unsignedEst := estimateInputTokens(withUnsigned)
	if unsignedEst != baseEst {
		t.Fatalf("unsigned PartReasoning inflated estimate: got %d, want %d", unsignedEst, baseEst)
	}

	// fitMaxTokens with a 32K context window must NOT clamp down or emit 413
	// when 200K chars of unsigned prior reasoning are in history.
	price := schema.ModelPrice{ContextWindow: 32768, DefaultMaxTokens: 16384}
	maxTok, ev := fitMaxTokens(withUnsigned, price)
	if ev != nil {
		t.Fatalf("unexpected 413/error from unsigned reasoning: %+v", ev)
	}
	if maxTok != 16384 {
		t.Fatalf("fitMaxTokens clamped to %d, want 16384", maxTok)
	}

	// Signed Anthropic and Gemini reasoning blocks ARE replayed and must be counted.
	signedAnthropic := ChatRequest{
		System: baseReq.System,
		Messages: []schema.Message{
			baseReq.Messages[0],
			{Role: schema.RoleAssistant, Parts: []schema.Part{
				{
					Type:         schema.PartReasoning,
					Text:         strings.Repeat("a", 4000),
					ExtraContent: map[string]any{"anthropic": map[string]any{"signature": "sig-a"}},
				},
				{Type: schema.PartText, Text: "hello"},
			}},
		},
	}
	signedGemini := ChatRequest{
		System: baseReq.System,
		Messages: []schema.Message{
			baseReq.Messages[0],
			{Role: schema.RoleAssistant, Parts: []schema.Part{
				{
					Type:         schema.PartReasoning,
					Text:         strings.Repeat("g", 4000),
					ExtraContent: map[string]any{"google": map[string]any{"thought_signature": "sig-g"}},
				},
				{Type: schema.PartText, Text: "hello"},
			}},
		},
	}
	if got := estimateInputTokens(signedAnthropic); got != baseEst+1000 {
		t.Fatalf("signed Anthropic reasoning estimate = %d, want %d", got, baseEst+1000)
	}
	if got := estimateInputTokens(signedGemini); got != baseEst+1000 {
		t.Fatalf("signed Gemini reasoning estimate = %d, want %d", got, baseEst+1000)
	}
}
