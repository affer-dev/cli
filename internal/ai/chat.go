package ai

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
)

const (
	defaultMaxTokens   = 4096
	minMaxTokens       = 1024
	maxRetryAttempts   = 5
	maxOverflowAdapt   = 3
	costTailGuard      = 1000
	replayCapChars     = 12000
	replayHeadShare    = 0.65
	retryCapDelay      = 60 * time.Second
	maxStreamEventSize = 64
)

// Tunable delays/timeouts; tests lower these for fast deterministic execution.
var (
	retryBaseDelay          = 2000 * time.Millisecond
	transientRetryBaseDelay = 500 * time.Millisecond
	maxTotalRetryWait       = 45 * time.Second
	streamFirstEventTimeout = 45 * time.Second
	streamIdleTimeout       = 60 * time.Second
	streamWaitNoticeAfter   = 4 * time.Second
)

var sharedHTTPClient = func() *http.Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       120 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		TLSClientConfig:       &tls.Config{ClientSessionCache: tls.NewLRUClientSessionCache(64)},
		ResponseHeaderTimeout: 60 * time.Second,
	}
	return &http.Client{Transport: tr}
}()

// Share the connection pool across requests and provider instances.
var newHTTPClient = func() *http.Client { return sharedHTTPClient }

func (b *baseProvider) hasAuthHeader() bool {
	for k, v := range b.cfg.Headers {
		if strings.TrimSpace(v) == "" {
			continue
		}
		switch strings.ToLower(k) {
		case "authorization", "x-api-key", "x-goog-api-key":
			return true
		}
	}
	return false
}

// precheck enforces fail-fast for missing API keys and clamps max_tokens to
// the model context window. It returns the effective max_tokens or an error
// event.
func (b *baseProvider) precheck(req ChatRequest, price schema.ModelPrice) (int, *schema.AiEvent) {
	if !b.cfg.NoAuth && b.cfg.APIKey == "" && !b.hasAuthHeader() {
		u, err := url.Parse(b.cfg.BaseURL)
		host := ""
		if err == nil {
			host = u.Hostname()
		}
		if !paths.IsLocalHost(host) {
			ev := schema.AiEvent{
				Type: "error",
				Message: fmt.Sprintf("ai: provider %q has no API key; set %s",
					b.cfg.Name, b.envKey()),
				Status: http.StatusUnauthorized,
			}
			return 0, &ev
		}
	}

	maxTok, ev := fitMaxTokens(req, price)
	if ev != nil {
		return 0, ev
	}
	return maxTok, nil
}

// fitMaxTokens picks the output budget for a request. Inputs estimated to leave
// less than costTailGuard (1000) tokens of headroom produce a 413 error event:
// the caller must compact instead of asking the provider a doomed question.
// The clamp leaves headroom for prompt growth between rounds.
func fitMaxTokens(req ChatRequest, price schema.ModelPrice) (int, *schema.AiEvent) {
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = price.DefaultMaxTokens
	}
	if maxTok <= 0 {
		maxTok = defaultMaxTokens
	}

	if price.ContextWindow > 0 {
		est := estimateInputTokens(req)
		if est+costTailGuard >= price.ContextWindow {
			ev := schema.AiEvent{
				Type:    "error",
				Message: fmt.Sprintf("ai: input of ~%d tokens exceeds model context window of %d", est, price.ContextWindow),
				Status:  http.StatusRequestEntityTooLarge,
			}
			return 0, &ev
		}
		clamped := price.ContextWindow - est - costTailGuard
		if clamped < minMaxTokens {
			clamped = minMaxTokens
		}
		if maxTok > clamped {
			maxTok = clamped
		}
	}
	if maxTok < minMaxTokens {
		maxTok = minMaxTokens
	}
	return maxTok, nil
}

// estimateInputTokens is a coarse character-based estimate computed without
// marshaling tool arguments or tool schemas into temporary JSON buffers.
func estimateInputTokens(req ChatRequest) int {
	n := len(req.System)
	for i := range req.Messages {
		m := &req.Messages[i]
		for j := range m.Parts {
			p := &m.Parts[j]
			switch p.Type {
			case schema.PartFinish:
				continue
			case schema.PartReasoning:
				if anthropicSig(p.ExtraContent) == "" && googleSig(p.ExtraContent) == "" {
					continue
				}
			}
			n += len(p.Text) + len(p.InvalidArgs)
			if p.Type == schema.PartToolResult {
				if len(p.Output) > replayCapChars {
					n += replayCapChars
				} else {
					n += len(p.Output)
				}
			} else {
				n += len(p.Output)
			}
			if p.Args != nil {
				n += estimateJSONBytes(p.Args)
			}
			if p.Path != "" {
				n += 512
			}
		}
	}
	for i := range req.Tools {
		t := &req.Tools[i]
		n += len(t.Name) + len(t.Description)
		if t.Parameters != nil {
			n += estimateJSONBytes(t.Parameters)
		}
	}
	return n/4 + len(req.Messages)*8
}

