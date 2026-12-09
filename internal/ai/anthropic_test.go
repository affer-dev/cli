package ai

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func newTestAnthropicStream(buf int) (*anthropicStream, chan schema.AiEvent) {
	ch := make(chan schema.AiEvent, buf)
	st := &anthropicStream{
		ctx:    context.Background(),
		ch:     ch,
		blocks: map[int]*anthropicToolAcc{},
	}
	return st, ch
}

func TestAnthropicStreamAllEventTypes(t *testing.T) {
	st, ch := newTestAnthropicStream(32)
	payloads := []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":120,"cache_creation_input_tokens":30,"cache_read_input_tokens":40}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"reasoning..."}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello "}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"world"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"read"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"main.go\"}"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":55}}`,
	}
	for _, p := range payloads {
		if !st.HandlePayload(p) {
			t.Fatalf("unexpected abort on %s", p)
		}
	}
	st.Finish()
	close(ch)

	var textBuf, reasonBuf strings.Builder
	var gotSig string
	var gotCall *schema.AiEvent
	var lastUsage *schema.Usage
	var stop schema.StopReason
	for ev := range ch {
		switch ev.Type {
		case "text_delta":
			textBuf.WriteString(ev.Text)
		case "reasoning_delta":
			reasonBuf.WriteString(ev.Text)
			if ec, ok := ev.ExtraContent.(map[string]any); ok {
				if m, ok := ec["anthropic"].(map[string]any); ok {
					if s, ok := m["signature"].(string); ok {
						gotSig = s
					}
				}
			}
		case "tool_call":
			e := ev
			gotCall = &e
		case "usage":
			lastUsage = ev.Usage
		case "end":
			stop = ev.StopReason
		}
	}

	if textBuf.String() != "hello world" {
		t.Fatalf("text = %q, want %q", textBuf.String(), "hello world")
	}
	if reasonBuf.String() != "reasoning..." || gotSig != "sig_abc" {
		t.Fatalf("reasoning=%q sig=%q", reasonBuf.String(), gotSig)
	}
	if gotCall == nil || gotCall.CallID != "toolu_1" || gotCall.Tool != "read" || gotCall.Args.(map[string]any)["path"] != "main.go" {
		t.Fatalf("tool_call = %+v", gotCall)
	}
	if lastUsage == nil || lastUsage.Input != 120 || lastUsage.CacheCreation != 30 || lastUsage.CacheRead != 40 || lastUsage.Output != 55 {
		t.Fatalf("usage = %+v", lastUsage)
	}
	if stop != schema.StopToolUse {
		t.Fatalf("stop = %q, want %q", stop, schema.StopToolUse)
	}
}

func TestAnthropicStreamInStreamErrorStatusMapping(t *testing.T) {
	cases := []struct {
		name       string
		payload    string
		wantStatus int
		wantSubstr string
	}{
		{
			name:       "rate_limit_error",
			payload:    `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`,
			wantStatus: http.StatusTooManyRequests,
			wantSubstr: "slow down",
		},
		{
			name:       "overloaded_error",
			payload:    `{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`,
			wantStatus: 529,
			wantSubstr: "overloaded",
		},
		{
			name:       "invalid_request_error",
			payload:    `{"type":"error","error":{"type":"invalid_request_error","message":"bad input"}}`,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "bad input",
		},
		{
			name:       "empty_message_falls_back_to_type",
			payload:    `{"type":"error","error":{"type":"overloaded_error","message":""}}`,
			wantStatus: 529,
			wantSubstr: "overloaded_error",
		},
		{
			name:       "top_level_string_message_fallback",
			payload:    `{"type":"error","message":"top level error"}`,
			wantStatus: http.StatusInternalServerError,
			wantSubstr: "top level error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, ch := newTestAnthropicStream(4)
			if st.HandlePayload(tc.payload) {
				t.Fatal("expected HandlePayload to return false on error event")
			}
			close(ch)
			ev := <-ch
			if ev.Type != "error" || ev.Status != tc.wantStatus || !strings.Contains(ev.Message, tc.wantSubstr) {
				t.Fatalf("error event = %+v, want status=%d substr=%q", ev, tc.wantStatus, tc.wantSubstr)
			}
		})
	}
}

func BenchmarkAnthropicStreamDeltas(b *testing.B) {
	const numDeltas = 1000
	textEv := `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"token chunk "}}`
	startTool := `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_bench","name":"write"}}`
	firstJSON := `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"content\":\""}}`
	midJSON := `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"abcdefghij"}}`
	lastJSON := `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"}"}}`
	stopTool := `{"type":"content_block_stop","index":1}`

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st, ch := newTestAnthropicStream(numDeltas + 16)
		for j := 0; j < numDeltas; j++ {
			st.HandlePayload(textEv)
		}
		st.HandlePayload(startTool)
		st.HandlePayload(firstJSON)
		for j := 0; j < numDeltas; j++ {
			st.HandlePayload(midJSON)
		}
		st.HandlePayload(lastJSON)
		st.HandlePayload(stopTool)
		st.Finish()
		close(ch)
	}
}
