package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

func writeResponsesEvents(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range events {
		fmt.Fprintf(w, "data: %s\n\n", event)
	}
}

func responsesTerminal(kind string, output []any, extra map[string]any) string {
	result := map[string]any{"status": "completed", "output": output}
	for k, v := range extra {
		result[k] = v
	}
	data, _ := json.Marshal(map[string]any{"type": kind, "response": result})
	return string(data)
}

func responseMessage(id, phase, text string) map[string]any {
	return map[string]any{"type": "message", "id": id, "status": "completed", "role": "assistant", "phase": phase,
		"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
}

func responseFunction(id, callID, name, args string) map[string]any {
	return map[string]any{"type": "function_call", "id": id, "call_id": callID, "name": name, "arguments": args, "status": "completed"}
}

// This mirrors the persisted domain contract, including the agent's coalescing
// and a JSON reload. It intentionally discards the stream's original grouping.
func persistedResponsesAssistant(t *testing.T, events []schema.AiEvent) schema.Message {
	t.Helper()
	msg := schema.Message{ID: "assistant", Role: schema.RoleAssistant}
	var text, reasoning strings.Builder
	var extra any
	for _, event := range events {
		switch event.Type {
		case "text_delta":
			text.WriteString(event.Text)
		case "reasoning_delta":
			reasoning.WriteString(event.Text)
			if event.ExtraContent != nil {
				extra = event.ExtraContent
			}
		}
	}
	if text.Len() > 0 {
		msg.Parts = append(msg.Parts, schema.Part{Type: schema.PartText, Text: text.String()})
	}
	if reasoning.Len() > 0 || extra != nil {
		msg.Parts = append(msg.Parts, schema.Part{Type: schema.PartReasoning, Text: reasoning.String(), ExtraContent: extra})
	}
	for _, event := range events {
		if event.Type == "tool_call" {
			msg.Parts = append(msg.Parts, schema.Part{Type: schema.PartToolCall, CallID: event.CallID, Tool: event.Tool, Args: event.Args, InvalidArgs: event.InvalidArgs})
		}
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var loaded schema.Message
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatal(err)
	}
	return loaded
}

func TestResponsesProviderRouting(t *testing.T) {
	for _, tc := range []struct {
		name, typ, path string
	}{
		{"openai", Presets["openai"].Type, "/v1/responses"},
		{"custom", "openai-responses", "/v1/responses"},
		{"legacy", "openai-compatible", "/v1/chat/completions"},
		{"openrouter", "openai-compatible", "/v1/chat/completions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths <- r.URL.Path
				if tc.typ == "openai-responses" {
					writeResponsesEvents(w, responsesTerminal("response.completed", []any{responseMessage("m", "final_answer", "ok")}, nil))
				} else {
					writeResponsesEvents(w, `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, "[DONE]")
				}
			}))
			defer server.Close()
			p, err := NewProvider(ProviderConfig{Type: tc.typ, Name: tc.name, BaseURL: server.URL + "/v1/", APIKey: "key"})
			if err != nil {
				t.Fatal(err)
			}
			for _, model := range []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-sol", "gpt-4.1"} {
				req := chatReq()
				req.Model = model
				stream, err := p.Chat(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				events := collect(stream)
				if got := <-paths; got != tc.path || textDeltas(events) != "ok" || stopOf(events) != schema.StopEndTurn {
					t.Fatalf("model %s: path=%s events=%+v", model, got, events)
				}
			}
		})
	}
}

func TestResponsesToolRoundTripAndStatelessReplay(t *testing.T) {
	output := []any{
		map[string]any{"type": "reasoning", "id": "rs_1", "summary": []any{map[string]any{"type": "summary_text", "text": "Checking files."}}, "encrypted_content": "opaque-ciphertext"},
		responseMessage("msg_1", "commentary", "I will inspect files."),
		responseFunction("fc_a", "call_a", "read", `{"path":"a.go"}`),
		responseFunction("fc_b", "call_b", "read", `{"path":"b.go"}`),
	}
	finalOutput := []any{responseMessage("msg_2", "final_answer", "Both files checked.")}
	bodies := make(chan map[string]any, 3)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("X-Custom") != "test" {
			t.Errorf("wrong path or headers: %s %v", r.URL.Path, r.Header)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		bodies <- body
		if calls.Add(1) == 1 {
			writeResponsesEvents(w,
				`{"type":"response.created","response":{"id":"resp_1"}}`,
				`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"Checking "}`,
				`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"files."}`,
				`{"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"I will inspect "}`,
				`{"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"files."}`,
				`{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"read","arguments":""}}`,
				`{"type":"response.output_item.added","output_index":3,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"read","arguments":""}}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":2,"delta":"{\"path\":"}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc_b","output_index":3,"delta":"{\"path\":\"b.go\"}"}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":2,"delta":"\"a.go\"}"}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc_a","output_index":2,"arguments":"{\"path\":\"a.go\"}"}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc_b","output_index":3,"arguments":"{\"path\":\"b.go\"}"}`,
				responsesTerminal("response.completed", output, map[string]any{"usage": map[string]any{
					"input_tokens": 100, "input_tokens_details": map[string]any{"cached_tokens": 40}, "output_tokens": 20,
					"output_tokens_details": map[string]any{"reasoning_tokens": 12},
				}}))
		} else {
			writeResponsesEvents(w, responsesTerminal("response.completed", finalOutput, nil))
		}
	}))
	defer server.Close()
	p, err := NewProvider(ProviderConfig{Type: Presets["openai"].Type, Name: "openai", BaseURL: server.URL + "/v1", APIKey: "key", Headers: map[string]string{"X-Custom": "test"},
		Models: map[string]schema.ModelPrice{"gpt-6.2-sol": {Input: 3, Output: 15, CacheOut: 0.5, CanReason: true}}})
	if err != nil {
		t.Fatal(err)
	}
	req := chatReq()
	req.Model, req.System, req.CacheKey, req.ReasoningEffort, req.MaxTokens = "gpt-6.2-sol", "stable instructions", "session-1", "high", 16384
	req.Tools = []ToolDef{{Name: "read", Parameters: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "offset": map[string]any{"type": "integer"}}, "required": []string{"path"}}}}
	stream, _ := p.Chat(context.Background(), req)
	events := collect(stream)
	if textDeltas(events) != "I will inspect files." || stopOf(events) != schema.StopToolUse {
		t.Fatalf("unexpected first round: %+v", events)
	}
	var reasoning strings.Builder
	var toolCalls []schema.AiEvent
	for _, event := range events {
		if event.Type == "reasoning_delta" {
			reasoning.WriteString(event.Text)
		}
		if event.Type == "tool_call" {
			toolCalls = append(toolCalls, event)
		}
	}
	if reasoning.String() != "Checking files." || len(toolCalls) != 2 || toolCalls[0].CallID != "call_a" || toolCalls[1].CallID != "call_b" || toolCalls[0].Args.(map[string]any)["path"] != "a.go" || toolCalls[1].Args.(map[string]any)["path"] != "b.go" {
		t.Fatalf("reasoning=%s calls=%+v", reasoning.String(), toolCalls)
	}
	usage := usageOf(events)
	if usage == nil || usage.Input != 60 || usage.CacheRead != 40 || usage.Output != 20 || math.Abs(usage.Cost-0.0005) > 1e-12 || usage.PricingUnknown {
		t.Fatalf("incorrect cached/reasoning cost accounting: %+v", usage)
	}
	firstBody := <-bodies
	if firstBody["max_output_tokens"] != float64(16384) || firstBody["max_tokens"] != nil || firstBody["max_completion_tokens"] != nil || firstBody["messages"] != nil || firstBody["store"] != false || firstBody["stream"] != true {
		t.Fatalf("wrong Responses request shape: %v", firstBody)
	}
	if firstBody["reasoning"].(map[string]any)["effort"] != "high" || firstBody["reasoning"].(map[string]any)["summary"] != "auto" || firstBody["tools"].([]any)[0].(map[string]any)["strict"] != false {
		t.Fatalf("reasoning or tool schema settings wrong: %v", firstBody)
	}
	req.Messages = append(req.Messages, persistedResponsesAssistant(t, events), schema.Message{Role: schema.RoleUser, Parts: []schema.Part{
		{Type: schema.PartToolResult, CallID: "call_a", Output: "a output"},
		{Type: schema.PartToolResult, CallID: "call_b", Output: "b output", IsError: true},
		{Type: schema.PartAttachment, Path: "inline.txt", Mime: "text/plain", Text: "attachment text"},
		{Type: schema.PartContext, Text: "remaining step budget"},
	}})
	stream, _ = p.Chat(context.Background(), req)
	secondEvents := collect(stream)
	secondBody := <-bodies
	input := secondBody["input"].([]any)
	encodedOutput, _ := json.Marshal(output)
	var expectedOutput []any
	_ = json.Unmarshal(encodedOutput, &expectedOutput)
	if len(input) != 8 || !reflect.DeepEqual(input[1:5], expectedOutput) {
		t.Fatalf("full ordered output was not replayed exactly: %v", input)
	}
	if input[5].(map[string]any)["call_id"] != "call_a" || input[5].(map[string]any)["output"] != "a output" || input[6].(map[string]any)["call_id"] != "call_b" {
		t.Fatalf("tool outputs lost call IDs or order: %v", input)
	}
	if textDeltas(secondEvents) != "Both files checked." || stopOf(secondEvents) != schema.StopEndTurn {
		t.Fatalf("second round: %+v", secondEvents)
	}
	req.Messages = append(req.Messages, persistedResponsesAssistant(t, secondEvents), schema.Message{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartText, Text: "continue"}}})
	stream, _ = p.Chat(context.Background(), req)
	collect(stream)
	thirdBody := <-bodies
	thirdInput := thirdBody["input"].([]any)
	if !reflect.DeepEqual(thirdInput[:len(input)], input) || thirdInput[len(input)].(map[string]any)["phase"] != "final_answer" {
		t.Fatalf("cached prefix or final assistant phase was lost: %v", thirdInput)
	}
	for _, body := range []map[string]any{firstBody, secondBody, thirdBody} {
		if body["instructions"] != req.System || body["prompt_cache_key"] != req.CacheKey || body["previous_response_id"] != nil {
			t.Fatalf("unstable instructions/cache or server-state dependency: %v", body)
		}
	}
}

