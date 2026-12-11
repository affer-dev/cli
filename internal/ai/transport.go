package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

const maxPreFirstEventRetries = 2

var streamRetryBaseDelay = 250 * time.Millisecond

// streamDecoder consumes individual SSE data payloads for one provider stream
// and emits normalized schema.AiEvent values.
type streamDecoder interface {
	// HandlePayload processes one non-empty SSE data payload. Returning false
	// stops reading the stream early (e.g., on [DONE], a terminal response
	// event, or an in-stream error).
	HandlePayload(payload string) bool
	// Finish runs once after the SSE stream closes without a transport or read
	// error (either at EOF or after HandlePayload returned false).
	Finish()
}

// chatTransport describes the provider-specific wire adapter plugged into the
// shared HTTP/retry/overflow/SSE transport loop in baseProvider.runChat.
type chatTransport struct {
	// Name is the short provider identifier used in error prefixes
	// ("ai: <Name>: ...").
	Name string
	// Endpoint is the full HTTP POST URL for the request.
	Endpoint string
	// Headers are the HTTP request headers (including auth and accept).
	Headers map[string]string
	// BuildBody encodes normalized messages and the effective max_tokens into
	// the provider wire JSON. It is called on the initial attempt and again
	// after any overflow or provider-specific compatibility retry.
	BuildBody func(msgs []schema.Message, maxTokens int) ([]byte, error)
	// NewDecoder constructs a fresh SSE delta decoder for a 200 OK stream.
	NewDecoder func(ctx context.Context, price schema.ModelPrice, ch chan schema.AiEvent) streamDecoder
	// OnHTTPError is an optional provider-specific override invoked on non-200
	// responses before shared overflow adaptation and error emission. Returning
	// true requests an immediate retry (re-invoking BuildBody without consuming
	// an overflow adaptation attempt), e.g., Gemini's legacy thinking-budget
	// compatibility retry.
	OnHTTPError func(status int, body string) bool
}

// mergeHeaders constructs the base SSE request headers, applies provider
// defaults/auth headers, and overlays any user-configured ProviderConfig.Headers.
func (b *baseProvider) mergeHeaders(defaults map[string]string) map[string]string {
	h := map[string]string{"accept": "text/event-stream"}
	for k, v := range defaults {
		h[k] = v
	}
	for k, v := range b.cfg.Headers {
		h[k] = v
	}
	return h
}

// runChat executes a streaming chat request through the shared transport:
// model price lookup, fail-fast precheck & max_tokens clamping, message
// normalization, HTTP retry/backoff with OnRetry, optional provider HTTP error
// override, context-overflow adaptation with 413 normalization, and bounded-
// timeout SSE decoding.
func (b *baseProvider) runChat(ctx context.Context, req ChatRequest, tr chatTransport) (chan schema.AiEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	price, priced := b.cfg.Models[req.Model]
	if !priced {
		price.PricingUnknown = true
	}

	maxTok, errEv := b.precheck(req, price)
	ch := make(chan schema.AiEvent, maxStreamEventSize)
	if errEv != nil {
		ch <- *errEv
		close(ch)
		return ch, nil
	}

	req.Tools = sortToolDefs(req.Tools)
	msgs := normalizeMessages(req.Messages)

	go func() {
		defer close(ch)
		b.executeChatLoop(ctx, req, msgs, price, maxTok, tr, ch)
	}()
	return ch, nil
}

