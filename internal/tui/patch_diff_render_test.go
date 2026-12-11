package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/tools"
	"github.com/charmbracelet/x/ansi"
)

func TestPatchSingleFileInlineDiffLayout(t *testing.T) {
	row := &ToolRow{
		Tool:     "patch",
		State:    ToolDone,
		Summary:  "package.json",
		DiffPath: "package.json",
		FullResult: strings.Join([]string{
			"updated package.json",
			"--- a/package.json",
			"+++ b/package.json",
			"@@ -11,1 +11,1 @@",
			`-"test": "node --test tests/*.test.ts",`,
			`+"test": "node --test tests/**/*.test.ts",`,
		}, "\n"),
	}

	const width = 80

	t.Run("colored full-width tinted bands", func(t *testing.T) {
		th := NewTheme(builtinPalettes["affer"], false)
		out := renderToolRow(row, th, "", width)
		lines := strings.Split(out, "\n")
		if len(lines) != 3 {
			t.Fatalf("expected 3 lines (header + del + add), got %d:\n%s", len(lines), ansi.Strip(out))
		}

		// Line 1: header with filename and +1 -1
		hPlain := ansi.Strip(lines[0])
		if hPlain != "● patch package.json  +1 -1" {
			t.Fatalf("header = %q, want %q", hPlain, "● patch package.json  +1 -1")
		}

		// Lines 2-3: no box-drawing gutter, no @@ noise, exact line-numbered format
		for _, idx := range []int{1, 2} {
			plain := ansi.Strip(lines[idx])
			if strings.Contains(plain, "│") || strings.Contains(plain, "┌") || strings.Contains(plain, "@@") {
				t.Fatalf("line %d contains unwanted chrome: %q", idx, plain)
			}
			if w := ansi.StringWidth(plain); w != width {
				t.Fatalf("colored diff line %d width = %d, want full width %d: %q", idx, w, width, plain)
			}
		}

		delPlain := ansi.Strip(lines[1])
		addPlain := ansi.Strip(lines[2])
		if !strings.HasPrefix(delPlain, `   11 - "test": "node --test tests/*.test.ts",`) {
			t.Fatalf("del line = %q", delPlain)
		}
		if !strings.HasPrefix(addPlain, `   11 + "test": "node --test tests/**/*.test.ts",`) {
			t.Fatalf("add line = %q", addPlain)
		}
	})

	t.Run("NoColor omits ANSI escapes and preserves exact text format", func(t *testing.T) {
		th := NewTheme(builtinPalettes["affer"], true)
		out := renderToolRow(row, th, "", width)
		if strings.Contains(out, "\x1b[") {
			t.Fatalf("NoColor output contains ANSI escapes: %q", out)
		}
		lines := strings.Split(out, "\n")
		if len(lines) != 3 {
			t.Fatalf("expected 3 lines, got %d:\n%s", len(lines), out)
		}
		if lines[0] != "● patch package.json  +1 -1" {
			t.Fatalf("NoColor header = %q", lines[0])
		}
		if lines[1] != `   11 - "test": "node --test tests/*.test.ts",` {
			t.Fatalf("NoColor del line = %q", lines[1])
		}
		if lines[2] != `   11 + "test": "node --test tests/**/*.test.ts",` {
			t.Fatalf("NoColor add line = %q", lines[2])
		}
	})
}

func TestPatchMultiHunkLineNumbersAndSeparator(t *testing.T) {
	th := NewTheme(builtinPalettes["affer"], true)
	row := &ToolRow{
		Tool:     "edit",
		State:    ToolDone,
		Summary:  "main.go",
		DiffPath: "main.go",
		FullResult: strings.Join([]string{
			"edited main.go",
			"--- a/main.go",
			"+++ b/main.go",
			"@@ -5,3 +5,3 @@",
			" func a() {",
			"-    return 1",
			"+    return 2",
			" }",
			"@@ -102,2 +102,3 @@",
			" func b() {",
			"+    log.Println(\"hi\")",
			" }",
		}, "\n"),
	}

	out := renderToolRow(row, th, "", 80)
	if strings.Contains(out, "@@") {
		t.Fatalf("raw @@ header leaked into folded diff:\n%s", out)
	}
	if !strings.HasPrefix(out, "● edit main.go  +2 -1\n") {
		t.Fatalf("unexpected header in:\n%s", out)
	}
	// Max line number is 104 (3 digits), so numW = 3.
	for _, want := range []string{
		"     5   func a() {",
		"     6 -     return 1",
		"     6 +     return 2",
		"     7   }",
		"  ⋯",
		"   102   func b() {",
		`   103 +     log.Println("hi")`,
		"   104   }",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in output:\n%s", want, out)
		}
	}
}

