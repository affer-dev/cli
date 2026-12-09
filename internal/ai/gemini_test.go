package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func TestGeminiChatNormalizesModelsPrefix(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n"))
	}))
	defer srv.Close()

	p := newGeminiProvider(ProviderConfig{BaseURL: srv.URL + "/v1beta", APIKey: "k"})
	ch, err := p.Chat(context.Background(), ChatRequest{
		Model: "models/gemini-2.5-pro",
		Messages: []schema.Message{
			{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartText, Text: "hi"}}},
		},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	for range ch {
	}
	if gotPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" || gotQuery != "alt=sse" {
		t.Fatalf("unexpected request URL: path=%q query=%q", gotPath, gotQuery)
	}
}

func TestGeminiStreamTypedPartsIDsAndUsageClamping(t *testing.T) {
	ch := make(chan schema.AiEvent, 32)
	st := &geminiStream{ctx: context.Background(), ch: ch}

	// Chunk 1: reasoning with signature + anomalous usage (cached > prompt, negative output).
	st.HandlePayload(`{
		"candidates":[{"content":{"parts":[{"text":"thinking","thought":true,"thoughtSignature":"sig-r"}]}}],
		"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":250,"candidatesTokenCount":-5,"thoughtsTokenCount":-2}
	}`)
	// Chunk 2: server-provided functionCall.id + fallback when absent + negative prompt clamped to 0.
	st.HandlePayload(`{
		"candidates":[{"content":{"parts":[
			{"functionCall":{"id":"srv-call-1","name":"read","args":{"path":"a.go"}},"thoughtSignature":"sig-fc"},
			{"functionCall":{"name":"bash"}}
		]},"finishReason":"STOP"}],
		"usageMetadata":{"promptTokenCount":-10,"cachedContentTokenCount":50,"candidatesTokenCount":12,"thoughtsTokenCount":3}
	}`)
	st.Finish()
	close(ch)

	var events []schema.AiEvent
	for ev := range ch {
		events = append(events, ev)
	}

	var usages []schema.Usage
	var calls []schema.AiEvent
	var sawReasoningSig bool
	for _, ev := range events {
		switch ev.Type {
		case "usage":
			if ev.Usage != nil {
				usages = append(usages, *ev.Usage)
			}
		case "reasoning_delta":
			if googleSig(ev.ExtraContent) == "sig-r" {
				sawReasoningSig = true
			}
		case "tool_call":
			calls = append(calls, ev)
		}
	}

	if !sawReasoningSig {
		t.Fatal("missing reasoning thoughtSignature")
	}
	if len(usages) != 2 {
		t.Fatalf("usages len = %d, want 2", len(usages))
	}
	if usages[0].Input != 0 || usages[0].CacheRead != 100 || usages[0].Output != 0 {
		t.Fatalf("clamped usage[0] = %+v, want Input=0 CacheRead=100 Output=0", usages[0])
	}
	if usages[1].Input != 0 || usages[1].CacheRead != 0 || usages[1].Output != 15 {
		t.Fatalf("clamped usage[1] = %+v, want Input=0 CacheRead=0 Output=15", usages[1])
	}
	if len(calls) != 2 {
		t.Fatalf("tool_call count = %d, want 2", len(calls))
	}
	if calls[0].CallID != "srv-call-1" || calls[0].Tool != "read" || googleSig(calls[0].ExtraContent) != "sig-fc" {
		t.Fatalf("calls[0] = %+v, want srv-call-1 with sig-fc", calls[0])
	}
	if !strings.HasPrefix(calls[1].CallID, "call_g_") || calls[1].Tool != "bash" {
		t.Fatalf("calls[1] = %+v, want call_g_ prefix fallback", calls[1])
	}
}

func TestGeminiBuildBodyMergesAdjacentSameRole(t *testing.T) {
	p := newGeminiProvider(ProviderConfig{})
	msgs := []schema.Message{
		{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartText, Text: "start"}}},
		{Role: schema.RoleAssistant, Parts: []schema.Part{{Type: schema.PartToolCall, CallID: "c1", Tool: "read", Args: map[string]any{"path": "x"}}}},
		{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartToolResult, CallID: "c1", Tool: "read", Output: "ok"}}},
		{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartText, Text: "follow-up"}}},
		{Role: schema.RoleAssistant, Parts: []schema.Part{{Type: schema.PartText, Text: "done"}}},
	}

	raw, err := p.buildBody(ChatRequest{Model: "gemini-2.5-pro"}, msgs, 1024, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	var parsed struct {
		Contents []struct {
			Role  string           `json:"role"`
			Parts []map[string]any `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if len(parsed.Contents) != 4 {
		t.Fatalf("contents len = %d, want 4 (user/model/user/model): %s", len(parsed.Contents), raw)
	}
	wantRoles := []string{"user", "model", "user", "model"}
	for i, want := range wantRoles {
		if parsed.Contents[i].Role != want {
			t.Fatalf("contents[%d].role = %q, want %q", i, parsed.Contents[i].Role, want)
		}
	}
	if len(parsed.Contents[2].Parts) != 2 {
		t.Fatalf("merged user parts len = %d, want 2: %+v", len(parsed.Contents[2].Parts), parsed.Contents[2].Parts)
	}
}

func BenchmarkGeminiStreamHandlePayload(b *testing.B) {
	chunks := []string{
		`{"candidates":[{"content":{"parts":[{"text":"Step 1...","thought":true,"thoughtSignature":"sig-1"}]}}]}`,
		`{"candidates":[{"content":{"parts":[{"text":"Hello "}]}}]}`,
		`{"candidates":[{"content":{"parts":[{"text":"world!"}]}}]}`,
		`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"fc-1","name":"read","args":{"path":"main.go"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1200,"cachedContentTokenCount":400,"candidatesTokenCount":42,"thoughtsTokenCount":18}}`,
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ch := make(chan schema.AiEvent, 16)
		st := &geminiStream{ctx: ctx, ch: ch}
		for _, c := range chunks {
			st.HandlePayload(c)
		}
		st.Finish()
	}
}
