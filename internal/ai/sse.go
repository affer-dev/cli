package ai

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// sseMaxEvent is the maximum size of a single SSE event payload.
const (
	sseMaxEvent = 4 << 20  // 4MB
	sseReuseCap = 64 << 10 // release line/event buffers that grow past 64KB
)

var (
	sseUTF8BOM    = []byte{0xef, 0xbb, 0xbf}
	sseDataPrefix = []byte("data:")
)

// sseReader scans an SSE stream and yields each event's data payload.
// It is CRLF tolerant, ignores colon comment lines and joins multiple
// data: lines of one event with "\n".
type sseReader struct {
	br            *bufio.Reader
	seenFirstLine bool
	lineBuf       []byte
	eventBuf      bytes.Buffer
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{br: bufio.NewReaderSize(r, 64<<10)}
}

func (r *sseReader) releaseOversizedLineBuf() {
	if cap(r.lineBuf) > sseReuseCap {
		r.lineBuf = nil
	}
}

func (r *sseReader) finishEventPayload() string {
	payload := r.eventBuf.String()
	if r.eventBuf.Cap() > sseReuseCap {
		r.eventBuf = bytes.Buffer{}
	} else {
		r.eventBuf.Reset()
	}
	r.releaseOversizedLineBuf()
	return payload
}

// readLine reads one line capped at sseMaxEvent bytes so an unbounded line
// without a newline cannot exhaust memory. The returned slice is only valid
// until the next readLine call.
func (r *sseReader) readLine() ([]byte, bool, error) {
	if cap(r.lineBuf) > sseReuseCap {
		r.lineBuf = nil
	} else {
		r.lineBuf = r.lineBuf[:0]
	}
	for {
		frag, err := r.br.ReadSlice('\n')
		if len(r.lineBuf)+len(frag) > sseMaxEvent {
			r.releaseOversizedLineBuf()
			return nil, false, fmt.Errorf("ai: sse line exceeds %d bytes", sseMaxEvent)
		}
		if len(r.lineBuf) == 0 {
			if err == nil {
				return frag, false, nil
			}
			if errors.Is(err, io.EOF) {
				return frag, true, nil
			}
		}
		r.lineBuf = append(r.lineBuf, frag...)
		if err == nil {
			return r.lineBuf, false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return r.lineBuf, true, nil
		}
		return nil, false, err
	}
}

// nextEvent returns the next SSE data payload, or a standalone SSE comment
// string (with payload == "") when the server emits keepalive comments such as
// ": OPENROUTER PROCESSING", or io.EOF at clean stream end.
func (r *sseReader) nextEvent() (payload string, comment string, err error) {
	r.eventBuf.Reset()
	for {
		line, atEOF, err := r.readLine()
		if err != nil {
			if r.eventBuf.Cap() > sseReuseCap {
				r.eventBuf = bytes.Buffer{}
			}
			r.releaseOversizedLineBuf()
			return "", "", err
		}
		if !r.seenFirstLine {
			r.seenFirstLine = true
			line = bytes.TrimPrefix(line, sseUTF8BOM)
		}
		trimmed := trimCRLFBytes(line)
		if atEOF && len(trimmed) == 0 && r.eventBuf.Len() == 0 {
			r.releaseOversizedLineBuf()
			return "", "", io.EOF
		}
		switch {
		case len(trimmed) == 0:
			// Blank line dispatches the current event.
			if r.eventBuf.Len() > 0 {
				return r.finishEventPayload(), "", nil
			}
		case isCommentBytes(trimmed):
			if r.eventBuf.Len() == 0 {
				cmt := string(bytes.TrimSpace(trimmed[1:]))
				if len(cmt) > 64 {
					cmt = validUTF8Prefix(cmt, 64)
				}
				r.releaseOversizedLineBuf()
				return "", cmt, nil
			}
		case bytes.HasPrefix(trimmed, sseDataPrefix):
			fieldVal := fieldPayloadBytes(trimmed, len(sseDataPrefix))
			if r.eventBuf.Len()+len(fieldVal) > sseMaxEvent {
				if r.eventBuf.Cap() > sseReuseCap {
					r.eventBuf = bytes.Buffer{}
				} else {
					r.eventBuf.Reset()
				}
				r.releaseOversizedLineBuf()
				return "", "", fmt.Errorf("ai: sse event exceeds %d bytes", sseMaxEvent)
			}
			if r.eventBuf.Len() > 0 {
				r.eventBuf.WriteByte('\n')
			}
			r.eventBuf.Write(fieldVal)
		default:
			// event:, id:, retry: or unknown fields are ignored
		}
		if atEOF {
			if r.eventBuf.Len() > 0 {
				return r.finishEventPayload(), "", nil
			}
			r.releaseOversizedLineBuf()
			return "", "", io.EOF
		}
	}
}

// Next returns the next data payload, or io.EOF at clean stream end.
func (r *sseReader) Next() (string, error) {
	for {
		payload, _, err := r.nextEvent()
		if err != nil {
			return "", err
		}
		if payload != "" {
			return payload, nil
		}
	}
}

func formatStreamDuration(d time.Duration) string {
	if d >= time.Second {
		return d.Round(time.Second).String()
	}
	return d.Round(time.Millisecond).String()
}

