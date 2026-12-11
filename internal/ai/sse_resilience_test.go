package ai

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/schema"
)

func TestPreFirstEventStreamDropRetriesAndSucceeds(t *testing.T) {
	oldStreamRetry := streamRetryBaseDelay
	streamRetryBaseDelay = 10 * time.Millisecond
	t.Cleanup(func() { streamRetryBaseDelay = oldStreamRetry })

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			// Send 200 OK chunked headers, then hijack and close raw TCP before any data payload.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("ResponseWriter does not support Hijacker")
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			_ = rw.Flush()
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"recovered\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		Type:    "openai-compatible",
		Name:    "test-retry",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var retries []RetryInfo
	ch, err := p.Chat(context.Background(), ChatRequest{
		Model: "m-1",
		Messages: []schema.Message{{
			Role:  schema.RoleUser,
			Parts: []schema.Part{{Type: schema.PartText, Text: "hi"}},
		}},
		OnRetry: func(info RetryInfo) {
			mu.Lock()
			retries = append(retries, info)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotText string
	var gotErr string
	for ev := range ch {
		if ev.Type == "text_delta" {
			gotText += ev.Text
		}
		if ev.Type == "error" {
			gotErr = ev.Message
		}
	}
	if gotErr != "" {
		t.Fatalf("unexpected error after pre-first-event retry: %q", gotErr)
	}
	if gotText != "recovered" {
		t.Fatalf("gotText = %q, want %q", gotText, "recovered")
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	mu.Lock()
	retryCount := len(retries)
	mu.Unlock()
	if retryCount != 1 {
		t.Fatalf("OnRetry calls = %d, want 1", retryCount)
	}
}

func TestMidStreamDropDoesNotRetry(t *testing.T) {
	oldStreamRetry := streamRetryBaseDelay
	streamRetryBaseDelay = 10 * time.Millisecond
	t.Cleanup(func() { streamRetryBaseDelay = oldStreamRetry })

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("ResponseWriter does not support Hijacker")
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		chunk := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
		// Write one valid chunk, then close without terminating 0\r\n\r\n chunk.
		_, _ = rw.WriteString(fmt.Sprintf("%x\r\n%s\r\n", len(chunk), chunk))
		_ = rw.Flush()
		_ = conn.Close()
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		Type:    "openai-compatible",
		Name:    "test-no-retry",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	if err != nil {
		t.Fatal(err)
	}

	var retryCalls atomic.Int32
	ch, err := p.Chat(context.Background(), ChatRequest{
		Model: "m-1",
		Messages: []schema.Message{{
			Role:  schema.RoleUser,
			Parts: []schema.Part{{Type: schema.PartText, Text: "hi"}},
		}},
		OnRetry: func(RetryInfo) {
			retryCalls.Add(1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotText string
	var gotErr string
	for ev := range ch {
		if ev.Type == "text_delta" {
			gotText += ev.Text
		}
		if ev.Type == "error" {
			gotErr = ev.Message
		}
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1 (must not retry after emitting data)", attempts.Load())
	}
	if retryCalls.Load() != 0 {
		t.Fatalf("OnRetry calls = %d, want 0", retryCalls.Load())
	}
	if gotText != "partial" {
		t.Fatalf("gotText = %q, want %q", gotText, "partial")
	}
	if gotErr == "" {
		t.Fatalf("expected error event on mid-stream drop, got none")
	}
}

func TestSSECommentUTF8Truncation(t *testing.T) {
	cases := []string{
		": " + strings.Repeat("中", 30) + "\n\n",  // 3-byte runes (90 bytes)
		": " + strings.Repeat("🚀", 25) + "\n\n",  // 4-byte runes (100 bytes)
		": a" + strings.Repeat("é", 40) + "\n\n", // 2-byte runes with odd byte offset
	}
	for _, raw := range cases {
		sr := newSSEReader(strings.NewReader(raw))
		payload, cmt, err := sr.nextEvent()
		if err != nil {
			t.Fatalf("nextEvent(%q): %v", raw, err)
		}
		if payload != "" {
			t.Fatalf("expected empty payload for comment, got %q", payload)
		}
		if len(cmt) == 0 || len(cmt) > 64 {
			t.Fatalf("comment len = %d, want in (0, 64]", len(cmt))
		}
		if !utf8.ValidString(cmt) {
			t.Fatalf("truncated comment is invalid UTF-8: %x", []byte(cmt))
		}
	}
}

func TestParseRetryAfterAndBackoffClamp(t *testing.T) {
	if got := parseRetryAfter("5"); got != 5*time.Second {
		t.Errorf("parseRetryAfter(\"5\") = %v, want 5s", got)
	}

	future := time.Now().UTC().Add(10 * time.Second).Format(http.TimeFormat)
	if got := parseRetryAfter(future); got < 7*time.Second || got > 11*time.Second {
		t.Errorf("parseRetryAfter(future HTTP-date %q) = %v, want ~10s", future, got)
	}

	past := time.Now().UTC().Add(-30 * time.Second).Format(http.TimeFormat)
	if got := parseRetryAfter(past); got != 0 {
		t.Errorf("parseRetryAfter(past HTTP-date %q) = %v, want 0", past, got)
	}

	for _, bad := range []string{"", "-5", "0", "NaN", "+Inf", "not-a-date"} {
		if got := parseRetryAfter(bad); got != 0 {
			t.Errorf("parseRetryAfter(%q) = %v, want 0", bad, got)
		}
	}

	// Huge value must not overflow int64 to negative and must clamp to retryCapDelay in backoffDelay.
	huge := parseRetryAfter("999999999999999")
	if huge <= 0 {
		t.Fatalf("parseRetryAfter(huge) = %v, want > 0", huge)
	}
	if clamped := backoffDelay(1, huge); clamped != retryCapDelay {
		t.Errorf("backoffDelay(1, huge) = %v, want %v", clamped, retryCapDelay)
	}
}

func TestReadSSEStreamOnStatusSerialized(t *testing.T) {
	withShortStreamTimeouts(t, 2*time.Second, 2*time.Second, 10*time.Millisecond)

	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		for i := 0; i < 15; i++ {
			_, _ = pw.Write([]byte(": keepalive\n\n"))
			time.Sleep(2 * time.Millisecond)
		}
		_, _ = pw.Write([]byte("data: ok\n\n"))
	}()

	// Intentionally unsynchronized callback to catch concurrent onStatus calls under -race.
	var statuses []string
	count := 0
	var gotPayload string
	emitted, err := readSSEStream(context.Background(), pr, func(msg string) {
		count++
		statuses = append(statuses, msg)
	}, func(payload string) bool {
		gotPayload = payload
		return true
	})
	if err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	if !emitted || gotPayload != "ok" {
		t.Fatalf("emitted=%v payload=%q, want true/'ok'", emitted, gotPayload)
	}
	if count == 0 || len(statuses) != count {
		t.Fatalf("expected status callbacks, got count=%d len=%d", count, len(statuses))
	}
}

func TestSSEReaderStripsLeadingUTF8BOM(t *testing.T) {
	sr := newSSEReader(strings.NewReader("\xef\xbb\xbfdata: hello\n\ndata: second\n\n"))
	first, err := sr.Next()
	if err != nil {
		t.Fatalf("first Next(): %v", err)
	}
	if first != "hello" {
		t.Fatalf("first payload = %q, want %q", first, "hello")
	}
	second, err := sr.Next()
	if err != nil {
		t.Fatalf("second Next(): %v", err)
	}
	if second != "second" {
		t.Fatalf("second payload = %q, want %q", second, "second")
	}
}

func TestReadSSEStreamZeroTimeoutsDisableExpiration(t *testing.T) {
	t.Run("zero_first_event_timeout", func(t *testing.T) {
		withShortStreamTimeouts(t, 0, 200*time.Millisecond, 0)
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			time.Sleep(30 * time.Millisecond)
			_, _ = pw.Write([]byte("data: delayed-first\n\n"))
		}()

		var payloads []string
		emitted, err := readSSEStream(context.Background(), pr, nil, func(p string) bool {
			payloads = append(payloads, p)
			return true
		})
		if err != nil {
			t.Fatalf("unexpected error with firstTimeout=0: %v", err)
		}
		if !emitted || len(payloads) != 1 || payloads[0] != "delayed-first" {
			t.Fatalf("emitted=%v payloads=%q, want ['delayed-first']", emitted, payloads)
		}
	})

	t.Run("zero_idle_timeout", func(t *testing.T) {
		withShortStreamTimeouts(t, 200*time.Millisecond, 0, 0)
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			_, _ = pw.Write([]byte("data: first\n\n"))
			time.Sleep(30 * time.Millisecond)
			_, _ = pw.Write([]byte("data: delayed-second\n\n"))
		}()

		var payloads []string
		emitted, err := readSSEStream(context.Background(), pr, nil, func(p string) bool {
			payloads = append(payloads, p)
			return true
		})
		if err != nil {
			t.Fatalf("unexpected error with idleTimeout=0: %v", err)
		}
		if !emitted || len(payloads) != 2 || payloads[1] != "delayed-second" {
			t.Fatalf("emitted=%v payloads=%q, want ['first', 'delayed-second']", emitted, payloads)
		}
	})
}

func TestSSEReaderBufferReuseAndOversizedRelease(t *testing.T) {
	hugePayload := strings.Repeat("x", sseReuseCap+8192)
	stream := strings.Join([]string{
		"\xef\xbb\xbf: keepalive",
		"",
		"data: first\r",
		"data: line2\r",
		"\r",
		"data: " + hugePayload,
		"",
		"data: small-after-huge",
		"",
	}, "\n")

	sr := newSSEReader(strings.NewReader(stream))

	// 1. Comment event
	p, c, err := sr.nextEvent()
	if err != nil || p != "" || c != "keepalive" {
		t.Fatalf("event 1 = (%q, %q, %v), want (\"\", \"keepalive\", nil)", p, c, err)
	}

	// 2. Multi-line CRLF event
	p, c, err = sr.nextEvent()
	if err != nil || p != "first\nline2" || c != "" {
		t.Fatalf("event 2 = (%q, %q, %v), want (\"first\\nline2\", \"\", nil)", p, c, err)
	}

	// 3. Oversized (>64KB) event must succeed and release oversized backing buffers
	p, c, err = sr.nextEvent()
	if err != nil || p != hugePayload || c != "" {
		t.Fatalf("event 3 err=%v len=%d want len=%d", err, len(p), len(hugePayload))
	}
	if sr.eventBuf.Cap() > sseReuseCap {
		t.Fatalf("eventBuf.Cap() = %d after oversized event, want <= %d", sr.eventBuf.Cap(), sseReuseCap)
	}
	if cap(sr.lineBuf) > sseReuseCap {
		t.Fatalf("cap(lineBuf) = %d after oversized event, want <= %d", cap(sr.lineBuf), sseReuseCap)
	}

	// 4. Subsequent normal event still parses cleanly
	p, c, err = sr.nextEvent()
	if err != nil || p != "small-after-huge" || c != "" {
		t.Fatalf("event 4 = (%q, %q, %v), want (\"small-after-huge\", \"\", nil)", p, c, err)
	}

	// 5. Clean EOF
	if _, _, err := sr.nextEvent(); err != io.EOF {
		t.Fatalf("expected io.EOF, got %v", err)
	}

	// 6. Over-limit line still errors cleanly
	over := "data: " + strings.Repeat("a", sseMaxEvent+16) + "\n\n"
	srOver := newSSEReader(strings.NewReader(over))
	if _, _, err := srOver.nextEvent(); err == nil {
		t.Fatalf("expected error for line exceeding sseMaxEvent")
	}
}

func BenchmarkSSEReaderNextEvent(b *testing.B) {
	var sb strings.Builder
	const eventsPerStream = 200
	for i := 0; i < eventsPerStream; i++ {
		sb.WriteString(`data: {"id":"chatcmpl-123","choices":[{"index":0,"delta":{"content":"token "}}]}`)
		sb.WriteString("\n\n")
	}
	raw := sb.String()
	reader := strings.NewReader(raw)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader.Reset(raw)
		sr := newSSEReader(reader)
		for {
			_, _, err := sr.nextEvent()
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}