func TestResponsesTerminalSafetyAndErrors(t *testing.T) {
	tool := responseFunction("fc_1", "call_1", "read", `{"path":"file"}`)
	for _, tc := range []struct {
		name   string
		events []string
		stop   schema.StopReason
		status int
		calls  int
	}{
		{"incomplete", []string{responsesTerminal("response.incomplete", []any{tool}, map[string]any{"status": "incomplete", "incomplete_details": map[string]any{"reason": "max_output_tokens"}, "usage": map[string]any{"input_tokens": 10, "output_tokens": 15}})}, schema.StopMaxTokens, 0, 0},
		{"filtered", []string{responsesTerminal("response.incomplete", []any{}, map[string]any{"status": "incomplete", "incomplete_details": map[string]any{"reason": "content_filter"}})}, schema.StopOther, 0, 0},
		{"top-level error", []string{`{"type":"error","code":"rate_limit_exceeded","message":"slow down"}`}, "", 429, 0},
		{"context error", []string{`{"type":"error","code":"context_length_exceeded","message":"too much input"}`}, "", 413, 0},
		{"failed", []string{responsesTerminal("response.failed", []any{tool}, map[string]any{"status": "failed", "error": map[string]any{"code": "server_error", "message": "failed upstream"}})}, "", 500, 0},
		{"malformed", []string{`{"type":`}, "", 500, 0},
		{"empty EOF", nil, schema.StopTruncated, 0, 0},
		{"dropped after function", []string{`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"{}"}}`, "[DONE]"}, schema.StopTruncated, 0, 0},
		{"terminal without response", []string{`{"type":"response.completed"}`}, "", 500, 0},
		{"nested error", []string{`{"type":"error","error":{"code":"invalid_request_error","message":"invalid request"}}`}, "", 400, 0},
		{"missing call ID", []string{responsesTerminal("response.completed", []any{responseFunction("fc_1", "", "read", "{}")}, nil)}, "", 500, 0},
		{"complete", []string{responsesTerminal("response.completed", []any{tool}, nil)}, schema.StopToolUse, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeResponsesEvents(w, tc.events...) }))
			defer server.Close()
			p, _ := NewProvider(ProviderConfig{Type: "openai-responses", BaseURL: server.URL})
			stream, _ := p.Chat(context.Background(), chatReq())
			events := collect(stream)
			calls, status := 0, 0
			for _, event := range events {
				if event.Type == "tool_call" {
					calls++
				}
				if event.Type == "error" {
					status = event.Status
				}
			}
			if stopOf(events) != tc.stop || calls != tc.calls || status != tc.status {
				t.Fatalf("events=%+v; want stop=%s calls=%d status=%d", events, tc.stop, tc.calls, tc.status)
			}
			if tc.name == "incomplete" && usageOf(events) == nil {
				t.Fatal("incomplete reasoning generation lost billable usage")
			}
		})
	}
}

