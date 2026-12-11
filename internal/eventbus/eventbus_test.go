package eventbus

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestScrubSecrets(t *testing.T) {
	cases := []struct{ in, mustNotContain string }{
		{"key sk-abcdef1234567890", "sk-abcdef1234567890"},
		{"groq gsk_abcdefghijklmnop", "gsk_abcdefghijklmnop"},
		{"google AIzaSyABCDEFGHIJKLMNOPQRSTUVWXYZ", "AIzaSyABCDEFGHIJKLMNOPQRSTUVWXYZ"},
		{"Authorization: Bearer abc.def-ghi", "abc.def-ghi"},
		{"x-api-key: supersecretvalue", "supersecretvalue"},
		{"x-goog-api-key: anothersecret", "anothersecret"},
	}
	for _, c := range cases {
		out := ScrubSecrets(c.in)
		if strings.Contains(out, c.mustNotContain) {
			t.Errorf("scrub left %q in %q", c.mustNotContain, out)
		}
	}
}

func TestScrubSecretsExtended(t *testing.T) {
	secretCases := []struct {
		name           string
		in             string
		mustNotContain string
	}{
		{"github ghp", "token ghp_1234567890abcdefghij1234567890abcd", "1234567890abcdefghij"},
		{"github gho", "token gho_1234567890abcdefghij1234567890abcd", "1234567890abcdefghij"},
		{"github ghu", "token ghu_1234567890abcdefghij1234567890abcd", "1234567890abcdefghij"},
		{"github ghs", "token ghs_1234567890abcdefghij1234567890abcd", "1234567890abcdefghij"},
		{"github ghr", "token ghr_1234567890abcdefghij1234567890abcd", "1234567890abcdefghij"},
		{"github fine-grained", "token github_pat_11ABCDEFG0123456789_abcdefghijklmnop", "11ABCDEFG0123456789"},
		{"aws access key", "aws AKIAIOSFODNN7EXAMPLE here", "AKIAIOSFODNN7EXAMPLE"},
		{"slack bot token", "slack xoxb-1234567890-abcdef123456", "1234567890-abcdef123456"},
		{"slack app token", "slack xoxa-1234567890-abcdef123456", "1234567890-abcdef123456"},
		{"slack user token", "slack xoxp-1234567890-abcdef123456", "1234567890-abcdef123456"},
		{"huggingface token", "hf hf_abcdefghijklmnopqrstuvwx", "abcdefghijklmnopqrstuvwx"},
		{"npm token", "npm npm_1234567890abcdefghijklmnop", "1234567890abcdefghijklmnop"},
		{"url user:pass", "git clone https://alice:supersecret@github.com/org/repo.git", "supersecret"},
		{"url token", "fetch http://tok123456@example.com/api", "tok123456"},
		{"basic auth", "Authorization: Basic dXNlcjpwYXNzMTIz", "dXNlcjpwYXNzMTIz"},
		{"query key", "GET https://api.example.com/v1?key=mysecretkey123&foo=bar", "mysecretkey123"},
		{"query api_key", "GET https://api.example.com/v1?a=1&api_key=anothersecret&b=2", "anothersecret"},
		{"query token", "GET https://api.example.com/v1?x=1&token=tok_secret_999", "tok_secret_999"},
	}
	for _, tc := range secretCases {
		t.Run(tc.name, func(t *testing.T) {
			out := ScrubSecrets(tc.in)
			if strings.Contains(out, tc.mustNotContain) {
				t.Errorf("ScrubSecrets(%q) = %q, still contains %q", tc.in, out, tc.mustNotContain)
			}
		})
	}

	// Verify no false positives on git SHAs, normal URLs, or Go identifiers.
	safeCases := []string{
		"commit a1b56aa49f8e7c6d5b4a3210fedcba9876543210 merged",
		"https://github.com/affer-dev/affer-cli/blob/main/internal/eventbus/eventbus.go",
		"https://example.com/users/alice@example.com/profile",
		"func SubscribeCancel(h Handler) func() { return nil }",
		"http://localhost:8080/health?verbose=true&limit=50",
	}
	for _, in := range safeCases {
		if out := ScrubSecrets(in); out != in {
			t.Errorf("false positive scrub:\n  in:  %q\n  out: %q", in, out)
		}
	}
}

func TestRingAndDropped(t *testing.T) {
	b := NewBus()
	for i := 0; i < 300; i++ {
		b.Publish(Event{Source: "t", Message: "m", Level: "info"})
	}
	ring := b.LogRing()
	if len(ring) != 256 {
		t.Fatalf("ring len = %d", len(ring))
	}
	if b.DroppedCount() != 44 {
		t.Errorf("dropped = %d, want 44", b.DroppedCount())
	}
}

