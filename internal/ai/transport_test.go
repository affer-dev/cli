package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

type providerFixture struct {
	name       string
	typ        string
	wantPath   string
	okEvents   []string
	firstChunk string
	wantText   string
}

var allProviderFixtures = []providerFixture{
	{
		name:     "anthropic",
		typ:      "anthropic",
		wantPath: "/v1/messages",
		okEvents: []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":5}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		},
		firstChunk: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
		wantText:   "hello",
	},
	{
		name:     "openai",
		typ:      "openai-compatible",
		wantPath: "/chat/completions",
		okEvents: []string{
			`{"choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}]}`,
			`[DONE]`,
		},
		firstChunk: `{"choices":[{"delta":{"content":"hello"}}]}`,
		wantText:   "hello",
	},
	{
		name:     "responses",
		typ:      "openai-responses",
		wantPath: "/responses",
		okEvents: []string{
			`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"hello"}`,
			`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"m1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello"}]}]}}`,
		},
		firstChunk: `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"hello"}`,
		wantText:   "hello",
	},
	{
		name:     "gemini",
		typ:      "gemini",
		wantPath: "/models/m-1:streamGenerateContent",
		okEvents: []string{
			`{"candidates":[{"content":{"parts":[{"text":"hello"}]},"finishReason":"STOP"}]}`,
		},
		firstChunk: `{"candidates":[{"content":{"parts":[{"text":"hello"}]}}]}`,
		wantText:   "hello",
	},
}

func writeSSEEvents(w http.ResponseWriter, events []string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	for _, ev := range events {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", ev)
		if fl != nil {
			fl.Flush()
		}
	}
}

