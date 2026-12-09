package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStreamingReadLargeFileAndCRLF(t *testing.T) {
	dir := t.TempDir()
	largePath := filepath.Join(dir, "large.txt")
	var sb strings.Builder
	sb.WriteString("first line\r\n")
	sb.WriteString(strings.Repeat("x", 3000) + "\r\n")
	// Write ~4 MB of lines.
	line := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n"
	for sb.Len() < 4*1024*1024 {
		sb.WriteString(line)
	}
	if err := os.WriteFile(largePath, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := &Context{Root: dir}
	reg := NewRegistry()

	res := reg.Run(ctx, "read", `{"path":"large.txt","offset":1,"limit":50}`)
	if res.IsErr {
		t.Fatalf("read large.txt failed: %s", res.Output)
	}
	if !strings.Contains(res.Output, "     1\tfirst line\n") {
		t.Fatalf("expected CRLF-stripped line 1, got:\n%s", res.Output[:min(300, len(res.Output))])
	}
	if !strings.Contains(res.Output, "…[line truncated]") {
		t.Fatalf("expected long line truncation marker")
	}
	if !strings.Contains(res.Output, "Continue with read offset=") {
		t.Fatalf("expected continuation footer, got:\n%s", res.Output[max(0, len(res.Output)-200):])
	}

	// Empty file still reports 1 empty line and offset>1 beyond EOF.
	emptyPath := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	resEmpty := reg.Run(ctx, "read", `{"path":"empty.txt"}`)
	if resEmpty.IsErr || resEmpty.Output != "     1\t\n" {
		t.Fatalf("empty file read = %q (err=%v)", resEmpty.Output, resEmpty.IsErr)
	}
	resBeyond := reg.Run(ctx, "read", `{"path":"empty.txt","offset":2}`)
	if resBeyond.IsErr || !strings.Contains(resBeyond.Output, "[offset 2 beyond end of file (1 lines)]") {
		t.Fatalf("beyond-EOF read = %q", resBeyond.Output)
	}
}

func TestPatchMultiHunkFuzzyAndCRLF(t *testing.T) {
	dir := t.TempDir()
	fpath := filepath.Join(dir, "crlf.txt")
	orig := "header\r\n  alpha  \r\nmiddle\r\n    beta\r\nfooter\r\n"
	if err := os.WriteFile(fpath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := &Context{Root: dir}
	reg := NewRegistry()
	if res := reg.Run(ctx, "read", `{"path":"crlf.txt"}`); res.IsErr {
		t.Fatalf("read failed: %s", res.Output)
	}

	patch := `*** Begin Patch
*** Update File: crlf.txt
@@
 header
-  alpha
+  ALPHA
 middle
@@
 middle
-beta
+    BETA
 footer
*** End Patch`
	if _, err := ApplyPatch(ctx, patch); err != nil {
		t.Fatalf("ApplyPatch failed: %v", err)
	}
	gotBytes, err := os.ReadFile(fpath)
	if err != nil {
		t.Fatal(err)
	}
	want := "header\r\n  ALPHA\r\nmiddle\r\n    BETA\r\nfooter\r\n"
	if string(gotBytes) != want {
		t.Fatalf("patched CRLF mismatch:\ngot:  %q\nwant: %q", string(gotBytes), want)
	}
}

func TestUnifiedDiffLargeFileFallback(t *testing.T) {
	var oldB, newB strings.Builder
	for i := 0; i < 1200; i++ {
		fmt.Fprintf(&oldB, "line %04d content\n", i)
		if i == 10 || i == 600 || i == 1180 {
			fmt.Fprintf(&newB, "line %04d MODIFIED\n", i)
		} else {
			fmt.Fprintf(&newB, "line %04d content\n", i)
		}
	}
	d := UnifiedDiff(oldB.String(), newB.String(), "big.go")
	if !strings.Contains(d, "-line 0010 content") || !strings.Contains(d, "+line 0010 MODIFIED") {
		t.Fatalf("expected top hunk in large diff:\n%s", d)
	}
	if !strings.Contains(d, "-line 0600 content") || !strings.Contains(d, "+line 0600 MODIFIED") {
		t.Fatalf("expected middle hunk in large diff:\n%s", d)
	}
}

func BenchmarkReadLargeFileFirst100Lines(b *testing.B) {
	dir := b.TempDir()
	fpath := filepath.Join(dir, "big.log")
	line := "2026-12-09T12:00:00Z INFO subsystem=worker request_id=abc1234567890 message=processed\n"
	var sb strings.Builder
	sb.Grow(5 * 1024 * 1024)
	for sb.Len() < 5*1024*1024 {
		sb.WriteString(line)
	}
	if err := os.WriteFile(fpath, []byte(sb.String()), 0o644); err != nil {
		b.Fatal(err)
	}
	ctx := &Context{Root: dir}
	reg := NewRegistry()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := reg.Run(ctx, "read", `{"path":"big.log","offset":1,"limit":100}`)
		if res.IsErr {
			b.Fatal(res.Output)
		}
	}
}

func BenchmarkFindFuzzedPatchMatch(b *testing.B) {
	var sb strings.Builder
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&sb, "    func helper_%04d(x int) int { return x + %d }   \n", i, i)
	}
	doc := sb.String()
	var needle strings.Builder
	for i := 850; i < 860; i++ {
		if i > 850 {
			needle.WriteByte('\n')
		}
		fmt.Fprintf(&needle, "func helper_%04d(x int) int { return x + %d }", i, i)
	}
	rawOld := needle.String()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, c := findFuzzedPatchMatch(doc, rawOld)
		if c != 1 {
			b.Fatalf("expected 1 match, got %d", c)
		}
	}
}

func BenchmarkUnifiedDiffLargeFile(b *testing.B) {
	var oldB, newB strings.Builder
	for i := 0; i < 1200; i++ {
		fmt.Fprintf(&oldB, "func step_%04d() { doWork(%d) }\n", i, i)
		if i == 10 || i == 600 || i == 1180 {
			fmt.Fprintf(&newB, "func step_%04d() { doFastWork(%d) }\n", i, i)
		} else {
			fmt.Fprintf(&newB, "func step_%04d() { doWork(%d) }\n", i, i)
		}
	}
	oldS, newS := oldB.String(), newB.String()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if d := UnifiedDiff(oldS, newS, "steps.go"); d == "" {
			b.Fatal("empty diff")
		}
	}
}