func TestResponsesArgumentsAndRefusalDeltas(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeResponsesEvents(w,
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"read","arguments":""}}`,
			`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"read","arguments":""}}`,
			`{"type":"response.function_call_arguments.delta","item_id":"fc_b","output_index":1,"delta":"{\"path\":\"b\"}"}`,
			`{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":0,"delta":"{\"path\":"}`,
			`{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":0,"delta":"\"a\"}"}`,
			`{"type":"response.function_call_arguments.done","item_id":"fc_b","output_index":1,"arguments":"{\"path\":\"final b\"}"}`,
			`{"type":"response.completed","response":{"status":"completed"}}`)
	}))
	defer server.Close()
	p, _ := NewProvider(ProviderConfig{Type: "openai-responses", BaseURL: server.URL})
	stream, _ := p.Chat(context.Background(), chatReq())
	events := collect(stream)
	var calls []schema.AiEvent
	for _, event := range events {
		if event.Type == "tool_call" {
			calls = append(calls, event)
		}
	}
	if len(calls) != 2 || calls[0].CallID != "call_a" || calls[1].CallID != "call_b" || calls[0].Args.(map[string]any)["path"] != "a" || calls[1].Args.(map[string]any)["path"] != "final b" {
		t.Fatalf("parallel argument accumulation/finalization broken: %+v", events)
	}

	for _, tc := range []struct {
		name, delta, done, final string
	}{
		{"refusal", "response.refusal.delta", "response.refusal.done", "refusal"},
		{"text", "response.output_text.delta", "response.output_text.done", "text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				delta, _ := json.Marshal(map[string]any{"type": tc.delta, "output_index": 0, "content_index": 0, "delta": "message"})
				done, _ := json.Marshal(map[string]any{"type": tc.done, "output_index": 0, "content_index": 0, tc.final: "message"})
				writeResponsesEvents(w, string(delta), string(done), responsesTerminal("response.completed", []any{}, nil))
			}))
			defer server.Close()
			p, _ := NewProvider(ProviderConfig{Type: "openai-responses", BaseURL: server.URL})
			stream, _ := p.Chat(context.Background(), chatReq())
			if events := collect(stream); textDeltas(events) != "message" || stopOf(events) != schema.StopEndTurn {
				t.Fatalf("duplicate/missing text: %+v", events)
			}
		})
	}

	invalidServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeResponsesEvents(w, responsesTerminal("response.completed", []any{responseFunction("fc", "call", "read", `{"unfinished":`)}, nil))
	}))
	defer invalidServer.Close()
	invalid, _ := NewProvider(ProviderConfig{Type: "openai-responses", BaseURL: invalidServer.URL})
	stream, _ = invalid.Chat(context.Background(), chatReq())
	if events := collect(stream); firstToolCall(events) == nil || firstToolCall(events).InvalidArgs != `{"unfinished":` || firstToolCall(events).Args != nil {
		t.Fatalf("malformed tool arguments not preserved for correction: %+v", events)
	}
}

func TestResponsesRetryOverflowAndQuota(t *testing.T) {
	oldDelay := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = oldDelay })
	t.Run("retry then adapt", func(t *testing.T) {
		bodies := make(chan map[string]any, 3)
		var attempts, retries atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			bodies <- body
			switch attempts.Add(1) {
			case 1:
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"error":{"code":"rate_limit_exceeded","message":"try again"}}`)
			case 2:
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"code":"context_length_exceeded","message":"input is too long"}}`)
			default:
				writeResponsesEvents(w, responsesTerminal("response.completed", []any{responseMessage("m", "final_answer", "ok")}, nil))
			}
		}))
		defer server.Close()
		p, _ := NewProvider(ProviderConfig{Type: "openai-responses", BaseURL: server.URL})
		req := chatReq()
		req.MaxTokens, req.CacheKey, req.System = 8192, "stable-key", "stable instructions"
		req.OnRetry = func(info RetryInfo) {
			if info.StatusCode != 429 || info.Attempt != 1 {
				t.Errorf("wrong retry info: %+v", info)
			}
			retries.Add(1)
		}
		stream, _ := p.Chat(context.Background(), req)
		events := collect(stream)
		first, second, third := <-bodies, <-bodies, <-bodies
		if attempts.Load() != 3 || retries.Load() != 1 || !reflect.DeepEqual(first, second) || first["max_output_tokens"] != float64(8192) || third["max_output_tokens"] != float64(4096) || third["instructions"] != first["instructions"] || third["prompt_cache_key"] != first["prompt_cache_key"] || textDeltas(events) != "ok" {
			t.Fatalf("retry/adaptation requests=%v %v %v events=%+v", first, second, third, events)
		}
	})
	for _, tc := range []struct {
		name, body string
		status     int
		want       int
	}{
		{"unrecoverable context", `{"error":{"code":"context_length_exceeded","message":"input is too long"}}`, 400, 413},
		{"quota", `{"error":{"code":"insufficient_quota","message":"out of credits"}}`, 429, 429},
		{"bad model", `{"error":{"code":"model_not_found","message":"unknown model"}}`, 400, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			p, _ := NewProvider(ProviderConfig{Type: "openai-responses", BaseURL: server.URL})
			req := chatReq()
			req.MaxTokens = 1024
			stream, _ := p.Chat(context.Background(), req)
			events := collect(stream)
			if attempts.Load() != 1 || len(events) != 1 || events[0].Type != "error" || events[0].Status != tc.want {
				t.Fatalf("attempts=%d events=%+v", attempts.Load(), events)
			}
		})
	}
}

func TestResponsesCancellationAndTimeout(t *testing.T) {
	for _, phase := range []string{"headers", "stream", "retry"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := make(chan struct{}, 1)
			release := make(chan struct{})
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				if phase == "retry" {
					w.WriteHeader(http.StatusTooManyRequests)
					fmt.Fprint(w, `{"error":{"code":"rate_limit_exceeded","message":"retry"}}`)
					return
				}
				if phase == "stream" {
					writeResponsesEvents(w, `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call","name":"read","arguments":"{}"}}`)
					w.(http.Flusher).Flush()
				}
				started <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer func() { close(release); server.Close() }()
			p, _ := NewProvider(ProviderConfig{Type: "openai-responses", BaseURL: server.URL})
			req := chatReq()
			req.OnRetry = func(RetryInfo) { started <- struct{}{} }
			stream, _ := p.Chat(ctx, req)
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("request did not reach cancellation phase")
			}
			cancel()
			done := make(chan []schema.AiEvent, 1)
			go func() { done <- collect(stream) }()
			select {
			case events := <-done:
				if firstToolCall(events) != nil || attempts.Load() != 1 {
					t.Fatalf("cancellation executed tools/retried: %+v attempts=%d", events, attempts.Load())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("canceled transport did not close")
			}
		})
	}

	for _, phase := range []string{"first-event", "idle"} {
		t.Run(phase+" timeout", func(t *testing.T) {
			previousFirst, previousIdle := streamFirstEventTimeout, streamIdleTimeout
			streamFirstEventTimeout, streamIdleTimeout = 30*time.Millisecond, 30*time.Millisecond
			t.Cleanup(func() { streamFirstEventTimeout, streamIdleTimeout = previousFirst, previousIdle })
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				if phase == "idle" {
					writeResponsesEvents(w, `{"type":"response.created","response":{"id":"resp"}}`)
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer func() { close(release); server.Close() }()
			p, _ := NewProvider(ProviderConfig{Type: "openai-responses", BaseURL: server.URL})
			stream, _ := p.Chat(context.Background(), chatReq())
			events := collect(stream)
			marker := "timed out"
			if phase == "idle" {
				marker = "stalled"
			}
			if len(events) != 1 || events[0].Type != "error" || !strings.Contains(events[0].Message, marker) {
				t.Fatalf("%s timeout not surfaced: %+v", phase, events)
			}
		})
	}
}