func TestTransportRetryAndSkipDecisionsPerProvider(t *testing.T) {
	oldBase := retryBaseDelay
	retryBaseDelay = 5 * time.Millisecond
	t.Cleanup(func() { retryBaseDelay = oldBase })

	type retryCase struct {
		name          string
		firstStatus   int
		firstBody     string
		alwaysError   bool
		networkCut    bool
		cancelContext bool
		wantAttempts  int32
		wantRetries   int
		wantRetryCode int
		wantErrStatus int
		wantSuccess   bool
	}

	cases := []retryCase{
		{
			name:          "429_transient_retries",
			firstStatus:   http.StatusTooManyRequests,
			firstBody:     `{"error":{"message":"rate limit exceeded"}}`,
			wantAttempts:  2,
			wantRetries:   1,
			wantRetryCode: http.StatusTooManyRequests,
			wantSuccess:   true,
		},
		{
			name:          "429_quota_exhausted_skips_retry",
			firstStatus:   http.StatusTooManyRequests,
			firstBody:     `{"error":{"message":"You exceeded your current quota","type":"insufficient_quota"}}`,
			wantAttempts:  1,
			wantRetries:   0,
			wantErrStatus: http.StatusTooManyRequests,
		},
		{
			name:          "503_server_error_retries",
			firstStatus:   http.StatusServiceUnavailable,
			firstBody:     `{"error":{"message":"service temporarily unavailable"}}`,
			wantAttempts:  2,
			wantRetries:   1,
			wantRetryCode: http.StatusServiceUnavailable,
			wantSuccess:   true,
		},
		{
			name:          "500_internal_error_retries",
			firstStatus:   http.StatusInternalServerError,
			firstBody:     `{"error":{"message":"internal server error"}}`,
			wantAttempts:  2,
			wantRetries:   1,
			wantRetryCode: http.StatusInternalServerError,
			wantSuccess:   true,
		},
		{
			name:          "400_client_error_skips_retry",
			firstStatus:   http.StatusBadRequest,
			firstBody:     `{"error":{"message":"invalid parameter"}}`,
			wantAttempts:  1,
			wantRetries:   0,
			wantErrStatus: http.StatusBadRequest,
		},
		{
			name:          "400_unrecoverable_overflow_normalizes_to_413",
			firstStatus:   http.StatusBadRequest,
			firstBody:     `{"error":{"message":"prompt is too long: 210000 tokens > 200000 maximum"}}`,
			alwaysError:   true,
			wantAttempts:  2, // 1 initial + 1 clamped to minMaxTokens before exhausting adaptation
			wantRetries:   0,
			wantErrStatus: http.StatusRequestEntityTooLarge,
		},
		{
			name:          "network_cut_retries",
			networkCut:    true,
			wantAttempts:  2,
			wantRetries:   1,
			wantRetryCode: 0,
			wantSuccess:   true,
		},
		{
			name:          "context_canceled_skips_retry",
			cancelContext: true,
			wantAttempts:  0,
			wantRetries:   0,
			wantErrStatus: 0,
		},
	}

	for _, pf := range allProviderFixtures {
		t.Run(pf.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					var attempts atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						n := attempts.Add(1)
						if n == 1 || tc.alwaysError {
							if tc.networkCut {
								if hj, ok := w.(http.Hijacker); ok {
									conn, _, err := hj.Hijack()
									if err == nil {
										_ = conn.Close()
										return
									}
								}
							}
							if tc.firstStatus != 0 {
								w.WriteHeader(tc.firstStatus)
								_, _ = w.Write([]byte(tc.firstBody))
								return
							}
						}
						writeSSEEvents(w, pf.okEvents)
					}))
					defer srv.Close()

					p, err := NewProvider(cfgFor(srv.URL, pf.typ))
					if err != nil {
						t.Fatal(err)
					}

					var mu sync.Mutex
					var retries []RetryInfo
					req := chatReq()
					req.OnRetry = func(info RetryInfo) {
						mu.Lock()
						retries = append(retries, info)
						mu.Unlock()
					}

					ctx := context.Background()
					if tc.cancelContext {
						var cancel context.CancelFunc
						ctx, cancel = context.WithCancel(ctx)
						cancel()
					}

					ch, err := p.Chat(ctx, req)
					if err != nil {
						t.Fatal(err)
					}
					evs := collect(ch)

					if got := attempts.Load(); got != tc.wantAttempts {
						t.Fatalf("attempts = %d, want %d (events=%+v)", got, tc.wantAttempts, evs)
					}
					mu.Lock()
					gotRetries := append([]RetryInfo(nil), retries...)
					mu.Unlock()
					if len(gotRetries) != tc.wantRetries {
						t.Fatalf("OnRetry calls = %d (%+v), want %d", len(gotRetries), gotRetries, tc.wantRetries)
					}
					if tc.wantRetries > 0 {
						r0 := gotRetries[0]
						if r0.Attempt != 1 || r0.MaxAttempts != maxRetryAttempts || r0.StatusCode != tc.wantRetryCode || r0.Wait <= 0 || r0.Reason == "" {
							t.Fatalf("unexpected RetryInfo: %+v", r0)
						}
					}

					if tc.wantSuccess {
						if got := textDeltas(evs); got != pf.wantText {
							t.Fatalf("text = %q, want %q (events=%+v)", got, pf.wantText, evs)
						}
						if stopOf(evs) != schema.StopEndTurn {
							t.Fatalf("stop = %v, want end_turn", stopOf(evs))
						}
						return
					}

					if tc.cancelContext {
						// Canceled context may either drop the error event on select or emit status 0.
						for _, ev := range evs {
							if ev.Type == "end" {
								t.Fatalf("unexpected end event on canceled context: %+v", evs)
							}
						}
						return
					}

					var errEv *schema.AiEvent
					for i := range evs {
						if evs[i].Type == "error" {
							errEv = &evs[i]
							break
						}
					}
					if errEv == nil || errEv.Status != tc.wantErrStatus {
						t.Fatalf("error event = %+v, want status %d (all=%+v)", errEv, tc.wantErrStatus, evs)
					}
				})
			}
		})
	}
}

