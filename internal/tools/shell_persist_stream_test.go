package tools

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"
)

// chunkedReader delivers at most chunkSize bytes per Read to deterministically
// exercise marker and pwd splits across read boundaries.
type chunkedReader struct {
	data      []byte
	pos       int
	chunkSize int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	n := len(p)
	if c.chunkSize > 0 && n > c.chunkSize {
		n = c.chunkSize
	}
	if rem := len(c.data) - c.pos; n > rem {
		n = rem
	}
	copy(p[:n], c.data[c.pos:c.pos+n])
	c.pos += n
	return n, nil
}

func TestReadUntilMarkerSplitsAndOverflows(t *testing.T) {
	const marker = "<<<AFFER_DONE_123456:"

	t.Run("marker_and_pwd_split_across_tiny_reads", func(t *testing.T) {
		stream := "hello stdout\nline two\n" + marker + "42>>>\n\n  /tmp/work/dir  \n"
		// chunkSize=5 guarantees both the marker and the pwd line span multiple Read calls.
		r := bufio.NewReaderSize(&chunkedReader{data: []byte(stream), chunkSize: 5}, 16)
		out := &captureBuffer{}
		rc, pwd, err := readUntilMarker(r, out, marker)
		if err != nil {
			t.Fatalf("readUntilMarker error: %v", err)
		}
		if rc != 42 {
			t.Fatalf("rc = %d, want 42", rc)
		}
		if pwd != "/tmp/work/dir" {
			t.Fatalf("pwd = %q, want %q", pwd, "/tmp/work/dir")
		}
		if got := out.String(); got != "hello stdout\nline two\n" {
			t.Fatalf("out = %q, want %q", got, "hello stdout\nline two\n")
		}
	})

	t.Run("marker_overflow_returns_error", func(t *testing.T) {
		stream := "prefix\n" + marker + strings.Repeat("9", 9000) + "\n"
		r := bufio.NewReaderSize(&chunkedReader{data: []byte(stream), chunkSize: 1024}, 1024)
		out := &captureBuffer{}
		_, _, err := readUntilMarker(r, out, marker)
		if err == nil || !strings.Contains(err.Error(), "command marker overflow") {
			t.Fatalf("err = %v, want command marker overflow", err)
		}
	})

	t.Run("pwd_overflow_returns_error", func(t *testing.T) {
		stream := "ok\n" + marker + "0>>>\n" + strings.Repeat("p", 70000)
		r := bufio.NewReaderSize(&chunkedReader{data: []byte(stream), chunkSize: 4096}, 4096)
		out := &captureBuffer{}
		_, _, err := readUntilMarker(r, out, marker)
		if err == nil || !strings.Contains(err.Error(), "pwd line overflow") {
			t.Fatalf("err = %v, want pwd line overflow", err)
		}
	})
}

func BenchmarkReadUntilMarkerLargeOutput(b *testing.B) {
	const marker = "<<<AFFER_DONE_BENCH:"
	// ~4 MiB of command output plus a marker intentionally straddling a 32 KiB boundary.
	payload := bytes.Repeat([]byte("log line: building target package...\n"), 115000) // ~4.25 MiB
	stream := make([]byte, 0, len(payload)+len(marker)+64)
	stream = append(stream, payload...)
	stream = append(stream, marker...)
	stream = append(stream, "0>>>\n/workspace/project\n"...)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := bufio.NewReaderSize(&chunkedReader{data: stream, chunkSize: 16 * 1024}, 16*1024)
		out := &captureBuffer{}
		rc, pwd, err := readUntilMarker(r, out, marker)
		if err != nil || rc != 0 || pwd != "/workspace/project" {
			b.Fatalf("readUntilMarker = (%d, %q, %v)", rc, pwd, err)
		}
	}
}
