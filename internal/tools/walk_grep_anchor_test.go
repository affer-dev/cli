package tools

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func encodeUTF16LEWithBOM(s string) []byte {
	out := make([]byte, 2+len(s)*2)
	out[0], out[1] = 0xff, 0xfe
	for i := 0; i < len(s); i++ {
		binary.LittleEndian.PutUint16(out[2+i*2:], uint16(s[i]))
	}
	return out
}

func TestPatternHasLineOrTextAnchor(t *testing.T) {
	cases := []struct {
		pattern string
		want    bool
	}{
		{"plain_literal", false},
		{"func\\s+Foo", false},
		{"^func ", true},
		{"return nil$", true},
		{"(?m)return nil$", true},
		{"\\Apackage ", true},
		{"end\\z", true},
		{"foo|^bar", true},
		{"(?i)^hello$", true},
	}
	for _, tc := range cases {
		if got := patternHasLineOrTextAnchor(tc.pattern); got != tc.want {
			t.Errorf("patternHasLineOrTextAnchor(%q) = %v, want %v", tc.pattern, got, tc.want)
		}
	}
}

func TestGrepAnchorsAndCRLF(t *testing.T) {
	ctx, dir := newTestCtx(t)

	lfPath := filepath.Join(dir, "lf.go")
	lfContent := "package main\n\nfunc alpha() error {\n\treturn nil\n}\n\nfunc beta() error {\n\treturn nil\n}\n"
	if err := os.WriteFile(lfPath, []byte(lfContent), 0o644); err != nil {
		t.Fatal(err)
	}

	crlfPath := filepath.Join(dir, "crlf.go")
	crlfContent := "package crlf\r\n\r\nfunc gamma() error {\r\n\treturn nil\r\n}\r\nEXACT_LINE\r\n"
	if err := os.WriteFile(crlfPath, []byte(crlfContent), 0o644); err != nil {
		t.Fatal(err)
	}

	utf16Path := filepath.Join(dir, "wide.txt")
	utf16Content := "header\r\n^not-this\r\nfunc delta()\r\nreturn nil\r\n"
	if err := os.WriteFile(utf16Path, encodeUTF16LEWithBOM(utf16Content), 0o644); err != nil {
		t.Fatal(err)
	}

	noMatchPath := filepath.Join(dir, "nomatch.txt")
	if err := os.WriteFile(noMatchPath, []byte("  func indented()\nreturn nil // trailing comment\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. ^func  must match lines > 1 across LF, CRLF, and UTF-16 files, and not indented lines.
	res := run(t, ctx, "grep", `{"pattern":"^func ","output_mode":"content"}`)
	if res.IsErr {
		t.Fatalf("grep ^func failed: %s", res.Output)
	}
	for _, want := range []string{"func alpha()", "func beta()", "func gamma()", "func delta()"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("^func content missing %q in:\n%s", want, res.Output)
		}
	}
	if strings.Contains(res.Output, "indented") {
		t.Errorf("^func unexpectedly matched indented line:\n%s", res.Output)
	}

	// 2. return nil$ must match non-final lines, files with trailing \n, CRLF, and UTF-16.
	res = run(t, ctx, "grep", `{"pattern":"return nil$","output_mode":"count"}`)
	if res.IsErr || strings.TrimSpace(res.Output) != "4 matches" {
		t.Fatalf("grep return nil$ count = %q (err=%v), want 4 matches", res.Output, res.IsErr)
	}

	// 3. Explicit (?m)return nil$ must also match CRLF files.
	res = run(t, ctx, "grep", `{"pattern":"(?m)return nil$","path":"crlf.go","output_mode":"count"}`)
	if res.IsErr || strings.TrimSpace(res.Output) != "1 matches" {
		t.Fatalf("grep (?m)return nil$ on crlf.go = %q (err=%v), want 1 matches", res.Output, res.IsErr)
	}

	// 4. ^EXACT_LINE$ on CRLF file across files, count, and content modes.
	res = run(t, ctx, "grep", `{"pattern":"^EXACT_LINE$","output_mode":"files"}`)
	if res.IsErr || filepath.Base(strings.TrimSpace(res.Output)) != "crlf.go" {
		t.Fatalf("grep ^EXACT_LINE$ files = %q (err=%v)", res.Output, res.IsErr)
	}
	res = run(t, ctx, "grep", `{"pattern":"^EXACT_LINE$","output_mode":"count"}`)
	if res.IsErr || strings.TrimSpace(res.Output) != "1 matches" {
		t.Fatalf("grep ^EXACT_LINE$ count = %q (err=%v), want 1 matches", res.Output, res.IsErr)
	}
	res = run(t, ctx, "grep", `{"pattern":"^EXACT_LINE$","path":"crlf.go","output_mode":"content"}`)
	if res.IsErr || !strings.Contains(res.Output, ":6:EXACT_LINE") {
		t.Fatalf("grep ^EXACT_LINE$ content = %q (err=%v)", res.Output, res.IsErr)
	}

	// 5. \A and \z anchors match per-line just like ^ / $.
	res = run(t, ctx, "grep", `{"pattern":"\\AEXACT_LINE\\z","output_mode":"files"}`)
	if res.IsErr || !strings.Contains(res.Output, "crlf.go") {
		t.Fatalf("grep \\AEXACT_LINE\\z files = %q (err=%v)", res.Output, res.IsErr)
	}
}