// chunkedReader yields at most chunkSize bytes per Read call to stress SSE
// framing across arbitrary network/buffer boundaries.
type chunkedReader struct {
	data      []byte
	chunkSize int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > r.chunkSize {
		n = r.chunkSize
	}
	if n > len(r.data) {
		n = len(r.data)
	}
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

func TestSSEFragmentationMultiLineCommentsAndDone(t *testing.T) {
	raw := strings.Join([]string{
		": keepalive comment",
		"",
		"event: message",
		"data: first-line",
		"data: second-line",
		"",
		": another keepalive\r",
		"\r",
		"data: {\"chunk\":\"split-across-bytes\"}\r",
		"\r",
		"data: [DONE]",
		"",
	}, "\n")

	for _, chunkSize := range []int{1, 2, 3, 7, 19} {
		t.Run(fmt.Sprintf("chunk_%d", chunkSize), func(t *testing.T) {
			sr := newSSEReader(&chunkedReader{data: []byte(raw), chunkSize: chunkSize})
			var payloads []string
			var comments []string
			for {
				p, c, err := sr.nextEvent()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("nextEvent error: %v", err)
				}
				if p != "" {
					payloads = append(payloads, p)
				}
				if c != "" {
					comments = append(comments, c)
				}
			}

			wantPayloads := []string{
				"first-line\nsecond-line",
				`{"chunk":"split-across-bytes"}`,
				"[DONE]",
			}
			if len(payloads) != len(wantPayloads) {
				t.Fatalf("payloads = %#v, want %#v", payloads, wantPayloads)
			}
			for i := range wantPayloads {
				if payloads[i] != wantPayloads[i] {
					t.Fatalf("payload[%d] = %q, want %q", i, payloads[i], wantPayloads[i])
				}
			}
			if len(comments) != 2 || comments[0] != "keepalive comment" || comments[1] != "another keepalive" {
				t.Fatalf("comments = %#v, want 2 keepalive comments", comments)
			}
		})
	}
}

func TestTransportFragmentedSSEAcrossProviders(t *testing.T) {
	for _, pf := range allProviderFixtures {
		t.Run(pf.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fl, _ := w.(http.Flusher)

				var wire strings.Builder
				wire.WriteString(": keepalive before data\n\n")
				for _, ev := range pf.okEvents {
					wire.WriteString("data: ")
					wire.WriteString(ev)
					wire.WriteString("\n\n")
				}
				// Drip 5 bytes per flush to split field names, JSON, and delimiters.
				b := []byte(wire.String())
				for i := 0; i < len(b); i += 5 {
					end := i + 5
					if end > len(b) {
						end = len(b)
					}
					_, _ = w.Write(b[i:end])
					if fl != nil {
						fl.Flush()
					}
				}
			}))
			defer srv.Close()

			p, err := NewProvider(cfgFor(srv.URL, pf.typ))
			if err != nil {
				t.Fatal(err)
			}
			evs := collect(mustChat(t, p, chatReq()))
			if got := textDeltas(evs); got != pf.wantText {
				t.Fatalf("text = %q, want %q (events=%+v)", got, pf.wantText, evs)
			}
			if stopOf(evs) != schema.StopEndTurn {
				t.Fatalf("stop = %v, want end_turn (events=%+v)", stopOf(evs), evs)
			}
		})
	}
}

