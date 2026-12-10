package tui

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestParseStatusLinePreservesSpacesAndArrowInNonRenames(t *testing.T) {
	t.Run("leading and trailing spaces in filename", func(t *testing.T) {
		ent, ok := parseStatusLine(" M  leading-and-trailing.txt ")
		if !ok {
			t.Fatal("expected parseStatusLine to succeed")
		}
		if ent.Path != " leading-and-trailing.txt " {
			t.Fatalf("Path = %q, want %q", ent.Path, " leading-and-trailing.txt ")
		}
		if ent.Status != "M" || ent.OldPath != "" {
			t.Fatalf("unexpected entry: %+v", ent)
		}
	})

	t.Run("non-rename modified file containing arrow", func(t *testing.T) {
		ent, ok := parseStatusLine(" M notes -> v2.txt")
		if !ok {
			t.Fatal("expected parseStatusLine to succeed")
		}
		if ent.Path != "notes -> v2.txt" || ent.OldPath != "" {
			t.Fatalf("non-rename was split on arrow: %+v", ent)
		}
	})

	t.Run("untracked file containing arrow", func(t *testing.T) {
		ent, ok := parseStatusLine("?? a -> b.txt")
		if !ok {
			t.Fatal("expected parseStatusLine to succeed")
		}
		if !ent.Untracked || ent.Path != "a -> b.txt" || ent.OldPath != "" {
			t.Fatalf("untracked entry corrupted: %+v", ent)
		}
	})

	t.Run("rename splits old and new path", func(t *testing.T) {
		ent, ok := parseStatusLine("R  old.go -> new.go")
		if !ok {
			t.Fatal("expected parseStatusLine to succeed")
		}
		if ent.Status != "R" || ent.OldPath != "old.go" || ent.Path != "new.go" {
			t.Fatalf("rename entry = %+v, want R old.go -> new.go", ent)
		}
	})

	t.Run("quoted path with spaces", func(t *testing.T) {
		ent, ok := parseStatusLine(`R  " old name.txt " -> " new name.txt "`)
		if !ok {
			t.Fatal("expected parseStatusLine to succeed")
		}
		if ent.OldPath != " old name.txt " || ent.Path != " new name.txt " {
			t.Fatalf("quoted rename = %+v", ent)
		}
	})

	t.Run("malformed short line rejected", func(t *testing.T) {
		if _, ok := parseStatusLine(" M"); ok {
			t.Fatal("expected malformed short line to fail")
		}
		if _, ok := parseStatusLine("MMno-space.go"); ok {
			t.Fatal("expected missing separator space to fail")
		}
	})
}

func TestFormatSummaryUTF8SafeTruncation(t *testing.T) {
	// Place a 3-byte UTF-8 rune ("設") straddling byte 8000 (starts at 7999).
	raw := strings.Repeat("a", 7999) + "設計書" + strings.Repeat("b", 50)
	rep := DiffReport{RawDiff: raw}
	out := rep.FormatSummary()

	if !utf8.ValidString(out) {
		t.Fatalf("FormatSummary output is not valid UTF-8")
	}
	if strings.ContainsRune(out, utf8.RuneError) {
		t.Fatalf("FormatSummary introduced replacement rune on multi-byte boundary")
	}
	if !strings.Contains(out, "... [diff truncated] ...") {
		t.Fatalf("expected truncation marker in FormatSummary output")
	}
}

func TestTrimIncompleteTrailingUTF8(t *testing.T) {
	full := []byte("設計書") // 9 bytes (3 bytes per rune)
	if got := string(trimIncompleteTrailingUTF8(full[:5])); got != "設" {
		t.Fatalf("5-byte cut = %q, want %q", got, "設")
	}
	if got := string(trimIncompleteTrailingUTF8(full[:4])); got != "設" {
		t.Fatalf("4-byte cut = %q, want %q", got, "設")
	}
	if got := string(trimIncompleteTrailingUTF8(full)); got != "設計書" {
		t.Fatalf("full valid UTF-8 altered: %q", got)
	}
}

func TestParseHunkHeaderIgnoresTrailingContextTokens(t *testing.T) {
	oldStart, newStart := parseHunkHeader("@@ -42,5 +50,7 @@ func calc(x int) // -1 +2 -foo +bar")
	if oldStart != 42 || newStart != 50 {
		t.Fatalf("parseHunkHeader = (%d, %d), want (42, 50)", oldStart, newStart)
	}
	oldStart, newStart = parseHunkHeader("@@ -10,3 +12,4 @@ -flag +other")
	if oldStart != 10 || newStart != 12 {
		t.Fatalf("parseHunkHeader(-flag) = (%d, %d), want (10, 12)", oldStart, newStart)
	}
}

func TestParseUnifiedDiffQuotedPlusPlusPlusPath(t *testing.T) {
	diff := strings.Join([]string{
		`diff --git "a/dir/tab\tfile.go" "b/dir/tab\tfile.go"`,
		`index 1111111..2222222 100644`,
		`--- "a/dir/tab\tfile.go"`,
		`+++ "b/dir/tab\tfile.go"`,
		`@@ -1,2 +1,2 @@`,
		`-old`,
		`+new`,
	}, "\n")

	files := parseUnifiedDiff(diff)
	if len(files) != 1 {
		t.Fatalf("parseUnifiedDiff len = %d, want 1", len(files))
	}
	want := "dir/tab\tfile.go"
	if files[0].Path != want {
		t.Fatalf("Path = %q, want %q", files[0].Path, want)
	}
}