func TestSubscriberPanicIsolated(t *testing.T) {
	b := NewBus()
	got := 0
	b.Subscribe(func(Event) { panic("boom") })
	b.Subscribe(func(Event) { got++ })
	b.Publish(Event{})
	if got != 1 {
		t.Errorf("second subscriber did not run")
	}
}

func TestBusSubscribeCancelRace(t *testing.T) {
	b := NewBus()
	var count atomic.Int64
	cancel := b.SubscribeCancel(func(Event) { count.Add(1) })
	b.PublishInfo("test", "before")
	if count.Load() != 1 {
		t.Fatalf("count before cancel = %d, want 1", count.Load())
	}
	// Cancel is idempotent.
	cancel()
	cancel()
	b.PublishInfo("test", "after")
	if count.Load() != 1 {
		t.Fatalf("count after cancel = %d, want 1", count.Load())
	}

	// Concurrent SubscribeCancel, cancel, and Publish under -race.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				unsub := b.SubscribeCancel(func(Event) {})
				b.PublishInfo("race", "msg")
				unsub()
				unsub()
			}
		}()
	}
	wg.Wait()

	b.mu.RLock()
	remaining := len(b.handlers)
	b.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("leaked %d handlers after all cancels", remaining)
	}
}

func TestBusLogRotationInMemoryByteTracking(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "affer.log")

	b := NewBus()
	b.logMax = 150
	if err := b.SetLogFile(logPath); err != nil {
		t.Fatalf("SetLogFile: %v", err)
	}
	defer b.Close()

	// Publish enough lines to trigger rotation at least once.
	for i := 0; i < 6; i++ {
		b.PublishInfo("rot", strings.Repeat("a", 40))
	}

	// Both primary and rotated .1 files should exist and stay within logMax.
	infoMain, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("stat primary log: %v", err)
	}
	infoRot, err := os.Stat(logPath + ".1")
	if err != nil {
		t.Fatalf("stat rotated log .1: %v", err)
	}
	if infoMain.Size() == 0 || infoMain.Size() > b.logMax {
		t.Errorf("primary log size = %d, want in (0, %d]", infoMain.Size(), b.logMax)
	}
	if infoRot.Size() == 0 || infoRot.Size() > b.logMax {
		t.Errorf("rotated log size = %d, want in (0, %d]", infoRot.Size(), b.logMax)
	}
	b.logMu.Lock()
	tracked := b.logBytes
	b.logMu.Unlock()
	if tracked != infoMain.Size() {
		t.Errorf("tracked logBytes = %d, actual file size = %d", tracked, infoMain.Size())
	}

	// Re-opening an existing log file seeds logBytes from the existing file size.
	b.Close()
	b2 := NewBus()
	b2.logMax = 150
	if err := b2.SetLogFile(logPath); err != nil {
		t.Fatalf("SetLogFile reopen: %v", err)
	}
	defer b2.Close()
	b2.logMu.Lock()
	seeded := b2.logBytes
	b2.logMu.Unlock()
	if seeded != infoMain.Size() {
		t.Errorf("reopened logBytes = %d, want %d", seeded, infoMain.Size())
	}
}

func TestBusZeroValueAndNilSafety(t *testing.T) {
	// Zero-value &Bus{} lazily initializes ringSize and handles >256 publishes without panicking.
	zb := &Bus{}
	for i := 0; i < 310; i++ {
		zb.Publish(Event{Source: "zero", Message: "msg", Level: "info"})
	}
	if got := len(zb.LogRing()); got != 256 {
		t.Fatalf("zero-value bus LogRing len = %d, want 256", got)
	}
	if got := zb.DroppedCount(); got != 54 {
		t.Fatalf("zero-value bus DroppedCount = %d, want 54", got)
	}

	// nil *Bus and SubscribeCancel(nil) are safe no-ops under -race.
	var nb *Bus
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cancelNilBus := nb.SubscribeCancel(func(Event) {})
			cancelNilBus()
			nb.Subscribe(nil)
			nb.PublishInfo("nil", "msg")
			nb.PublishError("nil", "err")
			_ = nb.LogRing()
			_ = nb.DroppedCount()
			_ = nb.SetLogFile(filepath.Join(t.TempDir(), "unused.log"))
			nb.Close()

			cancelNilHandler := zb.SubscribeCancel(nil)
			cancelNilHandler()
			zb.PublishInfo("zero", "concurrent")
		}()
	}
	wg.Wait()
}

