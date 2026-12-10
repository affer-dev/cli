package tui

import (
	"testing"
)

type countingCatalogController struct {
	Controller
	customCmds []string
	calls      int
}

func (c *countingCatalogController) CustomCommands() []string {
	c.calls++
	return c.customCmds
}

func TestClosestCommandCallsCatalogOnce(t *testing.T) {
	ctrl := &countingCatalogController{
		customCmds: []string{"deploy-prod", "release-notes"},
	}

	// Query that misses edit-distance limit and exercises the FuzzyMatchScore fallback.
	got := ClosestCommand(ctrl, "dprd")
	if got != "deploy-prod" {
		t.Fatalf("ClosestCommand(dprd) = %q, want deploy-prod", got)
	}
	if ctrl.calls != 1 {
		t.Fatalf("Catalog/CustomCommands called %d times, want 1", ctrl.calls)
	}

	// Query that misses both passes still calls Catalog only once.
	ctrl.calls = 0
	if got := ClosestCommand(ctrl, "zzzzzzzzzzzz"); got != "" {
		t.Fatalf("ClosestCommand(zzzzzzzzzzzz) = %q, want empty", got)
	}
	if ctrl.calls != 1 {
		t.Fatalf("Catalog/CustomCommands called %d times on miss, want 1", ctrl.calls)
	}
}

func TestClosestCommandRuneAccurateThresholds(t *testing.T) {
	// 1-rune multi-byte input (3 bytes): must NOT trigger fuzzy fallback (>= 2 runes required).
	ctrl1 := &countingCatalogController{
		customCmds: []string{"あいうえお"},
	}
	if got := ClosestCommand(ctrl1, "あ"); got != "" {
		t.Fatalf("ClosestCommand(1-rune multi-byte) = %q, want empty", got)
	}

	// 2-rune multi-byte input (6 bytes): editDistance("あい", "あうおか") == 3 and not a fuzzy subsequence.
	// With rune threshold (2 < 6 -> limit 2), it must NOT match; byte len(q)==6 previously raised limit to 3.
	ctrl2 := &countingCatalogController{
		customCmds: []string{"あうおか"},
	}
	if got := ClosestCommand(ctrl2, "あい"); got != "" {
		t.Fatalf("ClosestCommand(2-rune multi-byte) = %q, want empty", got)
	}
}

func TestClosestCommandTypoAndExactBehavior(t *testing.T) {
	if got := ClosestCommand(nil, "hepl"); got != "help" {
		t.Fatalf("ClosestCommand(hepl) = %q, want help", got)
	}
	if got := ClosestCommand(nil, "/models"); got != "models" {
		t.Fatalf("ClosestCommand(/models) = %q, want models", got)
	}
	if got := ClosestCommand(nil, "   "); got != "" {
		t.Fatalf("ClosestCommand(blank) = %q, want empty", got)
	}
}

func BenchmarkClosestCommand(b *testing.B) {
	ctrl := &countingCatalogController{
		customCmds: []string{
			"deploy-staging", "deploy-prod", "release-notes", "sync-docs",
			"run-smoke", "check-lint", "format-all", "review-pr",
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ClosestCommand(ctrl, "dprd")
	}
}