func TestResponsesAttachmentsAndLegacyHistory(t *testing.T) {
	dir := t.TempDir()
	imagePath, pdfPath := filepath.Join(dir, "image.png"), filepath.Join(dir, "file.pdf")
	if err := os.WriteFile(imagePath, []byte("png-data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pdfPath, []byte("%PDF-data"), 0600); err != nil {
		t.Fatal(err)
	}
	bodies := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies <- body
		writeResponsesEvents(w, responsesTerminal("response.completed", []any{}, nil))
	}))
	defer server.Close()
	p, _ := NewProvider(ProviderConfig{Type: "openai-responses", BaseURL: server.URL})
	req := chatReq()
	req.Messages = append(req.Messages,
		schema.Message{Role: schema.RoleAssistant, Parts: []schema.Part{
			{Type: schema.PartReasoning, Text: "private old reasoning"},
			{Type: schema.PartText, Text: "checking"},
			{Type: schema.PartToolCall, CallID: "old-call", Tool: "read", Args: map[string]any{"path": "file"}},
		}}, schema.Message{Role: schema.RoleUser, Parts: []schema.Part{
			{Type: schema.PartToolResult, CallID: "old-call", Output: strings.Repeat("x", 20000)},
			{Type: schema.PartAttachment, Path: imagePath, Mime: "image/png"},
			{Type: schema.PartAttachment, Path: pdfPath, Mime: "application/pdf"},
			{Type: schema.PartAttachment, Path: "saved.txt", Mime: "text/plain", Text: "saved inline text"},
		}})
	stream, _ := p.Chat(context.Background(), req)
	collect(stream)
	body := <-bodies
	input := body["input"].([]any)
	if len(input) != 5 || input[2].(map[string]any)["type"] != "function_call" || input[3].(map[string]any)["type"] != "function_call_output" || len(input[3].(map[string]any)["output"].(string)) > replayCapChars {
		t.Fatalf("legacy tool history or replay cap broken: %v", input)
	}
	content := input[4].(map[string]any)["content"].([]any)
	image, pdf, text := content[0].(map[string]any), content[1].(map[string]any), content[2].(map[string]any)
	if image["type"] != "input_image" || image["image_url"] != "data:image/png;base64,cG5nLWRhdGE=" || pdf["type"] != "input_file" || pdf["filename"] != "file.pdf" || pdf["file_data"] != "data:application/pdf;base64,JVBERi1kYXRh" || text["type"] != "input_text" || !strings.Contains(text["text"].(string), "saved inline text") {
		t.Fatalf("incorrect multimodal wire types: %v", content)
	}
	data, _ := json.Marshal(body)
	if strings.Contains(string(data), "private old reasoning") || body["reasoning"] != nil {
		t.Fatal("plaintext reasoning replayed or provider defaults changed")
	}

	req.Messages = []schema.Message{{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartAttachment, Path: filepath.Join(dir, "missing.png"), Mime: "image/png"}}}}
	stream, _ = p.Chat(context.Background(), req)
	events := collect(stream)
	if len(events) != 1 || events[0].Type != "error" || !strings.Contains(events[0].Message, "attachment") {
		t.Fatalf("missing attachment not reported: %+v", events)
	}
}