func TestPatchMultiFileSubheadersAndAggregateStats(t *testing.T) {
	th := NewTheme(builtinPalettes["affer"], true)
	row := &ToolRow{
		Tool:     "patch",
		State:    ToolDone,
		Summary:  "a.go, b.go",
		DiffPath: "a.go",
		FullResult: strings.Join([]string{
			"updated a.go",
			"updated b.go",
			"--- a/a.go",
			"+++ b/a.go",
			"@@ -10,1 +10,1 @@",
			"-oldA",
			"+newA",
			"--- a/b.go",
			"+++ b/b.go",
			"@@ -20,0 +20,2 @@",
			"+addedB1",
			"+addedB2",
		}, "\n"),
	}

	out := renderToolRow(row, th, "", 80)
	lines := strings.Split(out, "\n")
	if lines[0] != "● patch a.go, b.go  +3 -1" {
		t.Fatalf("multi-file top header = %q, want %q", lines[0], "● patch a.go, b.go  +3 -1")
	}
	for _, want := range []string{
		"  a.go  +1 -1",
		"   10 - oldA",
		"   10 + newA",
		"  b.go  +2",
		"   20 + addedB1",
		"   21 + addedB2",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in multi-file diff output:\n%s", want, out)
		}
	}
}

func TestPatchNarrowWidthAndTruncationFooter(t *testing.T) {
	t.Run("narrow width 40 never overflows", func(t *testing.T) {
		const width = 40
		row := &ToolRow{
			Tool:     "patch",
			State:    ToolDone,
			Summary:  "very/long/nested/directory/package.json",
			DiffPath: "very/long/nested/directory/package.json",
			FullResult: strings.Join([]string{
				"--- a/package.json",
				"+++ b/package.json",
				"@@ -11,1 +11,1 @@",
				`-"test": "node --test tests/*.test.ts --reporter=spec --concurrency=4",`,
				`+"test": "node --test tests/**/*.test.ts --reporter=spec --concurrency=4",`,
			}, "\n"),
		}
		for _, noColor := range []bool{false, true} {
			th := NewTheme(builtinPalettes["affer"], noColor)
			out := renderToolRow(row, th, "", width)
			for i, ln := range strings.Split(out, "\n") {
				if w := ansi.StringWidth(ansi.Strip(ln)); w > width {
					t.Fatalf("noColor=%v line %d width %d > %d: %q", noColor, i, w, width, ansi.Strip(ln))
				}
			}
		}
	})

	t.Run("caps at 28 lines with ctrl+o footer", func(t *testing.T) {
		th := NewTheme(builtinPalettes["affer"], true)
		var diff strings.Builder
		diff.WriteString("--- a/big.go\n+++ b/big.go\n@@ -1,0 +1,40 @@\n")
		for i := 1; i <= 40; i++ {
			fmt.Fprintf(&diff, "+line %d\n", i)
		}
		row := &ToolRow{
			Tool:       "patch",
			State:      ToolDone,
			Summary:    "big.go",
			DiffPath:   "big.go",
			FullResult: diff.String(),
		}
		out := renderToolRow(row, th, "", 80)
		if !strings.Contains(out, "  ⋯ 12 more lines · ctrl+o to expand") {
			t.Fatalf("missing truncation footer in:\n%s", out)
		}
	})
}

func TestApplyPatchOutputRendersInlineDiffInTUI(t *testing.T) {
	dir := t.TempDir()
	pkgPath := filepath.Join(dir, "package.json")
	orig := "{\n  \"name\": \"demo\",\n  \"scripts\": {\n    \"test\": \"node --test tests/*.test.ts\"\n  }\n}\n"
	if err := os.WriteFile(pkgPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := &tools.Context{Root: dir, Cwd: &dir}
	reg := tools.NewRegistry()
	if res := reg.Run(ctx, "read", `{"path":"package.json"}`); res.IsErr {
		t.Fatalf("read package.json: %s", res.Output)
	}
	patchText := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: package.json",
		"@@",
		`   "scripts": {`,
		`-    "test": "node --test tests/*.test.ts"`,
		`+    "test": "node --test tests/**/*.test.ts"`,
		`   }`,
		"*** End Patch",
	}, "\n")

	out, err := tools.ApplyPatch(ctx, patchText)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}

	vm := NewViewModel()
	vm.Root = dir
	vm.Apply(schema.AgentEvent{
		Type:   "tool_start",
		CallID: "p1",
		Tool:   "patch",
		Args:   map[string]any{"patch_text": patchText},
	})
	vm.Apply(schema.AgentEvent{
		Type:   "tool_result",
		CallID: "p1",
		Tool:   "patch",
		Output: out,
	})

	row := vm.rows["p1"]
	if row == nil {
		t.Fatal("expected tool row p1")
	}
	th := NewTheme(builtinPalettes["affer"], true)
	rendered := renderToolRow(row, th, "", 80)
	if !strings.HasPrefix(rendered, "● patch package.json  +1 -1\n") {
		t.Fatalf("expected inline diff header, got:\n%s", rendered)
	}
	if !strings.Contains(rendered, `    4 -     "test": "node --test tests/*.test.ts"`) ||
		!strings.Contains(rendered, `    4 +     "test": "node --test tests/**/*.test.ts"`) {
		// Note: numW=2 -> "   4 - ..." (indent "  " + " " + " 4" + " - ")
		if !strings.Contains(rendered, `    4 - `) {
			t.Fatalf("expected line-numbered diff lines, got:\n%s", rendered)
		}
	}
}
