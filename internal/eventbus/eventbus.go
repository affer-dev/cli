// Package eventbus provides in-process pub/sub, secret scrubbing,
// and a rotating log ring.
package eventbus

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Event is a log/runtime event.
type Event struct {
	Time      time.Time `json:"time"`
	Source    string    `json:"source"`
	Message   string    `json:"message"`
	Level     string    `json:"level"` // debug info warn error
	Direction string    `json:"direction,omitempty"`
	Extra     string    `json:"extra,omitempty"`
}

// Handler receives published events; must not block long.
type Handler func(Event)

type subscription struct {
	id uint64
	fn Handler
}

// Bus is a synchronous, non-blocking pub/sub bus with a retained ring.
type Bus struct {
	mu        sync.RWMutex
	handlers  []subscription
	nextSubID uint64
	ring      []Event
	ringSize  int
	head      int
	dropped   int64
	logMu     sync.Mutex
	logFile   *os.File
	logPath   string
	logMax    int64
	logBytes  int64
	closeFile func()
}

const defaultRingSize = 256

var logLineSanitizer = strings.NewReplacer("\r", `\r`, "\n", `\n`)

// NewBus creates a bus with the spec's 256-entry ring.
func NewBus() *Bus {
	return &Bus{ringSize: defaultRingSize}
}

// Subscribe adds a handler (order: publication order of subscription).
func (b *Bus) Subscribe(h Handler) {
	_ = b.SubscribeCancel(h)
}

// SubscribeCancel adds a handler and returns an idempotent cancel function
// that removes the handler when called.
func (b *Bus) SubscribeCancel(h Handler) func() {
	if b == nil || h == nil {
		return func() {}
	}
	b.mu.Lock()
	b.nextSubID++
	id := b.nextSubID
	b.handlers = append(b.handlers, subscription{id: id, fn: h})
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			for i, sub := range b.handlers {
				if sub.id == id {
					copy(b.handlers[i:], b.handlers[i+1:])
					b.handlers[len(b.handlers)-1] = subscription{}
					b.handlers = b.handlers[:len(b.handlers)-1]
					return
				}
			}
		})
	}
}

// Publish delivers an event to every subscriber and retains it in the ring.
// Delivery is synchronous but subscriber panics are contained.
func (b *Bus) Publish(e Event) {
	if b == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	e.Message = ScrubSecrets(e.Message)
	e.Extra = ScrubSecrets(e.Extra)
	b.mu.Lock()
	if b.ringSize <= 0 {
		b.ringSize = defaultRingSize
	}
	if len(b.ring) < b.ringSize {
		b.ring = append(b.ring, e)
	} else {
		b.ring[b.head] = e
		b.head = (b.head + 1) % b.ringSize
		b.dropped++
	}
	handlers := make([]Handler, len(b.handlers))
	for i, sub := range b.handlers {
		handlers[i] = sub.fn
	}
	b.mu.Unlock()
	for _, h := range handlers {
		func() {
			defer func() { _ = recover() }()
			h(e)
		}()
	}
	b.writeLogLine(fmt.Sprintf("%s [%s] %s: %s\n",
		e.Time.Format(time.RFC3339),
		logLineSanitizer.Replace(e.Level),
		logLineSanitizer.Replace(e.Source),
		logLineSanitizer.Replace(e.Message),
	))
}

func (b *Bus) writeLogLine(line string) {
	b.logMu.Lock()
	defer b.logMu.Unlock()
	if b.logFile == nil {
		return
	}
	maxBytes := b.logMax
	if maxBytes <= 0 {
		maxBytes = 10 * 1024 * 1024
	}
	if b.logPath != "" && b.logBytes+int64(len(line)) > maxBytes {
		_ = b.logFile.Close()
		_ = os.Remove(b.logPath + ".1")
		_ = os.Rename(b.logPath, b.logPath+".1")
		if nf, err := os.OpenFile(b.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			b.logFile = nf
			b.logBytes = 0
			b.closeFile = func() { _ = nf.Close() }
		} else {
			b.logFile = nil
			b.logBytes = 0
			b.closeFile = nil
			return
		}
	}
	n, _ := io.WriteString(b.logFile, line)
	if n > 0 {
		b.logBytes += int64(n)
	}
}

// PublishInfo is shorthand for an info event.
func (b *Bus) PublishInfo(source, msg string) {
	b.Publish(Event{Source: source, Message: msg, Level: "info"})
}