// estimateJSONBytes estimates the JSON-encoded byte length of common Go JSON
// values (maps, slices, strings, numbers, bools, nil) in-place with zero
// heap allocations, falling back to json.Marshal only for uncommon types.
func estimateJSONBytes(v any) int {
	switch x := v.(type) {
	case nil:
		return 4 // null
	case string:
		return len(x) + 2
	case bool:
		if x {
			return 4
		}
		return 5
	case int, int64, int32, uint, uint64, uint32, float64, float32:
		return 8
	case json.Number:
		return len(x)
	case json.RawMessage:
		return len(x)
	case map[string]any:
		if len(x) == 0 {
			return 2
		}
		total := 2 // {}
		for k, val := range x {
			total += len(k) + 4 + estimateJSONBytes(val) // "k":val,
		}
		return total
	case map[string]string:
		if len(x) == 0 {
			return 2
		}
		total := 2
		for k, val := range x {
			total += len(k) + len(val) + 6
		}
		return total
	case []any:
		if len(x) == 0 {
			return 2
		}
		total := 2 // []
		for _, item := range x {
			total += estimateJSONBytes(item) + 1
		}
		return total
	case []string:
		if len(x) == 0 {
			return 2
		}
		total := 2
		for _, item := range x {
			total += len(item) + 3
		}
		return total
	default:
		if b, err := json.Marshal(v); err == nil {
			return len(b)
		}
		return 0
	}
}

// capReplay bounds a tool_result output for wire replay only (head+tail with
// an explicit omission marker) while preserving valid UTF-8 boundaries.
func capReplay(s string) string {
	if len(s) <= replayCapChars {
		return s
	}
	headBudget := int(float64(replayCapChars) * replayHeadShare)
	headStr := validUTF8Prefix(s, headBudget)
	tailBudget := replayCapChars - len(headStr) - len("[... omitted 9999999 chars ...]")
	if tailBudget < 0 {
		tailBudget = 0
	}
	tailStr := validUTF8Suffix(s[len(headStr):], tailBudget)
	omitted := len(s) - len(headStr) - len(tailStr)
	marker := fmt.Sprintf("[... omitted %d chars ...]", omitted)
	if len(headStr)+len(marker)+len(tailStr) > replayCapChars {
		avail := replayCapChars - len(headStr) - len(marker)
		if avail < 0 {
			avail = 0
		}
		tailStr = validUTF8Suffix(s[len(headStr):], avail)
		omitted = len(s) - len(headStr) - len(tailStr)
		marker = fmt.Sprintf("[... omitted %d chars ...]", omitted)
	}
	return headStr + marker + tailStr
}

