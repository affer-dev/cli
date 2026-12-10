package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func TestConsecutiveInlineCommentsStayAttachedToRespectiveKeys(t *testing.T) {
	src := "{\n  \"a\": 1, // first\n  \"b\": 2 // second\n}\n"
	root, err := schema.ParseJSONC(src)
	if err != nil {
		t.Fatalf("ParseJSONC: %v", err)
	}
	ann := annotateComments(src, root)
	out := printTree(root, ann, false)

	lines := strings.Split(strings.TrimSpace(out), "\n")
	var foundA, foundB bool
	for _, l := range lines {
		if strings.Contains(l, `"a": 1`) {
			if !strings.Contains(l, "// first") || strings.Contains(l, "// second") {
				t.Fatalf("line for a has wrong comments: %q\nfull:\n%s", l, out)
			}
			foundA = true
		}
		if strings.Contains(l, `"b": 2`) {
			if !strings.Contains(l, "// second") || strings.Contains(l, "// first") {
				t.Fatalf("line for b has wrong comments: %q\nfull:\n%s", l, out)
			}
			foundB = true
		}
	}
	if !foundA || !foundB {
		t.Fatalf("missing expected keys in output:\n%s", out)
	}
}

func TestCommentPreservationCRLFNoStrayCR(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "affer.json")
	src := "// top header\r\n{\r\n  // model comment\r\n  \"model\": \"anthropic/claude-sonnet-4-5\", // inline model\r\n  \"offline\": false // inline offline\r\n}\r\n"
	if err := os.WriteFile(cfgPath, []byte(src), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if err := SetInFile(cfgPath, "offline", true); err != nil {
		t.Fatalf("SetInFile: %v", err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	got := string(raw)
	// Direct printTree output uses LF and must have zero stray CR bytes in preserved comments.
	root, err := schema.ParseJSONC(src)
	if err != nil {
		t.Fatalf("ParseJSONC: %v", err)
	}
	printed := printTree(root, annotateComments(src, root), false)
	if strings.Contains(printed, "\r") {
		t.Fatalf("printTree output contains stray CR bytes: %q", printed)
	}
	// SetInFile preserves file-level CRLF line endings, so every CR must be part of a single CRLF (no \r\r\n).
	if strings.Contains(got, "\r\r") || strings.Contains(strings.ReplaceAll(got, "\r\n", "\n"), "\r") {
		t.Fatalf("round-tripped CRLF config contains stray CR bytes: %q", got)
	}
	for _, want := range []string{"// top header", "// model comment", "// inline model", "// inline offline"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing preserved comment %q in:\n%s", want, got)
		}
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, `"model"`) && strings.Contains(line, "// inline offline") {
			t.Fatalf("inline offline comment leaked onto model line: %q", line)
		}
		if strings.Contains(line, `"offline"`) && !strings.Contains(line, "// inline offline") {
			t.Fatalf("offline line missing its inline comment: %q", line)
		}
	}
}