func TestTransportTimeoutParityAllProviders(t *testing.T) {
	t.Run("first_event_timeout", func(t *testing.T) {
		withShortStreamTimeouts(t, 80*time.Millisecond, 80*time.Millisecond, 20*time.Millisecond)
		for _, pf := range allProviderFixtures {
			t.Run(pf.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if fl, ok := w.(http.Flusher); ok {
						fl.Flush()
					}
					<-r.Context().Done()
				}))
				defer srv.Close()

				p, err := NewProvider(cfgFor(srv.URL, pf.typ))
				if err != nil {
					t.Fatal(err)
				}
				evs := collect(mustChat(t, p, chatReq()))
				if len(evs) == 0 || evs[len(evs)-1].Type != "error" ||
					!strings.Contains(evs[len(evs)-1].Message, "waiting for first response chunk") {
					t.Fatalf("%s: want first-event timeout error, got %+v", pf.name, evs)
				}
			})
		}
	})

	t.Run("idle_timeout_after_first_chunk", func(t *testing.T) {
		withShortStreamTimeouts(t, 150*time.Millisecond, 80*time.Millisecond, 20*time.Millisecond)
		for _, pf := range allProviderFixtures {
			t.Run(pf.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprintf(w, "data: %s\n\n", pf.firstChunk)
					if fl, ok := w.(http.Flusher); ok {
						fl.Flush()
					}
					<-r.Context().Done()
				}))
				defer srv.Close()

				p, err := NewProvider(cfgFor(srv.URL, pf.typ))
				if err != nil {
					t.Fatal(err)
				}
				evs := collect(mustChat(t, p, chatReq()))
				if got := textDeltas(evs); got != pf.wantText {
					t.Fatalf("%s: want initial text %q before idle timeout, got %q", pf.name, pf.wantText, got)
				}
				var gotErr string
				for _, ev := range evs {
					if ev.Type == "error" {
						gotErr = ev.Message
					}
				}
				if !strings.Contains(gotErr, "stream stalled with no data") {
					t.Fatalf("%s: want idle timeout error, got %q (events=%+v)", pf.name, gotErr, evs)
				}
			})
		}
	})
}

func TestSortToolDefsDeterministicAndTransportTuning(t *testing.T) {
	unsorted := []ToolDef{
		{Name: "write", Description: "w", Parameters: map[string]any{"type": "object"}},
		{Name: "bash", Description: "b", Parameters: map[string]any{"type": "object"}},
		{Name: "read", Description: "r", Parameters: map[string]any{"type": "object"}},
		{Name: "edit", Description: "e", Parameters: map[string]any{"type": "object"}},
	}
	wantOrder := []string{"bash", "edit", "read", "write"}

	// Anthropic
	ap := newAnthropicProvider(ProviderConfig{Name: "anthropic"})
	ab, err := ap.buildBody(ChatRequest{Model: "claude-sonnet-5-5", Tools: unsorted}, nil, 4096, false)
	if err != nil {
		t.Fatalf("anthropic buildBody: %v", err)
	}
	var aObj map[string]any
	if err := json.Unmarshal(ab, &aObj); err != nil {
		t.Fatal(err)
	}
	aTools := aObj["tools"].([]any)
	for i, want := range wantOrder {
		if got := aTools[i].(map[string]any)["name"]; got != want {
			t.Fatalf("anthropic tool[%d] = %v, want %s", i, got, want)
		}
	}

	// OpenAI Chat
	op := newOpenAIProvider(ProviderConfig{Name: "openai"})
	ob, err := op.buildBody(ChatRequest{Model: "gpt-5", Tools: unsorted}, nil, 4096)
	if err != nil {
		t.Fatalf("openai buildBody: %v", err)
	}
	var oObj map[string]any
	if err := json.Unmarshal(ob, &oObj); err != nil {
		t.Fatal(err)
	}
	oTools := oObj["tools"].([]any)
	for i, want := range wantOrder {
		if got := oTools[i].(map[string]any)["function"].(map[string]any)["name"]; got != want {
			t.Fatalf("openai tool[%d] = %v, want %s", i, got, want)
		}
	}

	// Shared HTTP transport tuning
	tr, ok := sharedHTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", sharedHTTPClient.Transport)
	}
	if !tr.ForceAttemptHTTP2 || tr.MaxIdleConnsPerHost < 16 || tr.MaxIdleConns < 64 {
		t.Fatalf("shared transport not tuned: h2=%v maxIdle=%d maxIdlePerHost=%d",
			tr.ForceAttemptHTTP2, tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}
}

