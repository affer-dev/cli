package tui

import (
	"math"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

// cacheStub satisfies Controller through the embedded nil interface; the
// usage commands only assert the optional CacheController capability.
type cacheStub struct {
	Controller
	hit   float64
	saved float64
}

func (s cacheStub) CacheStats() (float64, float64) { return s.hit, s.saved }

func TestCacheHitSuffix(t *testing.T) {
	if got := cacheHitSuffix(cacheStub{hit: 0.7}, 0); got != "" {
		t.Fatalf("a session without cache reads produced %q", got)
	}
	if got, want := cacheHitSuffix(cacheStub{hit: 0.71, saved: 0.082}, 30_200), "  (71% hit, saved $0.0820)"; got != want {
		t.Fatalf("cache suffix = %q want %q", got, want)
	}
	if got, want := cacheHitSuffix(cacheStub{hit: 0.505}, 100), "  (51% hit)"; got != want {
		t.Fatalf("unpriced cache suffix = %q want %q", got, want)
	}
	if got := cacheHitSuffix(struct{ Controller }{}, 100); got != "" {
		t.Fatalf("a controller without cache accounting produced %q", got)
	}
}

func TestAppCacheStatsUsesCatalogPrice(t *testing.T) {
	app, _ := newTestApp(t)
	app.mu.Lock()
	app.inTok, app.cacheTok, app.modelRef = 300_000, 700_000, "gemini/gemini-4-neon"
	app.mu.Unlock()
	app.catalogMu.Lock()
	app.catalog["gemini/gemini-4-neon"] = schema.ModelPrice{Input: 1.5, CacheOut: 0.075}
	app.catalogMu.Unlock()

	hit, saved := app.CacheStats()
	if math.Abs(hit-0.7) > 1e-9 {
		t.Fatalf("hit rate = %v want 0.7", hit)
	}
	if want := 700_000 * (1.5 - 0.075) / 1e6; math.Abs(saved-want) > 1e-9 {
		t.Fatalf("savings = %v want %v", saved, want)
	}

	// Unknown pricing must not invent a saving.
	app.catalogMu.Lock()
	app.catalog["gemini/gemini-4-neon"] = schema.ModelPrice{PricingUnknown: true}
	app.catalogMu.Unlock()
	if _, saved := app.CacheStats(); saved != 0 {
		t.Fatalf("unknown pricing claimed %v in savings", saved)
	}
}