func validUTF8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if maxBytes >= len(s) {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func validUTF8Suffix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if maxBytes >= len(s) {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// sendEvent delivers ev unless the context is done.
func sendEvent(ctx context.Context, ch chan schema.AiEvent, ev schema.AiEvent) bool {
	if ctx == nil {
		ch <- ev
		return true
	}
	select {
	case <-ctx.Done():
		return false
	case ch <- ev:
		return true
	}
}

func emitError(ctx context.Context, ch chan schema.AiEvent, status int, msg string) {
	sendEvent(ctx, ch, schema.AiEvent{Type: "error", Status: status, Message: msg})
}

func emitEnd(ctx context.Context, ch chan schema.AiEvent, stop schema.StopReason) {
	sendEvent(ctx, ch, schema.AiEvent{Type: "end", StopReason: stop})
}

// ---- retry / backoff ----

var retryableStatuses = map[int]bool{
	http.StatusTooManyRequests:     true, // 429
	529:                            true, // anthropic overloaded
	http.StatusInternalServerError: true,
	http.StatusBadGateway:          true,
	http.StatusServiceUnavailable:  true,
	http.StatusGatewayTimeout:      true,
}

var rateLimitMarkers = []string{
	"rate limit", "rate_limit", "ratelimit", "too many requests",
	"quota exceeded", "quota_exceeded", "overloaded",
}

var nonRetryableQuotaMarkers = []string{
	"insufficient_quota",
	"billing_hard_limit",
	"credit balance is too low",
	"out of credits",
	"account deactivated",
	"requestsperday",
	"perdayperproject",
	"per day limit exceeded",
	"daily limit",
	"monthly limit",
	"limit: 0",
	`"quotavalue":"0"`,
	`"quotavalue": "0"`,
	`"limit":0`,
	`"limit": 0`,
}

var retryDelayJSONPattern = regexp.MustCompile(`(?i)"retryDelay"\s*:\s*"([^"]+)"`)
var retryAfterTextPattern = regexp.MustCompile(`(?i)(?:please\s+)?retry\s+in\s+([0-9]+(?:\.[0-9]+)?(?:ms|s|m|h)+(?:[0-9]+(?:\.[0-9]+)?(?:ms|s|m|h)+)*)`)

func isRateLimitBody(body string) bool {
	lb := strings.ToLower(body)
	for _, m := range rateLimitMarkers {
		if strings.Contains(lb, m) {
			return true
		}
	}
	return false
}

// isNonRetryableQuotaBody reports whether an error body describes exhausted
// daily/account/zero-limit quota where immediate retries cannot succeed.
func isNonRetryableQuotaBody(body string) bool {
	lb := strings.ToLower(body)
	for _, m := range nonRetryableQuotaMarkers {
		if strings.Contains(lb, m) {
			return true
		}
	}
	return false
}

// parseServerRetryDelay extracts a server-requested delay from the Retry-After
// header or JSON/text body (such as Google RPC RetryInfo "retryDelay":"53678s").
func parseServerRetryDelay(headerVal, body string) time.Duration {
	best := parseRetryAfter(headerVal)
	if m := retryDelayJSONPattern.FindStringSubmatch(body); len(m) == 2 {
		if d, err := time.ParseDuration(strings.TrimSpace(m[1])); err == nil && d > best {
			best = d
		}
	}
	if m := retryAfterTextPattern.FindStringSubmatch(body); len(m) == 2 {
		if d, err := time.ParseDuration(strings.TrimSpace(m[1])); err == nil && d > best {
			best = d
		}
	}
	return best
}

func summarizeRetryReason(status int, statusText, body string) string {
	lb := strings.ToLower(body)
	switch {
	case status == http.StatusTooManyRequests || isRateLimitBody(body):
		if status > 0 {
			return fmt.Sprintf("HTTP %d rate limit", status)
		}
		return "rate limit"
	case status == 529 || (status == http.StatusServiceUnavailable && strings.Contains(lb, "high demand")):
		return fmt.Sprintf("HTTP %d high demand", status)
	case status >= 500:
		return strings.TrimSpace(statusText)
	default:
		return "network error"
	}
}

func isRetryableNetErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	s := strings.ToLower(err.Error())
	for _, m := range []string{"connection reset", "connection refused", "broken pipe",
		"unexpected eof", "timeout", "temporary failure", "no such host", "i/o timeout"} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func effectiveTransientRetryBase() time.Duration {
	base := transientRetryBaseDelay
	if retryBaseDelay > 0 && retryBaseDelay < base {
		base = retryBaseDelay
	}
	return base
}

func backoffDelay(attempt int, retryAfter time.Duration) time.Duration {
	return backoffDelayWithBase(attempt, retryAfter, retryBaseDelay)
}

func backoffDelayWithBase(attempt int, retryAfter, base time.Duration) time.Duration {
	if retryAfter > 0 {
		if retryAfter > retryCapDelay {
			return retryCapDelay
		}
		return retryAfter
	}
	d := base
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= retryCapDelay {
			d = retryCapDelay
			break
		}
	}
	// jitter up to 20%
	if d > 0 {
		j := time.Duration(rand.Int63n(int64(d)/5 + 1))
		d += j
	}
	if d > retryCapDelay {
		d = retryCapDelay
	}
	return d
}

func parseRetryAfter(h string) time.Duration {
	if h == "" {
		return 0
	}
	h = strings.TrimSpace(h)
	if secs, err := strconv.ParseFloat(h, 64); err == nil {
		if math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 {
			return 0
		}
		const maxSecs = float64(math.MaxInt64 / int64(time.Second))
		if secs >= maxSecs {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(secs * float64(time.Second))
	}
	if t, err := http.ParseTime(h); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d
		}
	}
	return 0
}

