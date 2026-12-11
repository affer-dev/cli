package ai

import (
	"context"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func newTestOpenAIStream(buf int) (*openaiStream, chan schema.AiEvent) {
	ch := make(chan schema.AiEvent, buf)
	st := &openaiStream{
		ctx:     context.Background(),
		ch:      ch,
		byID:    map[string]*openaiToolAcc{},
		byIndex: map[int]*openaiToolAcc{},
	}
	return st, ch
}

func TestOpenAIStreamToolReuseAndConcatenatedJSON(t *testing.T) {
	st, ch := newTestOpenAIStream(16)
	chunks := []string{
		// First tool call streamed in pieces.
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read","arguments":"{\"path\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}}]}}]}`,
		// Gateway reuses index 0 after completed JSON with a new `{` object.
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read","arguments":"{\"path\":\"b.go\"}"}}]}}]}`,
		// Gateway reuses index 0 with a different tool name.
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"grep","arguments":"{\"pattern\":\"foo\"}"}}]}}]}`,
		// Separate call with concatenated JSON objects in one payload.
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_cat","function":{"name":"ls","arguments":"{\"path\":\"x\"}{\"path\":\"y\"}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	for _, c := range chunks {
		st.HandlePayload(c)
	}
	st.Finish()
	close(ch)

	var calls []schema.AiEvent
	for ev := range ch {
		if ev.Type == "tool_call" {
			calls = append(calls, ev)
		}
	}
	if len(calls) != 5 {
		t.Fatalf("expected 5 tool calls, got %d: %+v", len(calls), calls)
	}
	if calls[0].Tool != "read" || calls[0].Args.(map[string]any)["path"] != "a.go" {
		t.Fatalf("call[0] = %+v", calls[0])
	}
	if calls[1].Tool != "read" || calls[1].Args.(map[string]any)["path"] != "b.go" {
		t.Fatalf("call[1] = %+v", calls[1])
	}
	if calls[2].Tool != "grep" || calls[2].Args.(map[string]any)["pattern"] != "foo" {
		t.Fatalf("call[2] = %+v", calls[2])
	}
	if calls[3].Tool != "ls" || calls[3].Args.(map[string]any)["path"] != "x" || calls[4].Args.(map[string]any)["path"] != "y" {
		t.Fatalf("concatenated calls = %+v %+v", calls[3], calls[4])
	}
}

func TestOpenAIStreamClampsCachedUsageTokens(t *testing.T) {
	cases := []struct {
		name          string
		payload       string
		wantInput     int
		wantCacheRead int
	}{
		{
			name:          "negative_cached_clamped_to_zero",
			payload:       `{"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":-50}}}`,
			wantInput:     100,
			wantCacheRead: 0,
		},
		{
			name:          "cached_exceeding_prompt_clamped_to_prompt",
			payload:       `{"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":250}}}`,
			wantInput:     0,
			wantCacheRead: 100,
		},
		{
			name:          "negative_prompt_clamped_to_zero",
			payload:       `{"usage":{"prompt_tokens":-10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":15}}}`,
			wantInput:     0,
			wantCacheRead: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, ch := newTestOpenAIStream(4)
			st.HandlePayload(tc.payload)
			close(ch)
			ev := <-ch
			if ev.Type != "usage" || ev.Usage == nil {
				t.Fatalf("expected usage event, got %+v", ev)
			}
			if ev.Usage.Input != tc.wantInput || ev.Usage.CacheRead != tc.wantCacheRead {
				t.Fatalf("usage = (in=%d cache=%d), want (in=%d cache=%d)",
					ev.Usage.Input, ev.Usage.CacheRead, tc.wantInput, tc.wantCacheRead)
			}
		})
	}
}

func BenchmarkOpenAIStreamToolArgs(b *testing.B) {
	const numDeltas = 1000
	first := `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_bench","function":{"name":"write","arguments":"{\"content\":\""}}]}}]}`
	mid := `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"abcdefghij"}}]}}]}`
	last := `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"}"}}]},"finish_reason":"tool_calls"}]}`

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st, ch := newTestOpenAIStream(16)
		st.HandlePayload(first)
		for j := 0; j < numDeltas; j++ {
			st.HandlePayload(mid)
		}
		st.HandlePayload(last)
		st.Finish()
		close(ch)
	}
}

func TestOpenAIStreamBraceChunksInsideStringAndReuse(t *testing.T) {
	st, ch := newTestOpenAIStream(16)
	// Stream a single tool call whose string value contains many `{` chunks
	// (e.g. Go/JS code), followed by a reused index for a second tool call.
	st.HandlePayload(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_code","function":{"name":"write","arguments":"{\"path\":\"a.go\",\"content\":\"package a\\n"}}]}}]} `)
	for i := 0; i < 200; i++ {
		st.HandlePayload(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{ x := \\\"{}\\\" }\\n"}}]}}]}`)
	}
	st.HandlePayload(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"}"}}]}}]}`)
	// Now gateway reuses index 0 for a brand-new call after completion.
	st.HandlePayload(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read","arguments":"{\"path\":\"a.go\"}"}}]},"finish_reason":"tool_calls"}]}`)
	st.Finish()
	close(ch)

	var calls []schema.AiEvent
	for ev := range ch {
		if ev.Type == "tool_call" {
			calls = append(calls, ev)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 tool calls, got %d: %+v", len(calls), calls)
	}
	if calls[0].Tool != "write" {
		t.Fatalf("call[0].Tool = %q, want write", calls[0].Tool)
	}
	content, _ := calls[0].Args.(map[string]any)["content"].(string)
	if strings.Count(content, `{ x := "{}" }`) != 200 {
		t.Fatalf("unexpected streamed content count: %d", strings.Count(content, `{ x := "{}" }`))
	}
	if calls[1].Tool != "read" || calls[1].Args.(map[string]any)["path"] != "a.go" {
		t.Fatalf("call[1] = %+v", calls[1])
	}
}

func BenchmarkOpenAIStreamBraceHeavyToolArgs(b *testing.B) {
	const numDeltas = 500
	first := `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_brace","function":{"name":"write","arguments":"{\"content\":\""}}]}}]}`
	mid := `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{ func f() { return } }\\n"}}]}}]}`
	last := `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"}"}}]},"finish_reason":"tool_calls"}]}`

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st, ch := newTestOpenAIStream(16)
		st.HandlePayload(first)
		for j := 0; j < numDeltas; j++ {
			st.HandlePayload(mid)
		}
		st.HandlePayload(last)
		st.Finish()
		close(ch)
	}
}