func TestDoWithRetryMaxTotalRetryWaitBudget(t *testing.T) {
	t.Run("retry_after_exceeding_total_budget_fails_fast", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Retry-After", "55")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"slow down 55s"}`))
		}))
		defer srv.Close()

		bp := &baseProvider{}
		var retries int
		resp, err := bp.doWithRetry(context.Background(), srv.Client(), srv.URL, nil, []byte(`{}`), func(RetryInfo) {
			retries++
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if attempts.Load() != 1 || retries != 0 {
			t.Fatalf("expected 1 attempt and 0 retries, got attempts=%d retries=%d", attempts.Load(), retries)
		}
		if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(body), "slow down 55s") {
			t.Fatalf("expected preserved 429 response, got status=%d body=%q", resp.StatusCode, string(body))
		}
	})

	t.Run("backoff_clamped_to_remaining_total_budget", func(t *testing.T) {
		oldBase := retryBaseDelay
		oldMax := maxTotalRetryWait
		retryBaseDelay = 20 * time.Millisecond
		maxTotalRetryWait = 35 * time.Millisecond
		t.Cleanup(func() {
			retryBaseDelay = oldBase
			maxTotalRetryWait = oldMax
		})

		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limit"}`))
		}))
		defer srv.Close()

		bp := &baseProvider{}
		var waits []time.Duration
		resp, err := bp.doWithRetry(context.Background(), srv.Client(), srv.URL, nil, []byte(`{}`), func(info RetryInfo) {
			waits = append(waits, info.Wait)
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		defer resp.Body.Close()
		if len(waits) == 0 {
			t.Fatal("expected at least one retry before budget exhaustion")
		}
		var sum time.Duration
		for _, w := range waits {
			sum += w
		}
		if sum > maxTotalRetryWait {
			t.Fatalf("total retry wait %v exceeded maxTotalRetryWait %v (waits=%v)", sum, maxTotalRetryWait, waits)
		}
		if attempts.Load() >= int32(maxRetryAttempts) {
			t.Fatalf("expected budget exhaustion before maxRetryAttempts=%d, got attempts=%d", maxRetryAttempts, attempts.Load())
		}
	})
}

func TestParseOverflowTokens(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		wantN  int
		wantOK bool
	}{
		{
			name:   "openai_you_requested",
			body:   "This model's maximum context length is 128000 tokens. However, you requested 129500 tokens",
			wantN:  129500,
			wantOK: true,
		},
		{
			name:   "openai_resulted_in",
			body:   "This model's maximum context length is 128000 tokens. However, your messages resulted in 125000 tokens",
			wantN:  125000,
			wantOK: true,
		},
		{
			name:   "limit_only_returns_false",
			body:   "This model's maximum context length is 128000 tokens",
			wantN:  0,
			wantOK: false,
		},
		{
			name:   "json_prompt_tokens",
			body:   `{"error":{"message":"overflow","prompt_tokens": 50000}}`,
			wantN:  50000,
			wantOK: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotN, gotOK := parseOverflowTokens(tc.body)
			if gotN != tc.wantN || gotOK != tc.wantOK {
				t.Fatalf("parseOverflowTokens(%q) = (%d, %v), want (%d, %v)", tc.body, gotN, gotOK, tc.wantN, tc.wantOK)
			}
		})
	}
}

