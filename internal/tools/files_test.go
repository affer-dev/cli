package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/paths"
)

func TestReadStreamingLongMultibyteUTF8Line(t *testing.T) {
	dir := t.TempDir()
	// 3-byte CJK runes ('中') and 4-byte emoji ('🚀') crossing maxLineChars+4 (2004 bytes).
	// Offset by 1 ASCII byte so the 2004-byte slice splits mid-rune.
	cases := []struct {
		name string
		line string
	}{
		{name: "3-byte CJK split", line: "a" + strings.Repeat("中", 900) + "\nsecond\n"},
		{name: "4-byte emoji split", line: "ab" + strings.Repeat("🚀", 700) + "\nsecond\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".txt")
			if err := os.WriteFile(p, []byte(tc.line), 0o644); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			ctx := &Context{Root: dir}
			res, handled := readStreaming(ctx, p, paths.CanonicalPath(p), info, 1, 10, "auto")
			if !handled {
				t.Fatalf("expected valid UTF-8 file with long multi-byte line to stay on streaming path")
			}
			if res.IsErr {
				t.Fatalf("unexpected streaming error: %s", res.Output)
			}
			if !utf8.ValidString(res.Output) {
				t.Fatalf("streaming output is not valid UTF-8")
			}
			if !strings.Contains(res.Output, "…[line truncated]") {
				t.Fatalf("expected truncated line marker, got:\n%s", res.Output)
			}
			if !strings.Contains(res.Output, "second") {
				t.Fatalf("expected second line in output, got:\n%s", res.Output)
			}
		})
	}
}

func TestReadStreamingFallsBackOnInvalidUTF8EarlierInLongLine(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "latin1_long.txt")
	// Invalid UTF-8 byte 0xFF early in a long line must still cause readStreaming to return handled=false.
	content := append([]byte("prefix\xff"), bytesRepeat('a', 2500)...)
	content = append(content, '\n')
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &Context{Root: dir}
	if _, handled := readStreaming(ctx, p, paths.CanonicalPath(p), info, 1, 10, "auto"); handled {
		t.Fatalf("expected invalid UTF-8 earlier in long line to fall back (handled=false)")
	}
}

func bytesRepeat(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

func TestWriteAndEditRejectOversizedExistingFile(t *testing.T) {
	origLimit := maxEditFileBytes
	maxEditFileBytes = 1024
	t.Cleanup(func() { maxEditFileBytes = origLimit })

	dir := t.TempDir()
	p := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(p, bytesRepeat('x', 2048), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	ctx := &Context{Root: dir}

	wArgs, _ := json.Marshal(map[string]any{"path": p, "content": "small"})
	wRes := reg.Run(ctx, "write", string(wArgs))
	if !wRes.IsErr || !strings.Contains(wRes.Output, "safety limit") {
		t.Fatalf("expected write on oversized file to fail with safety limit error, got: %+v", wRes)
	}

	eArgs, _ := json.Marshal(map[string]any{"path": p, "oldText": "xxx", "newText": "yyy"})
	eRes := reg.Run(ctx, "edit", string(eArgs))
	if !eRes.IsErr || !strings.Contains(eRes.Output, "safety limit") {
		t.Fatalf("expected edit on oversized file to fail with safety limit error, got: %+v", eRes)
	}
}

func TestWriteFileAtomicPreservesPermissionsAndOverwrites(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho old\n"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(p, []byte("#!/bin/sh\necho new\n"), 0o644); err != nil {
		t.Fatalf("writeFileAtomic overwrite failed: %v", err)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "#!/bin/sh\necho new\n" {
		t.Fatalf("content = %q, want updated script", string(got))
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o750 {
			t.Fatalf("perm = %o, want 0750", info.Mode().Perm())
		}
	}
}

func TestSimilarFilesCappedAndDeterministic(t *testing.T) {
	dir := t.TempDir()
	for i := 49; i >= 0; i-- {
		name := fmt.Sprintf("target_%02d.go", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := similarFiles(filepath.Join(dir, "target_missing.go"))
	want := "\nDid you mean: target_00.go, target_01.go, target_02.go, target_03.go, target_04.go, target_05.go, target_06.go, target_07.go, ... (+42 more)?"
	if got != want {
		t.Fatalf("similarFiles:\n got: %q\nwant: %q", got, want)
	}
}
