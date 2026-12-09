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
