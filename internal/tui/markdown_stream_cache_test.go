package tui

import (
	"fmt"
	"strings"
	"testing"
)

func buildStreamingMarkdownFixture() string {
	var b strings.Builder
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&b, "## Section %d\n\n", i+1)
		fmt.Fprintf(&b, "Paragraph %d explains **bold**, *italic*, and `inline` code across a realistic multi-sentence block.\n\n", i+1)
		fmt.Fprintf(&b, "- Item %d.1 with `code`\n- Item %d.2 with details\n\n", i+1, i+1)
	}
	b.WriteString("```go\npackage main\n\n")
	for i := 0; i < 150; i++ {
		if i > 0 && i%15 == 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "func step%03d(x int) int { return x + %d }\n", i, i)
	}
	b.WriteString("```\n\nFinal summary paragraph.")
	return b.String()
}

func BenchmarkRenderAssistantTextCachedStreaming(b *testing.B) {
	full := buildStreamingMarkdownFixture()
	theme := GetTheme("affer")
	const width = 100

	// Build 120 streaming checkpoints across the message (including inside the 150-line code fence).
	const steps = 120
	checkpoints := make([]string, 0, steps)
	for i := 1; i <= steps; i++ {
		end := len(full) * i / steps
		checkpoints = append(checkpoints, full[:end])
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache := NewRenderCache()
		for _, chunk := range checkpoints {
			out := renderAssistantTextCached(0, chunk, theme, width, cache)
			if out == "" {
				b.Fatal("empty rendered output")
			}
		}
	}
}

func TestRenderAssistantTextCachedStreamingEquivalence(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{
			name: "multi_paragraph_headings_lists_tables",
			text: "# Title\n\nFirst paragraph with **bold** and *italic*.\n\n## Details\n\n- Bullet one\n- Bullet two\n\n| Col A | Col B |\n| --- | --- |\n| 1 | 2 |\n| 3 | 4 |\n\nFinal note.",
		},
		{
			name: "fenced_code_with_blank_lines",
			text: "Intro paragraph.\n\n```go\npackage demo\n\nfunc A() {\n\tprintln(\"hi\")\n}\n\nfunc B() {}\n```\n\nAfter fence paragraph.",
		},
		{
			name: "four_backtick_fence_and_inline_triple_backticks",
			text: "Use ```` ``` ```` inline triple backticks carefully.\n\n````markdown\nNested fence example:\n\n```go\nfmt.Println(1)\n```\n\nStill inside 4-backtick fence!\n````\n\nDone.",
		},
		{
			name: "tilde_fence_with_blank_lines",
			text: "Before tilde.\n\n~~~python\ndef f():\n    x = 1\n\n    return x\n~~~\n\nAfter tilde.",
		},
		{
			name: "crlf_input_with_blank_lines_and_fence",
			text: "First CRLF para.\r\n\r\n```sh\r\necho hi\r\n\r\necho bye\r\n```\r\n\r\nSecond CRLF para.\r\n",
		},
		{
			name: "leading_and_multiple_blank_lines",
			text: "\n\n\nLeading blanks.\n\n\n\nMiddle.\n   \nEnd.",
		},
	}

	themes := []Theme{
		GetTheme("affer"),
		func() Theme { th := GetTheme("affer"); th.NoColor = true; return th }(),
	}

	for ti, theme := range themes {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("theme%d_%s", ti, tc.name), func(t *testing.T) {
				// 1. Character-by-character streaming.
				cache := NewRenderCache()
				for i := 1; i <= len(tc.text); i++ {
					prefix := tc.text[:i]
					got := renderAssistantTextCached(0, prefix, theme, 80, cache)
					want := renderAssistantText(prefix, theme, 80)
					if got != want {
						t.Fatalf("char-by-char mismatch at byte %d (prefix=%q)\ngot:  %q\nwant: %q", i, prefix, got, want)
					}
				}
				// 2. Chunk-by-chunk (stride 7) streaming.
				cache2 := NewRenderCache()
				for i := 7; i < len(tc.text); i += 7 {
					prefix := tc.text[:i]
					got := renderAssistantTextCached(0, prefix, theme, 80, cache2)
					want := renderAssistantText(prefix, theme, 80)
					if got != want {
						t.Fatalf("chunk mismatch at byte %d\ngot:  %q\nwant: %q", i, got, want)
					}
				}
				if got, want := renderAssistantTextCached(0, tc.text, theme, 80, cache2), renderAssistantText(tc.text, theme, 80); got != want {
					t.Fatalf("final chunk mismatch\ngot:  %q\nwant: %q", got, want)
				}
			})
		}
	}
}
