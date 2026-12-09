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
const sseMaxEvent = 4 << 20 // 4MB

// sseReader scans an SSE stream and yields each event's data payload.
// It is CRLF tolerant, ignores colon comment lines and joins multiple
// data: lines of one event with "\n".
type sseReader struct {
	br            *bufio.Reader
	seenFirstLine bool
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{br: bufio.NewReaderSize(r, 64<<10)}
}

// readLine reads one line capped at sseMaxEvent bytes so an unbounded line
// without a newline cannot exhaust memory.
func (r *sseReader) readLine() (string, bool, error) {
	var line []byte
	for {
		frag, err := r.br.ReadSlice('\n')
		if len(line)+len(frag) > sseMaxEvent {
			return "", false, fmt.Errorf("ai: sse line exceeds %d bytes", sseMaxEvent)
		}
		line = append(line, frag...)
		if err == nil {
			return string(line), false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return string(line), true, nil
		}
		return "", false, err
	}
}

// nextEvent returns the next SSE data payload, or a standalone SSE comment
// string (with payload == "") when the server emits keepalive comments such as
// ": OPENROUTER PROCESSING", or io.EOF at clean stream end.
func (r *sseReader) nextEvent() (payload string, comment string, err error) {
	var buf bytes.Buffer
	for {
		line, atEOF, err := r.readLine()
		if err != nil {
			return "", "", err
		}
		if !r.seenFirstLine {
			r.seenFirstLine = true
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
		}
		trimmed := trimCRLF(line)
		if atEOF && trimmed == "" && buf.Len() == 0 {
			return "", "", io.EOF
		}
		switch {
		case trimmed == "":
			// Blank line dispatches the current event.
			if buf.Len() > 0 {
				return buf.String(), "", nil
			}
		case strings_startComment(trimmed):
			if buf.Len() == 0 {
				cmt := strings.TrimSpace(trimmed[1:])
				if len(cmt) > 64 {
					cmt = validUTF8Prefix(cmt, 64)
				}
				return "", cmt, nil
			}
		case hasField(trimmed, "data"):
			payload := fieldPayload(trimmed, "data")
			if buf.Len()+len(payload) > sseMaxEvent {
				return "", "", fmt.Errorf("ai: sse event exceeds %d bytes", sseMaxEvent)
			}
			if buf.Len() > 0 {
				buf.WriteByte('\n')
			}
			buf.WriteString(payload)
		default:
			// event:, id:, retry: or unknown fields are ignored
		}
		if atEOF {
			if buf.Len() > 0 {
				return buf.String(), "", nil
			}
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

func trimCRLF(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

// strings_startComment reports whether a line is an SSE comment (":...").
func strings_startComment(line string) bool {
	return len(line) > 0 && line[0] == ':'
}

// hasField reports whether the line starts with "name:".
func hasField(line, name string) bool {
	if len(line) < len(name)+1 {
		return false
	}
	if line[:len(name)] != name {
		return false
	}
	return line[len(name)] == ':'
}

// fieldPayload extracts the value after "name:" with one optional space.
func fieldPayload(line, name string) string {
	rest := line[len(name):]
	if len(rest) > 0 && rest[0] == ':' {
		rest = rest[1:]
	}
	if len(rest) > 0 && rest[0] == ' ' {
		rest = rest[1:]
	}
	return rest
}