// doWithRetry issues one HTTP request with retry/backoff on transient 429/529/5xx,
// rate-limit bodies and transient network errors. Non-retryable quota exhaustion
// and multi-minute retry delays fail fast with the HTTP response preserved.
func (b *baseProvider) doWithRetry(ctx context.Context, client *http.Client, endpoint string, headers map[string]string, body []byte, onRetry func(RetryInfo)) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var lastErr error
	var totalWait time.Duration
	for attempt := 1; attempt <= maxRetryAttempts; attempt++ {
		var wait time.Duration
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		reqStart := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			remaining := maxTotalRetryWait - totalWait
			if attempt == maxRetryAttempts || !isRetryableNetErr(err) || time.Since(reqStart) >= 45*time.Second || remaining <= 0 {
				return nil, err
			}
			wait = backoffDelayWithBase(attempt, 0, effectiveTransientRetryBase())
			if wait > remaining {
				wait = remaining
			}
			if onRetry != nil {
				onRetry(RetryInfo{
					Attempt:     attempt,
					MaxAttempts: maxRetryAttempts,
					Wait:        wait,
					Reason:      summarizeRetryReason(0, "", err.Error()),
				})
			}
		} else {
			retry := retryableStatuses[resp.StatusCode]
			checkBody := retry || resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity
			if !checkBody {
				return resp, nil
			}
			rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			bodyText := string(rb)
			if !retry {
				retry = isRateLimitBody(bodyText)
			}
			serverDelay := parseServerRetryDelay(resp.Header.Get("Retry-After"), bodyText)
			remaining := maxTotalRetryWait - totalWait
			if !retry || isNonRetryableQuotaBody(bodyText) || serverDelay > retryCapDelay || serverDelay > remaining || attempt == maxRetryAttempts || remaining <= 0 {
				resp.Body = io.NopCloser(bytes.NewReader(rb))
				return resp, nil
			}
			base := effectiveTransientRetryBase()
			if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == 529 || isRateLimitBody(bodyText) {
				base = retryBaseDelay
			}
			wait = backoffDelayWithBase(attempt, serverDelay, base)
			if serverDelay == 0 && wait > remaining {
				wait = remaining
			}
			if onRetry != nil {
				onRetry(RetryInfo{
					Attempt:     attempt,
					MaxAttempts: maxRetryAttempts,
					StatusCode:  resp.StatusCode,
					Wait:        wait,
					Reason:      summarizeRetryReason(resp.StatusCode, resp.Status, bodyText),
				})
			}
		}
		totalWait += wait
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("ai: retries exhausted")
	}
	return nil, lastErr
}

// ---- context overflow ----

var overflowMarkers = []string{
	"context length", "context_length_exceeded", "context window",
	"context window exceeded", "prompt is too long", "maximum context",
	"input is too long", "too many tokens", "exceeds the model",
	"reduce the length", "token limit", "exceeds model context",
}

func isOverflowBody(body string) bool {
	lb := strings.ToLower(body)
	for _, m := range overflowMarkers {
		if strings.Contains(lb, m) {
			return true
		}
	}
	return false
}

// IsContextOverflow reports whether a provider error message means the request
// did not fit the model context window, whichever status the adapter attached.
// The agent uses it to compact and retry instead of surfacing a dead turn.
func IsContextOverflow(errMsg string) bool { return isOverflowBody(errMsg) }

var turnLimitMarkers = []string{
	"session_turn_limit_exceeded",
	"turn_limit_exceeded",
}

var turnLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)reached\s+\d+\s+model\s+turns`),
	regexp.MustCompile(`已回复\s*\d+\s*轮.*上限`),
}

// IsSessionTurnLimit reports whether a provider error indicates the upstream
// conversation hit a per-session model-turn limit (for example OpenAI/Codex
// gateway limits tracked via prompt_cache_key).
func IsSessionTurnLimit(errMsg string) bool {
	if errMsg == "" {
		return false
	}
	lb := strings.ToLower(errMsg)
	for _, m := range turnLimitMarkers {
		if strings.Contains(lb, m) {
			return true
		}
	}
	for _, re := range turnLimitPatterns {
		if re.MatchString(errMsg) {
			return true
		}
	}
	return false
}

var overflowTokenPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(?:prompt|input)[^0-9]{0,40}?(\d{3,9})\s*tokens`),
	regexp.MustCompile(`(?i)(\d{3,9})\s*(?:input\s+|prompt\s+)?tokens[^0-9]{0,20}(?:exceed|too many|maximum)`),
	regexp.MustCompile(`(?i)"prompt_tokens"\s*:\s*(\d{1,9})`),
	regexp.MustCompile(`(?i)"input_tokens"\s*:\s*(\d{1,9})`),
	regexp.MustCompile(`(?i)(?:you\s+requested|resulted\s+in)\s+(\d{3,9})\s*tokens`),
}