// readSSEStream consumes an HTTP SSE response body with bounded wait timeouts:
// streamFirstEventTimeout until the first non-empty data payload (ignoring
// keepalive-only comments like ": OPENROUTER PROCESSING" when resetting the
// deadline) and streamIdleTimeout between subsequent data payloads.
type streamTimeoutError struct {
	msg        string
	firstEvent bool
}

func (e *streamTimeoutError) Error() string { return e.msg }

func readSSEStream(
	ctx context.Context,
	body io.ReadCloser,
	onStatus func(string),
	onPayload func(payload string) bool,
) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	firstTimeout := streamFirstEventTimeout
	idleTimeout := streamIdleTimeout
	waitNotice := streamWaitNoticeAfter

	var (
		mu          sync.Mutex
		statusMu    sync.Mutex
		gotData     bool
		timedOut    bool
		lastComment string
		lastNotice  time.Time
		startWait   = time.Now()
		deadline    time.Time
	)
	if firstTimeout > 0 {
		deadline = startWait.Add(firstTimeout)
	}
	emitStatus := func(msg string) {
		if onStatus == nil || msg == "" {
			return
		}
		statusMu.Lock()
		defer statusMu.Unlock()
		onStatus(msg)
	}

	pollInterval := 200 * time.Millisecond
	if firstTimeout > 0 && firstTimeout/4 < pollInterval {
		pollInterval = firstTimeout / 4
	}
	if idleTimeout > 0 && idleTimeout/4 < pollInterval {
		pollInterval = idleTimeout / 4
	}
	if pollInterval < 5*time.Millisecond {
		pollInterval = 5 * time.Millisecond
	}

	done := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		t := time.NewTicker(pollInterval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				_ = body.Close()
				return
			case now := <-t.C:
				mu.Lock()
				d := deadline
				hasData := gotData
				cmt := lastComment
				shouldNotice := !hasData && onStatus != nil && waitNotice > 0 &&
					now.Sub(startWait) >= waitNotice && lastNotice.IsZero()
				if shouldNotice {
					lastNotice = now
				}
				expired := !d.IsZero() && !now.Before(d)
				if expired {
					timedOut = true
				}
				mu.Unlock()

				if shouldNotice {
					msg := "waiting for provider response…"
					if cmt != "" {
						msg = "waiting on provider (" + cmt + ")…"
					}
					emitStatus(msg)
				}
				if expired {
					_ = body.Close()
					return
				}
			}
		}
	}()
	defer func() {
		close(done)
		<-watcherDone
	}()

	sr := newSSEReader(body)
	emittedAny := false
	for {
		payload, comment, err := sr.nextEvent()
		if err != nil {
			if err == io.EOF {
				return emittedAny, nil
			}
			if ctx.Err() != nil {
				return emittedAny, ctx.Err()
			}
			mu.Lock()
			wasTimeout := timedOut
			hasData := gotData
			cmt := lastComment
			mu.Unlock()
			if wasTimeout {
				if !hasData {
					if cmt != "" {
						return emittedAny, &streamTimeoutError{
							msg:        fmt.Sprintf("timed out after %s while provider queued (%s) with no output — try again or switch /model", formatStreamDuration(firstTimeout), cmt),
							firstEvent: true,
						}
					}
					return emittedAny, &streamTimeoutError{
						msg:        fmt.Sprintf("timed out after %s waiting for first response chunk — try again or switch /model", formatStreamDuration(firstTimeout)),
						firstEvent: true,
					}
				}
				return emittedAny, &streamTimeoutError{
					msg:        fmt.Sprintf("stream stalled with no data for %s", formatStreamDuration(idleTimeout)),
					firstEvent: false,
				}
			}
			return emittedAny, fmt.Errorf("stream read: %w", err)
		}

		now := time.Now()
		if strings.TrimSpace(payload) == "" {
			var noticeMsg string
			mu.Lock()
			if comment != "" {
				lastComment = comment
			}
			if !gotData && onStatus != nil && waitNotice > 0 && now.Sub(startWait) >= waitNotice &&
				(lastNotice.IsZero() || now.Sub(lastNotice) >= 2*time.Second) {
				lastNotice = now
				if lastComment != "" {
					noticeMsg = "waiting on provider (" + lastComment + ")…"
				} else {
					noticeMsg = "waiting for provider response…"
				}
			}
			mu.Unlock()
			if noticeMsg != "" {
				emitStatus(noticeMsg)
			}
			continue
		}

		mu.Lock()
		gotData = true
		if idleTimeout > 0 {
			deadline = now.Add(idleTimeout)
		} else {
			deadline = time.Time{}
		}
		mu.Unlock()

		emittedAny = true
		if !onPayload(payload) {
			return emittedAny, nil
		}
	}
}

func trimCRLFBytes(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

// isCommentBytes reports whether a line is an SSE comment (":...").
func isCommentBytes(line []byte) bool {
	return len(line) > 0 && line[0] == ':'
}

// fieldPayloadBytes extracts the value after a matched "name:" prefix,
// stripping one optional leading space per the SSE specification.
func fieldPayloadBytes(line []byte, prefixLen int) []byte {
	rest := line[prefixLen:]
	if len(rest) > 0 && rest[0] == ' ' {
		rest = rest[1:]
	}
	return rest
}