func TestOpenAITransportsUnknownPricing(t *testing.T) {
	for _, typ := range []string{"openai-compatible", "openai-responses"} {
		t.Run(typ, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if typ == "openai-responses" {
					writeResponsesEvents(w, responsesTerminal("response.completed", []any{}, map[string]any{"usage": map[string]any{"input_tokens": 100, "output_tokens": 20, "input_tokens_details": map[string]any{"cached_tokens": 30}}}))
				} else {
					writeResponsesEvents(w, `{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":30}}}`, "[DONE]")
				}
			}))
			defer server.Close()
			p, _ := NewProvider(ProviderConfig{Type: typ, BaseURL: server.URL, Models: map[string]schema.ModelPrice{"m-1": {Input: 3, Output: 15, PricingUnknown: true}}})
			stream, _ := p.Chat(context.Background(), chatReq())
			events := collect(stream)
			if usage := usageOf(events); usage == nil || !usage.PricingUnknown || usage.Cost != 0 || usage.Input != 70 || usage.CacheRead != 30 || usage.Output != 20 {
				t.Fatalf("unknown pricing did not survive transport: %+v", usage)
			}
		})
	}
	if ThinkingBudget("ultra", 65536) != 32768 || ThinkingBudget("ultra", 8192) != 7168 {
		t.Fatal("ultra thinking budget missing or exceeds output allowance")
	}
}