// PublishError is shorthand for an error event.
func (b *Bus) PublishError(source, msg string) {
	b.Publish(Event{Source: source, Message: msg, Level: "error"})
}

// LogRing returns the retained events in chronological order.
func (b *Bus) LogRing() []Event {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]Event, 0, len(b.ring))
	if b.head == 0 || len(b.ring) < b.ringSize {
		out = append(out, b.ring...)
		return out
	}
	out = append(out, b.ring[b.head:]...)
	out = append(out, b.ring[:b.head]...)
	return out
}

// DroppedCount returns how many events were evicted from the ring.
func (b *Bus) DroppedCount() int64 {
	if b == nil {
		return 0
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if len(b.ring) < b.ringSize {
		return 0
	}
	return b.dropped
}

// SetLogFile enables appending to a rotating log file.
func (b *Bus) SetLogFile(path string) error {
	if b == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	var initialBytes int64
	if info, err := f.Stat(); err == nil {
		initialBytes = info.Size()
	}
	b.logMu.Lock()
	if b.closeFile != nil {
		b.closeFile()
	}
	b.logPath = path
	b.logFile = f
	b.logBytes = initialBytes
	b.closeFile = func() { _ = f.Close() }
	b.logMu.Unlock()
	return nil
}

// Close releases the log file.
func (b *Bus) Close() {
	if b == nil {
		return
	}
	b.logMu.Lock()
	if b.closeFile != nil {
		b.closeFile()
		b.logFile = nil
		b.logBytes = 0
		b.closeFile = nil
	}
	b.logMu.Unlock()
}

var (
	reOpenAI      = regexp.MustCompile(`sk-[A-Za-z0-9_-]{8,}`)
	reGroq        = regexp.MustCompile(`gsk_[A-Za-z0-9_-]{12,}`)
	reGoogle      = regexp.MustCompile(`AIza[0-9A-Za-z_-]{20,}`)
	reGitHub      = regexp.MustCompile(`\b(gh[pousr]_|github_pat_)[A-Za-z0-9_]{20,}\b`)
	reAWS         = regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)
	reSlack       = regexp.MustCompile(`\b(xox[baprs]-)[0-9A-Za-z-]{10,}\b`)
	reHuggingFace = regexp.MustCompile(`\bhf_[A-Za-z0-9]{20,}\b`)
	reNPM         = regexp.MustCompile(`\bnpm_[A-Za-z0-9]{20,}\b`)
	reURLCreds    = regexp.MustCompile(`(?i)(https?://)([^/\s@:]+:)?[^/\s@]+@`)
	reBearer      = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._+/=-]{4,}`)
	reBasicAuth   = regexp.MustCompile(`(?i)(authorization\s*:\s*basic\s+)[A-Za-z0-9+/=]{4,}`)
	reXAPIKey     = regexp.MustCompile(`(?i)("?x-api-key"?\s*:\s*)"?[^"\s,}]+`)
	reGoogAPI     = regexp.MustCompile(`(?i)("?x-goog-api-key"?\s*:\s*)"?[^"\s,}]+`)
	reQuerySecret = regexp.MustCompile(`(?i)([?&](?:api_?key|key|token|access_token|auth_token)=)[^&\s"'#]+`)
)

// ScrubSecrets redacts known API-key and credential formats from text.
func ScrubSecrets(text string) string {
	out := reOpenAI.ReplaceAllString(text, "sk-***")
	out = reGroq.ReplaceAllString(out, "gsk_***")
	out = reGoogle.ReplaceAllString(out, "AIza***")
	out = reGitHub.ReplaceAllString(out, "${1}***")
	out = reAWS.ReplaceAllString(out, "AKIA***")
	out = reSlack.ReplaceAllString(out, "${1}***")
	out = reHuggingFace.ReplaceAllString(out, "hf_***")
	out = reNPM.ReplaceAllString(out, "npm_***")
	out = reURLCreds.ReplaceAllString(out, "${1}***@")
	out = reBearer.ReplaceAllString(out, "Bearer ***")
	out = reBasicAuth.ReplaceAllString(out, "${1}***")
	out = reXAPIKey.ReplaceAllString(out, "${1}***")
	out = reGoogAPI.ReplaceAllString(out, "${1}***")
	out = reQuerySecret.ReplaceAllString(out, "${1}***")
	// collapse accidental double masks
	out = strings.ReplaceAll(out, "******", "***")
	return out
}