func TestExecuteChatLoopOnHTTPErrorRetryCap(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"unsupported feature"}`))
	}))
	defer srv.Close()

	var hookCalls atomic.Int32
	bp := &baseProvider{}
	ch := make(chan schema.AiEvent, 8)
	tr := chatTransport{
		Name:     "test-cap",
		Endpoint: srv.URL,
		BuildBody: func([]schema.Message, int) ([]byte, error) {
			return []byte(`{}`), nil
		},
		OnHTTPError: func(status int, body string) bool {
			hookCalls.Add(1)
			return true
		},
	}

	bp.executeChatLoop(context.Background(), ChatRequest{}, nil, schema.ModelPrice{}, 4096, tr, ch)
	close(ch)

	if hookCalls.Load() != 2 {
		t.Fatalf("expected OnHTTPError invoked 2 times (maxHTTPErrorRetries), got %d", hookCalls.Load())
	}
	if requests.Load() != 3 {
		t.Fatalf("expected 3 total HTTP requests (1 initial + 2 retries), got %d", requests.Load())
	}
	var gotErr *schema.AiEvent
	for ev := range ch {
		if ev.Type == "error" {
			e := ev
			gotErr = &e
		}
	}
	if gotErr == nil || gotErr.Status != http.StatusBadRequest {
		t.Fatalf("expected 400 AiError after OnHTTPError retry cap, got %+v", gotErr)
	}
}

func TestDoWithRetryTransientVsRateLimitBackoff(t *testing.T) {
	oldBase := retryBaseDelay
	oldTransient := transientRetryBaseDelay
	retryBaseDelay = 40 * time.Millisecond
	transientRetryBaseDelay = 10 * time.Millisecond
	t.Cleanup(func() {
		retryBaseDelay = oldBase
		transientRetryBaseDelay = oldTransient
	})

	cases := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		networkCut bool
		minWait    time.Duration
		maxWait    time.Duration
	}{
		{
			name:    "503_uses_transient_backoff",
			status:  http.StatusServiceUnavailable,
			body:    `{"error":{"message":"service temporarily unavailable"}}`,
			minWait: 10 * time.Millisecond,
			maxWait: 20 * time.Millisecond,
		},
		{
			name:       "network_err_uses_transient_backoff",
			networkCut: true,
			minWait:    10 * time.Millisecond,
			maxWait:    20 * time.Millisecond,
		},
		{
			name:    "429_uses_rate_limit_backoff",
			status:  http.StatusTooManyRequests,
			body:    `{"error":{"message":"too many requests"}}`,
			minWait: 40 * time.Millisecond,
			maxWait: 60 * time.Millisecond,
		},
		{
			name:    "529_uses_rate_limit_backoff",
			status:  529,
			body:    `{"error":{"message":"overloaded"}}`,
			minWait: 40 * time.Millisecond,
			maxWait: 60 * time.Millisecond,
		},
		{
			name:    "503_with_rate_limit_body_uses_rate_limit_backoff",
			status:  http.StatusServiceUnavailable,
			body:    `{"error":{"message":"rate limit exceeded"}}`,
			minWait: 40 * time.Millisecond,
			maxWait: 60 * time.Millisecond,
		},
		{
			name:       "retry_after_overrides_transient_backoff",
			status:     http.StatusServiceUnavailable,
			body:       `{"error":{"message":"backend restarting"}}`,
			retryAfter: "0.06",
			minWait:    60 * time.Millisecond,
			maxWait:    60 * time.Millisecond,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					if tc.networkCut {
						if hj, ok := w.(http.Hijacker); ok {
							conn, _, err := hj.Hijack()
							if err == nil {
								_ = conn.Close()
								return
							}
						}
					}
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer srv.Close()

			bp := &baseProvider{}
			var gotWait time.Duration
			var retries int
			resp, err := bp.doWithRetry(context.Background(), srv.Client(), srv.URL, nil, []byte(`{}`), func(info RetryInfo) {
				retries++
				gotWait = info.Wait
			})
			if err != nil {
				t.Fatalf("doWithRetry: %v", err)
			}
			resp.Body.Close()
			if retries != 1 {
				t.Fatalf("retries = %d, want 1", retries)
			}
			if gotWait < tc.minWait || gotWait > tc.maxWait {
				t.Fatalf("wait = %v, want in [%v, %v]", gotWait, tc.minWait, tc.maxWait)
			}
		})
	}
}
