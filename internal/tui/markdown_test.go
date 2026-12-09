package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestSplitTableCellsMultiBacktickAndEscapedPipe(t *testing.T) {
	cells, ok := splitTableCells("| ``a | b`` | c \\| d | ```x | `` | y``` |")
	if !ok {
		t.Fatalf("expected splitTableCells to succeed")
	}
	want := []string{"``a | b``", "c | d", "```x | `` | y```"}
	if len(cells) != len(want) {
		t.Fatalf("got %d cells %q, want %d %q", len(cells), cells, len(want), want)
	}
	for i := range want {
		if cells[i] != want[i] {
			t.Errorf("cell[%d] = %q, want %q", i, cells[i], want[i])
		}
	}

	// Unmatched backtick must not swallow subsequent table pipes.
	cells2, ok := splitTableCells("| `unmatched | next |")
	if !ok {
		t.Fatalf("expected splitTableCells to succeed for unmatched backtick")
	}
	if len(cells2) != 2 || cells2[0] != "`unmatched" || cells2[1] != "next" {
		t.Fatalf("unmatched backtick split = %q, want [`unmatched next]", cells2)
	}
}

func TestParseInlineMultiBacktickCodeSpans(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantText string
		wantKind spanKind
	}{
		{
			name:     "triple backticks with inner double backticks",
			in:       "```a `` b```",
			wantText: "a `` b",
			wantKind: spanCode,
		},
		{
			name:     "commonmark single space trim around inner backticks",
			in:       "`` `foo` ``",
			wantText: "`foo`",
			wantKind: spanCode,
		},
		{
			name:     "all-space multi-backtick span preserved",
			in:       "``   ``",
			wantText: "   ",
			wantKind: spanCode,
		},
		{
			name:     "unmatched triple backticks stay plain",
			in:       "```not closed",
			wantText: "```not closed",
			wantKind: spanPlain,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spans := parseInlineSpans(tc.in)
			if len(spans) != 1 {
				t.Fatalf("parseInlineSpans(%q) = %+v, want 1 span", tc.in, spans)
			}
			if spans[0].kind != tc.wantKind || spans[0].text != tc.wantText {
				t.Errorf("got {%q, kind=%d}, want {%q, kind=%d}", spans[0].text, spans[0].kind, tc.wantText, tc.wantKind)
			}
		})
	}
}

func TestParseInlineBalancedLinks(t *testing.T) {
	spans := parseInlineSpans("[Go](https://en.wikipedia.org/wiki/Go_(programming_language))")
	if len(spans) != 2 {
		t.Fatalf("got %+v, want 2 spans (link + url)", spans)
	}
	if spans[0].kind != spanLink || spans[0].text != "Go" {
		t.Errorf("label span = %+v, want link 'Go'", spans[0])
	}
	wantURL := " (https://en.wikipedia.org/wiki/Go_(programming_language))"
	if spans[1].kind != spanDim || spans[1].text != wantURL {
		t.Errorf("url span = %+v, want dim %q", spans[1], wantURL)
	}

	nested := parseInlineSpans("[foo [bar]](https://example.com)")
	if len(nested) != 2 {
		t.Fatalf("nested label got %+v, want 2 spans", nested)
	}
	if nested[0].kind != spanLink || nested[0].text != "foo [bar]" {
		t.Errorf("nested label span = %+v, want link 'foo [bar]'", nested[0])
	}
	if nested[1].kind != spanDim || nested[1].text != " (https://example.com)" {
		t.Errorf("nested url span = %+v, want dim ' (https://example.com)'", nested[1])
	}

	// Unbalanced URL parentheses must be rejected cleanly without panicking.
	unbal := parseInlineSpans("[Go](https://example.com/a_(b)")
	for _, sp := range unbal {
		if sp.kind == spanLink {
			t.Fatalf("unbalanced URL should not parse as link, got %+v", unbal)
		}
	}
}

func TestNarrowTerminalTableStaysWithinWidth(t *testing.T) {
	md := strings.Join([]string{
		"| Col1 | Col2 | Col3 | Col4 | Col5 |",
		"| --- | --- | --- | --- | --- |",
		"| alpha | beta | gamma | delta | epsilon |",
	}, "\n")

	th := Theme{NoColor: true}
	const width = 24
	rendered := renderMarkdown(md, th, width)
	if rendered == "" {
		t.Fatalf("expected non-empty rendered table")
	}
	for i, line := range strings.Split(rendered, "\n") {
		if w := ansi.StringWidth(line); w > width {
			t.Errorf("line %d exceeds width %d (got %d): %q", i, width, w, line)
		}
	}
}

func TestMarkdownUTF8WordBoundaryEmphasis(t *testing.T) {
	// Accented letter before '_' must not be treated as a word boundary.
	spans := parseInlineWithBold("café_bar_baz", false)
	for _, sp := range spans {
		if sp.kind == spanItalic || sp.kind == spanBold || sp.kind == spanBoldItalic {
			t.Fatalf("café_bar_baz falsely emphasized: %+v", spans)
		}
	}

	// Multi-byte punctuation after closing '_' / '__' must be treated as a word boundary.
	cases := []struct {
		in       string
		wantKind spanKind
		wantText string
	}{
		{"_italic_—", spanItalic, "italic"},
		{"_italic_”", spanItalic, "italic"},
		{"__bold__、", spanBold, "bold"},
	}
	for _, tc := range cases {
		got := parseInlineWithBold(tc.in, false)
		found := false
		for _, sp := range got {
			if sp.kind == tc.wantKind && sp.text == tc.wantText {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("parseInline(%q) = %+v, missing span(%v, %q)", tc.in, got, tc.wantKind, tc.wantText)
		}
	}
}

func TestMarkdownClosingMarkersSkipInlineCodeSpans(t *testing.T) {
	t.Run("bold with code containing **", func(t *testing.T) {
		spans := parseInlineWithBold("**use `a**b` here**", false)
		foundCode := false
		for _, sp := range spans {
			if sp.kind == spanBoldCode && sp.text == "a**b" {
				foundCode = true
			}
		}
		if !foundCode {
			t.Fatalf("expected spanBoldCode 'a**b', got %+v", spans)
		}
	})

	t.Run("bold-italic with code containing ***", func(t *testing.T) {
		spans := parseInlineWithBold("***a `b***c` d***", false)
		if len(spans) != 1 || spans[0].kind != spanBoldItalic || spans[0].text != "a `b***c` d" {
			t.Fatalf("unexpected bold-italic spans: %+v", spans)
		}
	})

	t.Run("strikethrough with code containing ~~", func(t *testing.T) {
		spans := parseInlineWithBold("~~old `a~~b` new~~", false)
		if len(spans) != 1 || spans[0].kind != spanStrike || spans[0].text != "old `a~~b` new" {
			t.Fatalf("unexpected strikethrough spans: %+v", spans)
		}
	})
}

func TestSplitTableCellsEscapedBackslashBeforePipe(t *testing.T) {
	cells, ok := splitTableCells(`| a \\| b |`)
	if !ok || len(cells) != 2 || cells[0] != `a \\` || cells[1] != "b" {
		t.Fatalf(`splitTableCells("| a \\\\| b |") = (%#v, %v), want (["a \\\\" "b"], true)`, cells, ok)
	}

	single, ok := splitTableCells(`| a \| b |`)
	if !ok || len(single) != 1 || single[0] != "a | b" {
		t.Fatalf(`splitTableCells("| a \\| b |") = (%#v, %v), want (["a | b"], true)`, single, ok)
	}
}