func TestAdaptersDistinguishMissingAndVerifiedFreePricing(t *testing.T) {
	for _, tc := range []struct {
		typ    string
		events []string
	}{
		{"anthropic", []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":70,"cache_read_input_tokens":30}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
			`{"type":"message_stop"}`,
		}},
		{"openai-compatible", []string{
			`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":30}}}`,
			"[DONE]",
		}},
		{"openai-responses", []string{
			responsesTerminal("response.completed", []any{}, map[string]any{"usage": map[string]any{
				"input_tokens": 100, "output_tokens": 20,
				"input_tokens_details": map[string]any{"cached_tokens": 30},
			}}),
		}},
		{"gemini", []string{
			`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"cachedContentTokenCount":30}}`,
		}},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeResponsesEvents(w, tc.events...)
			}))
			defer server.Close()
			for _, verifiedFree := range []bool{false, true} {
				cfg := ProviderConfig{Type: tc.typ, BaseURL: server.URL, APIKey: "test-key"}
				if verifiedFree {
					cfg.Models = map[string]schema.ModelPrice{"m-1": {}}
				}
				provider, err := NewProvider(cfg)
				if err != nil {
					t.Fatal(err)
				}
				stream, err := provider.Chat(context.Background(), chatReq())
				if err != nil {
					t.Fatal(err)
				}
				usage := usageOf(collect(stream))
				wantUnknown := !verifiedFree
				if usage == nil || usage.PricingUnknown != wantUnknown || usage.Cost != 0 || usage.ContextTokens() != 100 || usage.Output != 20 {
					t.Fatalf("verifiedFree=%v: usage=%+v", verifiedFree, usage)
				}
			}
		})
	}
}