func (b *baseProvider) executeChatLoop(
	ctx context.Context,
	req ChatRequest,
	msgs []schema.Message,
	price schema.ModelPrice,
	maxTok int,
	tr chatTransport,
	ch chan schema.AiEvent,
) {
	const (
		maxHTTPErrorRetries = 2
		maxTokensCapAdapt   = 4
	)
	if learned := b.learnedMaxTokensFor(req.Model); learned > 0 && maxTok > learned {
		maxTok = learned
	}
	client := newHTTPClient()
	streamRetries := 0
	httpErrRetries := 0
	maxCapAdapts := 0
	for adapt := 0; adapt <= maxOverflowAdapt; adapt++ {
		body, err := tr.BuildBody(msgs, maxTok)
		if err != nil {
			emitError(ctx, ch, http.StatusInternalServerError, "ai: "+tr.Name+": build request: "+err.Error())
			return
		}
		resp, err := b.doWithRetry(ctx, client, tr.Endpoint, tr.Headers, body, req.OnRetry)
		if err != nil {
			emitError(ctx, ch, 0, "ai: "+tr.Name+": "+err.Error())
			return
		}
		if resp.StatusCode != http.StatusOK {
			text := readJSONBody(resp.Body)
			resp.Body.Close()
			if tr.OnHTTPError != nil && httpErrRetries < maxHTTPErrorRetries && tr.OnHTTPError(resp.StatusCode, text) {
				httpErrRetries++
				adapt--
				continue
			}
			status := resp.StatusCode
			if isOverflowStatus(status) && isMaxTokensLimitBody(text) {
				if maxCapAdapts < maxTokensCapAdapt && maxTok > minMaxTokens {
					nextMax, ok := parseMaxTokensCap(text, maxTok)
					if !ok {
						nextMax = maxTok / 2
						if nextMax < minMaxTokens {
							nextMax = minMaxTokens
						}
					}
					if nextMax < maxTok {
						maxCapAdapts++
						maxTok = nextMax
						b.recordLearnedMaxTokens(req.Model, maxTok)
						adapt--
						continue
					}
				}
				if isOverflowBody(text) {
					status = http.StatusRequestEntityTooLarge
				}
			} else if isOverflowStatus(status) && isOverflowBody(text) {
				if adapt < maxOverflowAdapt {
					reported, _ := parseOverflowTokens(text)
					if nextMax, ok := b.adaptMaxTokens(maxTok, reported, price); ok {
						maxTok = nextMax
						continue
					}
				}
				// The prompt itself no longer fits, so shrinking the output
				// budget cannot help. Report 413 uniformly so the agent
				// compacts and retries.
				status = http.StatusRequestEntityTooLarge
			}
			emitError(ctx, ch, status, "ai: "+tr.Name+": "+resp.Status+": "+strings.TrimSpace(text))
			return
		}
		dec := tr.NewDecoder(ctx, price, ch)
		gotData, streamErr := readSSEStream(ctx, resp.Body, req.OnStatus, dec.HandlePayload)
		if streamErr == nil {
			// Drain any trailing newline/chunk terminator after [DONE] so Go's
			// http.Transport returns the TCP/TLS connection to the idle keep-alive pool.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		}
		_ = resp.Body.Close()
		if streamErr == nil {
			dec.Finish()
			return
		}
		if !gotData && streamRetries < maxPreFirstEventRetries && ctx.Err() == nil && isRetryableStreamErr(streamErr) {
			streamRetries++
			wait := streamRetryDelay(streamRetries)
			if req.OnRetry != nil {
				req.OnRetry(RetryInfo{
					Attempt:     streamRetries,
					MaxAttempts: maxPreFirstEventRetries + 1,
					Wait:        wait,
					Reason:      "stream interrupted before first event",
				})
			}
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				emitError(ctx, ch, 0, "ai: "+tr.Name+": "+ctx.Err().Error())
				return
			case <-t.C:
			}
			adapt--
			continue
		}
		emitError(ctx, ch, 0, "ai: "+tr.Name+": "+streamErr.Error())
		return
	}
}

func isOverflowStatus(status int) bool {
	return status == http.StatusBadRequest ||
		status == http.StatusUnprocessableEntity ||
		status == http.StatusRequestEntityTooLarge
}

func isRetryableStreamErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var ste *streamTimeoutError
	if errors.As(err, &ste) {
		return ste.firstEvent
	}
	return isRetryableNetErr(err)
}

func streamRetryDelay(attempt int) time.Duration {
	base := streamRetryBaseDelay
	if retryBaseDelay > 0 && retryBaseDelay < base {
		base = retryBaseDelay
	}
	d := base
	for i := 1; i < attempt; i++ {
		d *= 2
	}
	if d > 2*time.Second {
		d = 2 * time.Second
	}
	return d
}

func runSSEStream(
	ctx context.Context,
	body io.ReadCloser,
	providerName string,
	onStatus func(string),
	ch chan schema.AiEvent,
	dec streamDecoder,
) {
	defer body.Close()
	if _, err := readSSEStream(ctx, body, onStatus, dec.HandlePayload); err != nil {
		emitError(ctx, ch, 0, "ai: "+providerName+": "+err.Error())
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 4096))
	dec.Finish()
}

// sortToolDefs returns a deterministically name-sorted copy of tools when the
// input is not already sorted, keeping JSON tool-definition prefixes byte-
// identical across rounds for provider prompt caching.
func sortToolDefs(tools []ToolDef) []ToolDef {
	if len(tools) <= 1 {
		return tools
	}
	sorted := true
	for i := 1; i < len(tools); i++ {
		if tools[i-1].Name > tools[i].Name {
			sorted = false
			break
		}
	}
	if sorted {
		return tools
	}
	out := make([]ToolDef, len(tools))
	copy(out, tools)
	slices.SortFunc(out, func(a, b ToolDef) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out
}