var maxTokensParamMarkers = []string{
	"max_tokens", "max_completion_tokens", "max_output_tokens", "maxoutputtokens", "max tokens",
}

var maxTokensLimitMarkers = []string{
	"exceed", "maximum", "at most", "less than", "must be", "too large", "too high",
	"limit", "range", "between", "out of bounds", "cannot be greater", "greater than",
	"supported", "allowed", "<=", "≤", " > ", "[1,",
}

// isMaxTokensLimitBody reports whether a 400/422 error body rejects the
// requested output token ceiling (max_tokens / max_completion_tokens /
// max_output_tokens) rather than prompt length.
func isMaxTokensLimitBody(body string) bool {
	lb := strings.ToLower(body)
	hasParam := false
	for _, p := range maxTokensParamMarkers {
		if strings.Contains(lb, p) {
			hasParam = true
			break
		}
	}
	if !hasParam {
		return false
	}
	for _, m := range maxTokensLimitMarkers {
		if strings.Contains(lb, m) {
			return true
		}
	}
	return false
}

var maxTokensCapPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(?:<=|≤|at\s+most|maximum(?:\s+(?:value|allowed|supported|limit))?(?:\s+(?:is|of))?|less\s+than\s+or\s+equal\s+to|up\s+to|cap(?:ped)?\s+at)\s*[:=]?\s*(\d{3,7})`),
	regexp.MustCompile(`(?i)\[\s*\d+\s*,\s*(\d{3,7})\s*\]`),
	regexp.MustCompile(`(?i)\b\d{3,7}\s*>\s*(\d{3,7})\b`),
	regexp.MustCompile(`(?i)(?:max_tokens|max_completion_tokens|max_output_tokens|maxOutputTokens)[^0-9\n]{0,60}?(?:is|of|exceeds?|limit|maximum|range|between\s+\d+\s+and)\s*[:=]?\s*(\d{3,7})`),
}

// parseMaxTokensCap extracts an explicit upper bound for max_tokens from a
// provider 400/422 error body when it is within [minMaxTokens, cur).
func parseMaxTokensCap(body string, cur int) (int, bool) {
	for _, re := range maxTokensCapPatterns {
		if m := re.FindStringSubmatch(body); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n >= minMaxTokens && n < cur {
				return n, true
			}
		}
	}
	return 0, false
}

// parseOverflowTokens extracts the reported input/prompt token count from an
// overflow error body.
func parseOverflowTokens(body string) (int, bool) {
	for _, re := range overflowTokenPatterns {
		if m := re.FindStringSubmatch(body); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				return n, true
			}
		}
	}
	return 0, false
}

// adaptMaxTokens shrinks max_tokens after a context-overflow error. Returns false
// when already at the floor and no further reduction is possible.
func (b *baseProvider) adaptMaxTokens(cur, reportedInput int, price schema.ModelPrice) (int, bool) {
	if cur <= minMaxTokens {
		return cur, false
	}
	next := cur / 2
	if reportedInput > 0 && price.ContextWindow > 0 {
		next = price.ContextWindow - reportedInput - costTailGuard
	}
	if next >= cur {
		next = cur / 2
	}
	if next < minMaxTokens {
		next = minMaxTokens
	}
	if next == cur {
		next = cur - 256
		if next < minMaxTokens {
			next = minMaxTokens
		}
	}
	return next, next < cur
}

// readJSONBody reads a bounded body and closes it.
func readJSONBody(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 1<<20))
	return string(b)
}

// jsonArgs renders an args value for wire use.
func jsonArgs(args any, invalid string) any {
	if args != nil {
		return args
	}
	// Note: json.RawMessage{} (empty) is rejected by Go's json v2 marshaler
	// ("unexpected end of JSON input"); invalid args degrade to {} on wire.
	_ = invalid
	return map[string]any{}
}

// argsRaw renders tool args as a JSON string (openai wire format).
func argsRaw(args any, invalid string) string {
	if invalid != "" {
		return invalid
	}
	if args == nil {
		return "{}"
	}
	b, err := json.Marshal(args)
	if err != nil {
		return "{}"
	}
	return string(b)
}
