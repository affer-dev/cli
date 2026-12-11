package tools

import (
	"fmt"
	"strings"
	"testing"
)

func TestClosestContextDistinctiveAnchorOverBoilerplate(t *testing.T) {
	var b strings.Builder
	b.WriteString("package demo\n\n")
	b.WriteString("func early() error {\n")
	b.WriteString("\terr := stepOne()\n")
	b.WriteString("\tif err != nil {\n") // line 5
	b.WriteString("\t\treturn err\n")
	b.WriteString("\t}\n")
	b.WriteString("\treturn nil\n")
	b.WriteString("}\n")
	for i := 10; i < 48; i++ {
		fmt.Fprintf(&b, "// filler line %d\n", i)
	}
	b.WriteString("func targetHandler() error {\n")                                       // line 48
	b.WriteString("\tif err != nil {\n")                                                  // line 49
	b.WriteString("\t\treturn fmt.Errorf(\"reconcileLedgerSnapshot failed: %w\", err)\n") // line 50
	b.WriteString("\t}\n")                                                                // line 51
	b.WriteString("\treturn nil\n")                                                       // line 52
	b.WriteString("}\n")

	needle := "if err != nil {\n\treturn fmt.Errorf(\"reconcileLedgerSnapshot failed: %w\", err)\n}"
	got := closestContext(b.String(), needle)
	if !strings.Contains(got, "near line 50") {
		t.Fatalf("expected match near line 50, got:\n%s", got)
	}
	if !strings.Contains(got, "reconcileLedgerSnapshot") {
		t.Fatalf("expected distinctive anchor line in context, got:\n%s", got)
	}
}

func TestClosestContextSingleLineFuzzyAndEmpty(t *testing.T) {
	text := "alpha := 1\ncalculateRevenueTotal(items)\nomega := 2\n"

	// Single-line misspelled identifier still matches via bigram similarity.
	got := closestContext(text, "calculateRevenuTotal(items)")
	if !strings.Contains(got, "near line 2") {
		t.Fatalf("expected fuzzy match near line 2, got:\n%s", got)
	}

	// Empty and whitespace-only needles return empty string.
	if got := closestContext(text, ""); got != "" {
		t.Fatalf("empty needle = %q, want empty", got)
	}
	if got := closestContext(text, "   \n\t\r\n  "); got != "" {
		t.Fatalf("whitespace needle = %q, want empty", got)
	}
}

func TestClosestContextCRLFAndBareCR(t *testing.T) {
	crlfText := "first()\r\nsecondUniqueSymbol()\r\nthird()\r\n"
	if got := closestContext(crlfText, "secondUniqueSymbol()\r\n"); !strings.Contains(got, "near line 2") {
		t.Fatalf("CRLF match failed:\n%s", got)
	}

	crText := "first()\rsecondUniqueSymbol()\rthird()\r"
	if got := closestContext(crText, "first()\rsecondUniqueSymbol()"); !strings.Contains(got, "near line 2") {
		t.Fatalf("bare CR match failed:\n%s", got)
	}
}

func TestClosestContextWidenedWindowAndWording(t *testing.T) {
	var lines []string
	for i := 1; i <= 15; i++ {
		if i == 8 {
			lines = append(lines, "func computeMonthlyRevenue(items []Item) int {")
		} else {
			lines = append(lines, fmt.Sprintf("// context line %02d", i))
		}
	}
	got := closestContext(strings.Join(lines, "\n")+"\n", "func computeMonthlyRevenu(items []Item) int {")
	if !strings.Contains(got, "Closest context near line 8 (copy exact lines below without line-number prefixes):") {
		t.Fatalf("unexpected header wording:\n%s", got)
	}
	if strings.Contains(got, "re-read before retrying") {
		t.Fatalf("unexpected redundant re-read nudge:\n%s", got)
	}
	for _, want := range []string{"4\t// context line 04", "8\tfunc computeMonthlyRevenue", "12\t// context line 12"} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected widened ±4 context line %q, got:\n%s", want, got)
		}
	}
}