func TestBusMultilineLogSanitizationPreservesInMemoryEvent(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "events.log")
	b := NewBus()
	if err := b.SetLogFile(logPath); err != nil {
		t.Fatalf("SetLogFile: %v", err)
	}
	defer b.Close()

	origMsg := "line one\nline two\r\nline three"
	var received string
	b.Subscribe(func(e Event) {
		received = e.Message
	})

	b.Publish(Event{Source: "agent", Level: "warn", Message: origMsg})

	if received != origMsg {
		t.Fatalf("subscriber received %q, want %q", received, origMsg)
	}
	ring := b.LogRing()
	if len(ring) != 1 || ring[0].Message != origMsg {
		t.Fatalf("LogRing event message = %q, want %q", ring[0].Message, origMsg)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	content := string(raw)
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 single log line, got %d:\n%s", len(lines), content)
	}
	if !strings.Contains(lines[0], `line one\nline two\r\nline three`) {
		t.Fatalf("expected escaped CRLF/LF in log line, got %q", lines[0])
	}
}

func TestScrubSecretsMixedCaseAndEdgeCases(t *testing.T) {
	cases := []struct {
		name           string
		in             string
		wantExact      string
		mustNotContain string
	}{
		{
			name:           "empty string",
			in:             "",
			wantExact:      "",
			mustNotContain: "***",
		},
		{
			name:           "mixed-case bearer",
			in:             "header BeArEr secret.jwt.token123",
			wantExact:      "header Bearer ***",
			mustNotContain: "secret.jwt.token123",
		},
		{
			name:           "uppercase basic auth",
			in:             "AUTHORIZATION: BASIC dXNlcjpwYXNzMTIz",
			wantExact:      "AUTHORIZATION: BASIC ***",
			mustNotContain: "dXNlcjpwYXNzMTIz",
		},
		{
			name:           "mixed-case X-Api-Key header",
			in:             `{"X-Api-Key": "sk-live-secret-999"}`,
			mustNotContain: "sk-live-secret-999",
		},
		{
			name:           "mixed-case X-Goog-Api-Key header",
			in:             "X-Goog-Api-Key: goog_secret_value_123",
			wantExact:      "X-Goog-Api-Key: ***",
			mustNotContain: "goog_secret_value_123",
		},
		{
			name:           "uppercase HTTPS url creds",
			in:             "HTTPS://alice:TopSecret99@example.com/repo.git",
			wantExact:      "HTTPS://***@example.com/repo.git",
			mustNotContain: "TopSecret99",
		},
		{
			name:           "uppercase query API_KEY",
			in:             "GET https://api.example.com/v1?API_KEY=upperSecret42&ok=1",
			wantExact:      "GET https://api.example.com/v1?API_KEY=***&ok=1",
			mustNotContain: "upperSecret42",
		},
		{
			name:           "mixed-case query Access_Token",
			in:             "https://api.example.com/v1?x=1&Access_Token=tok_mixed_42",
			wantExact:      "https://api.example.com/v1?x=1&Access_Token=***",
			mustNotContain: "tok_mixed_42",
		},
		{
			name:           "mixed-case query Auth_Token",
			in:             "https://api.example.com/v1?Auth_Token=auth_mixed_99",
			wantExact:      "https://api.example.com/v1?Auth_Token=***",
			mustNotContain: "auth_mixed_99",
		},
		{
			name:      "collapses double masks",
			in:        "already ****** masked",
			wantExact: "already *** masked",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ScrubSecrets(tc.in)
			if tc.wantExact != "" || tc.in == "" {
				if got != tc.wantExact {
					t.Errorf("ScrubSecrets(%q) = %q, want %q", tc.in, got, tc.wantExact)
				}
			}
			if tc.mustNotContain != "" && strings.Contains(got, tc.mustNotContain) {
				t.Errorf("ScrubSecrets(%q) = %q, still contains %q", tc.in, got, tc.mustNotContain)
			}
		})
	}
}

func BenchmarkBusPublishNoLogFile(b *testing.B) {
	bus := NewBus()
	ev := Event{
		Source:  "agent",
		Level:   "info",
		Message: "completed tool call read_file on internal/tui/view.go in 12ms",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bus.Publish(ev)
	}
}

func BenchmarkScrubSecretsCleanText(b *testing.B) {
	msg := "completed tool call read_file on internal/tui/view.go (256 lines, 4.2 KiB) in 12ms"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ScrubSecrets(msg)
	}
}