func TestResponsesSummaryCapabilityIsSeparateFromReasoning(t *testing.T) {
	for _, tc := range []struct {
		model   string
		summary bool
	}{
		{"o1", false},
		{"o3-mini-2025-01-31", false},
		{"future-reasoning-model", false},
		{"o4-mini", true},
		{"gpt-6.2-astra", true},
		{"gpt-6.2-sol-2026-11-01", true},
	} {
		t.Run(tc.model, func(t *testing.T) {
			output := []any{map[string]any{"type": "reasoning", "id": "rs_1", "summary": []any{}, "encrypted_content": "opaque-reasoning"},
				responseMessage("msg", "final_answer", "answer")}
			bodies := make(chan map[string]any, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				bodies <- body
				writeResponsesEvents(w, responsesTerminal("response.completed", output, nil))
			}))
			defer server.Close()
			p, _ := NewProvider(ProviderConfig{Type: "openai-responses", BaseURL: server.URL, Models: map[string]schema.ModelPrice{tc.model: {CanReason: true}}})
			req := chatReq()
			req.Model, req.ReasoningEffort = tc.model, "high"
			stream, _ := p.Chat(context.Background(), req)
			events := collect(stream)
			req.Messages = append(req.Messages, persistedResponsesAssistant(t, events), schema.Message{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartText, Text: "continue"}}})
			stream, _ = p.Chat(context.Background(), req)
			collect(stream)
			for round := 0; round < 2; round++ {
				body := <-bodies
				reasoning := body["reasoning"].(map[string]any)
				if reasoning["effort"] != "high" || (reasoning["summary"] == "auto") != tc.summary || body["store"] != false || body["include"].([]any)[0] != "reasoning.encrypted_content" {
					t.Fatalf("round %d: summary capability changed effort/continuation: %v", round, body)
				}
				if round == 1 && body["input"].([]any)[1].(map[string]any)["encrypted_content"] != "opaque-reasoning" {
					t.Fatalf("encrypted reasoning was lost without summaries: %v", body)
				}
			}
		})
	}
}

func TestResponsesFinishMalformedFunctionCallItemNoPanic(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  json.RawMessage
	}{
		{name: "null", raw: json.RawMessage(`null`)},
		{name: "empty", raw: json.RawMessage(``)},
		{name: "malformed", raw: json.RawMessage(`{"type":`)},
		{name: "array", raw: json.RawMessage(`["not","an","object"]`)},
		{name: "string", raw: json.RawMessage(`"not-an-object"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan schema.AiEvent, 8)
			st := newResponsesStream(context.Background(), schema.ModelPrice{}, ch).(*responsesStream)
			st.items[0] = tc.raw
			st.calls[0] = &responsesItem{
				Type:      "function_call",
				ID:        "fc_1",
				CallID:    "call_1",
				Name:      "read",
				Arguments: `{"path":"a.go"}`,
				Status:    "completed",
			}

			if cont := st.finish("response.completed", &responsesResult{Status: "completed"}); cont {
				t.Fatal("finish returned true, want false")
			}
			close(ch)
			events := collect(ch)
			var gotErr *schema.AiEvent
			for i := range events {
				if events[i].Type == "tool_call" {
					t.Fatalf("unexpected tool_call emitted for malformed item: %+v", events[i])
				}
				if events[i].Type == "error" {
					gotErr = &events[i]
				}
			}
			if gotErr == nil || !strings.Contains(gotErr.Message, "invalid function call item") {
				t.Fatalf("expected invalid function call item error event, got %+v", events)
			}
		})
	}

	t.Run("sse_null_output_item_done", func(t *testing.T) {
		ch := make(chan schema.AiEvent, 8)
		st := newResponsesStream(context.Background(), schema.ModelPrice{}, ch).(*responsesStream)
		st.HandlePayload(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":""}}`)
		st.HandlePayload(`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"path\":\"a.go\"}"}`)
		st.HandlePayload(`{"type":"response.output_item.done","output_index":0,"item":null}`)
		st.HandlePayload(`{"type":"response.completed","response":{"status":"completed"}}`)
		close(ch)
		events := collect(ch)
		var gotErr bool
		for _, ev := range events {
			if ev.Type == "tool_call" {
				t.Fatalf("unexpected tool_call emitted: %+v", ev)
			}
			if ev.Type == "error" && strings.Contains(ev.Message, "invalid function call item") {
				gotErr = true
			}
		}
		if !gotErr {
			t.Fatalf("expected invalid function call item error, got %+v", events)
		}
	})
}

