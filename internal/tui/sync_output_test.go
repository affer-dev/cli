package tui

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

type errWriter struct {
	err error
}

func (e errWriter) Write([]byte) (int, error) {
	return 0, e.err
}

func TestSyncOutputWriterWrapsNonEmptyWrites(t *testing.T) {
	var dst bytes.Buffer
	w := newSyncOutputWriter(&dst)

	// Empty write must be a no-op and emit no BSU/ESU framing.
	n, err := w.Write(nil)
	if err != nil || n != 0 {
		t.Fatalf("empty Write(nil) = (%d, %v), want (0, nil)", n, err)
	}
	if dst.Len() != 0 {
		t.Fatalf("empty write emitted %q, want empty", dst.String())
	}

	n, err = w.Write([]byte{})
	if err != nil || n != 0 {
		t.Fatalf("empty Write([]byte{}) = (%d, %v), want (0, nil)", n, err)
	}
	if dst.Len() != 0 {
		t.Fatalf("empty slice write emitted %q, want empty", dst.String())
	}

	// Non-empty write wraps payload in DEC mode 2026 BSU/ESU and returns len(p).
	payload := []byte("frame-1\r\n")
	n, err = w.Write(payload)
	if err != nil || n != len(payload) {
		t.Fatalf("Write(%q) = (%d, %v), want (%d, nil)", payload, n, err, len(payload))
	}
	want := "\x1b[?2026hframe-1\r\n\x1b[?2026l"
	if got := dst.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}

	// Second write reuses internal buffer cleanly without leaking prior payload.
	dst.Reset()
	payload2 := []byte("ok")
	n, err = w.Write(payload2)
	if err != nil || n != len(payload2) {
		t.Fatalf("second Write(%q) = (%d, %v), want (%d, nil)", payload2, n, err, len(payload2))
	}
	want2 := "\x1b[?2026hok\x1b[?2026l"
	if got := dst.String(); got != want2 {
		t.Fatalf("second output = %q, want %q", got, want2)
	}

	// Underlying write errors propagate cleanly.
	boom := errors.New("broken pipe")
	wErr := newSyncOutputWriter(errWriter{err: boom})
	if n, err := wErr.Write([]byte("hi")); !errors.Is(err, boom) || n != 0 {
		t.Fatalf("error Write = (%d, %v), want (0, %v)", n, err, boom)
	}
}

func TestSupportsSyncOutputEnv(t *testing.T) {
	env := func(kv map[string]string) func(string) string {
		return func(k string) string { return kv[k] }
	}
	tests := []struct {
		name  string
		isTTY bool
		vars  map[string]string
		want  bool
	}{
		{name: "real_tty_xterm", isTTY: true, vars: map[string]string{"TERM": "xterm-256color"}, want: true},
		{name: "real_tty_empty_term", isTTY: true, vars: map[string]string{}, want: true},
		{name: "non_tty_piped", isTTY: false, vars: map[string]string{"TERM": "xterm-256color"}, want: false},
		{name: "term_dumb", isTTY: true, vars: map[string]string{"TERM": "dumb"}, want: false},
		{name: "term_dumb_upper", isTTY: true, vars: map[string]string{"TERM": "DUMB"}, want: false},
		{name: "no_color_set", isTTY: true, vars: map[string]string{"TERM": "xterm-256color", "NO_COLOR": "1"}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := supportsSyncOutputEnv(tc.isTTY, env(tc.vars)); got != tc.want {
				t.Fatalf("supportsSyncOutputEnv(%v, %v) = %v, want %v", tc.isTTY, tc.vars, got, tc.want)
			}
		})
	}
}

func TestStreamBatchWindow120FPS(t *testing.T) {
	if streamBatchWindow != 8*time.Millisecond {
		t.Fatalf("streamBatchWindow = %v, want 8ms", streamBatchWindow)
	}
}