func TestResponsesFinishFunctionCallFallbackPreservesUnknownFields(t *testing.T) {
	ch := make(chan schema.AiEvent, 8)
	st := newResponsesStream(context.Background(), schema.ModelPrice{}, ch).(*responsesStream)

	st.HandlePayload(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"","status":"completed","custom_meta":"keep-me"}}`)
	st.HandlePayload(`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"path\":"}`)
	st.HandlePayload(`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"\"main.go\"}"}`)
	// Omit output_item.done and omit response.output so finish reconstructs from st.items[0].
	st.HandlePayload(`{"type":"response.completed","response":{"status":"completed"}}`)
	close(ch)

	events := collect(ch)
	if stopOf(events) != schema.StopToolUse {
		t.Fatalf("stop = %v, want StopToolUse (events=%+v)", stopOf(events), events)
	}
	var gotCall *schema.AiEvent
	var replayOutput []json.RawMessage
	for i := range events {
		if events[i].Type == "tool_call" {
			gotCall = &events[i]
		}
		if events[i].Type == "reasoning_delta" {
			if ec, ok := events[i].ExtraContent.(map[string]any); ok {
				if rep, ok := ec[responsesReplayKey].(responsesReplay); ok {
					replayOutput = rep.Output
				}
			}
		}
	}
	if gotCall == nil || gotCall.CallID != "call_1" || gotCall.Tool != "read" {
		t.Fatalf("missing or wrong tool_call: %+v", gotCall)
	}
	args, ok := gotCall.Args.(map[string]any)
	if !ok || args["path"] != "main.go" {
		t.Fatalf("tool_call args = %#v, want path=main.go", gotCall.Args)
	}
	if len(replayOutput) != 1 {
		t.Fatalf("replay output len = %d, want 1", len(replayOutput))
	}
	var replayed map[string]any
	if err := json.Unmarshal(replayOutput[0], &replayed); err != nil {
		t.Fatalf("unmarshal replay item: %v", err)
	}
	if replayed["custom_meta"] != "keep-me" {
		t.Errorf("unknown field custom_meta lost: %#v", replayed)
	}
	if replayed["arguments"] != `{"path":"main.go"}` {
		t.Errorf("replayed arguments = %#v, want %q", replayed["arguments"], `{"path":"main.go"}`)
	}
}

func TestResponsesReasoningTextAndSummaryNoKeyCollision(t *testing.T) {
	ch := make(chan schema.AiEvent, 32)
	st := newResponsesStream(context.Background(), schema.ModelPrice{}, ch)

	payloads := []string{
		`{"type":"response.reasoning_text.delta","output_index":0,"content_index":0,"delta":"step 1 "}`,
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"sum A "}`,
		`{"type":"response.reasoning_text.done","output_index":0,"content_index":0,"text":"step 1 complete"}`,
		`{"type":"response.reasoning_summary_text.done","output_index":0,"summary_index":0,"text":"sum A final"}`,
		`{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","id":"r1","summary":[{"text":"sum A final"}]}]}}`,
	}
	for _, p := range payloads {
		st.HandlePayload(p)
	}
	close(ch)

	var reasoning []string
	for ev := range ch {
		if ev.Type == "reasoning_delta" && ev.Text != "" {
			reasoning = append(reasoning, ev.Text)
		}
	}
	want := []string{"step 1 ", "sum A ", "complete", "final"}
	if !reflect.DeepEqual(reasoning, want) {
		t.Fatalf("reasoning deltas = %#v, want %#v", reasoning, want)
	}
}

func TestResponsesPreservesStreamedArgsOnEmptyOutputItemDone(t *testing.T) {
	ch := make(chan schema.AiEvent, 16)
	st := newResponsesStream(context.Background(), schema.ModelPrice{}, ch)

	payloads := []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"write","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"{\"path\":"}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"\"a.txt\",\"content\":\"hello\"}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"write","status":"completed","arguments":""}}`,
		`{"type":"response.completed","response":{"status":"completed","output":null}}`,
	}
	for _, p := range payloads {
		st.HandlePayload(p)
	}
	close(ch)

	var events []schema.AiEvent
	for ev := range ch {
		events = append(events, ev)
	}
	tc := firstToolCall(events)
	if tc == nil {
		t.Fatalf("expected tool_call event, got %+v", events)
	}
	if tc.CallID != "call_1" || tc.Tool != "write" {
		t.Fatalf("unexpected tool_call header: %+v", tc)
	}
	args, ok := tc.Args.(map[string]any)
	if !ok || args["path"] != "a.txt" || args["content"] != "hello" {
		t.Fatalf("expected preserved tool arguments, got args=%#v invalid=%q", tc.Args, tc.InvalidArgs)
	}
}

func BenchmarkResponsesStreamDeltas(b *testing.B) {
	const numDeltas = 1000
	textPayloads := make([]string, numDeltas)
	argPayloads := make([]string, numDeltas)
	for i := 0; i < numDeltas; i++ {
		textPayloads[i] = `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"token chunk "}`
		argPayloads[i] = `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_1","delta":"abcdefghij"}`
	}
	addItem := `{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"write","arguments":""}}`

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ch := make(chan schema.AiEvent, numDeltas+16)
		st := newResponsesStream(context.Background(), schema.ModelPrice{}, ch)
		st.HandlePayload(addItem)
		for _, p := range textPayloads {
			st.HandlePayload(p)
		}
		for _, p := range argPayloads {
			st.HandlePayload(p)
		}
	}
}
