package schema

import (
	"math"
	"strings"
	"testing"
)

func TestParseJSONCBasic(t *testing.T) {
	src := "\uFEFF{\n  // comment\n  \"a\": 1,\n  /* block */\n  \"b\": [1,2,,],\n}"
	src = strings.Replace(src, "[1,2,,]", "[1,2,]", 1)
	n, err := ParseJSONC(src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	v := n.ToValue().(map[string]any)
	if v["a"].(float64) != 1 {
		t.Errorf("a = %v", v["a"])
	}
	arr := v["b"].([]any)
	if len(arr) != 2 || arr[1].(float64) != 2 {
		t.Errorf("b = %v", arr)
	}
}

func TestParseJSONCErrorsHavePositions(t *testing.T) {
	src := "{\n  \"model\": \"x\",\n  \"bad\": @\n}"
	_, err := ParseJSONC(src)
	if err == nil {
		t.Fatal("expected error")
	}
	pe, ok := err.(*ParseError)
	if !ok {
		t.Fatalf("want ParseError, got %T", err)
	}
	if pe.Line != 3 {
		t.Errorf("line = %d, want 3 (%v)", pe.Line, pe)
	}
}

func TestParseJSONCTrailingCommaObject(t *testing.T) {
	if _, err := ParseJSONC(`{"a":1,}`); err != nil {
		t.Fatalf("trailing comma rejected: %v", err)
	}
	if _, err := ParseJSONC(`{"a":1 "b":2}`); err == nil {
		t.Fatal("missing comma accepted")
	}
}

func TestNumberParsing(t *testing.T) {
	cases := map[string]float64{
		`{"n": 0}`:      0,
		`{"n": -1.5}`:   -1.5,
		`{"n": 1.25e3}`: 1250,
		`{"n": -2e-2}`:  -0.02,
		`{"n": 42}`:     42,
	}
	for src, want := range cases {
		n, err := ParseJSONC(src)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		got := n.Props["n"].Num
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("%s: got %v want %v", src, got, want)
		}
	}
}

func TestCostMath(t *testing.T) {
	p := ModelPrice{Input: 3, Output: 15}
	u := Usage{Input: 1_000_000, Output: 1_000_000}
	want := 18.0
	if got := u.ComputeCost(p); math.Abs(got-want) > 1e-9 {
		t.Errorf("cost = %v want %v", got, want)
	}
	// cache fallbacks: CacheIn missing → Input*1.25, CacheOut missing → Input*0.10
	u2 := Usage{Input: 0, Output: 0, CacheCreation: 1_000_000, CacheRead: 1_000_000}
	want2 := 3*1.25 + 3*0.10
	if got := u2.ComputeCost(p); math.Abs(got-want2) > 1e-9 {
		t.Errorf("cache cost = %v want %v", got, want2)
	}
}

func TestUnknownPricingPreservesTokenAccounting(t *testing.T) {
	price := ModelPrice{Input: 3, Output: 15, PricingUnknown: true}
	usage := Usage{Input: 100, Output: 50, CacheRead: 40, CacheCreation: 20, PricingUnknown: true}
	if got := usage.ComputeCost(price); got != 0 {
		t.Fatalf("unverified pricing contributed %v to the known cost", got)
	}
	if got := usage.ContextTokens(); got != 160 {
		t.Fatalf("context tokens = %d, want 160", got)
	}
	if got := usage.ComputeCost(ModelPrice{}); got != 0 {
		t.Fatalf("verified free model cost = %v", got)
	}
}

func TestCacheHitRateAndSavings(t *testing.T) {
	u := Usage{Input: 300, CacheRead: 700}
	if got := u.CacheHitRate(); math.Abs(got-0.7) > 1e-9 {
		t.Errorf("hit rate = %v want 0.7", got)
	}
	if got := u.CacheHitPercent(); got != 70 {
		t.Errorf("hit percent = %d want 70", got)
	}
	if got := (Usage{}).CacheHitRate(); got != 0 {
		t.Errorf("empty usage hit rate = %v want 0", got)
	}

	price := ModelPrice{Input: 3, CacheOut: 0.3}
	big := Usage{CacheRead: 700_000}
	want := 700_000 * (3.0 - 0.3) / 1e6
	if got := big.CacheSavings(price); math.Abs(got-want) > 1e-9 {
		t.Errorf("savings = %v want %v", got, want)
	}
	// A missing cache-read price falls back to a tenth of the input rate.
	if got := big.CacheSavings(ModelPrice{Input: 3}); math.Abs(got-want) > 1e-9 {
		t.Errorf("fallback savings = %v want %v", got, want)
	}
	if got := big.CacheSavings(ModelPrice{Input: 3, PricingUnknown: true}); got != 0 {
		t.Errorf("unknown pricing claimed %v in savings", got)
	}
	if got := (Usage{}).CacheSavings(price); got != 0 {
		t.Errorf("no cache reads claimed %v in savings", got)
	}
}

func TestForbiddenKeys(t *testing.T) {
	for _, k := range []string{"__proto__", "prototype", "constructor"} {
		if !IsForbiddenKey(k) {
			t.Errorf("%s not rejected", k)
		}
	}
	if IsForbiddenKey("model") {
		t.Error("model wrongly rejected")
	}
}

func TestJSONCEdgeCases(t *testing.T) {
	// Surrogate pair decoding (\uD83D\uDE00 -> U+1F600)
	n, err := ParseJSONC(`{"emoji":"\uD83D\uDE00"}`)
	if err != nil {
		t.Fatalf("surrogate pair parse: %v", err)
	}
	if got := n.Props["emoji"].Str; got != "😀" {
		t.Errorf("emoji = %q, want 😀", got)
	}

	// Unterminated block comment, invalid numbers, unescaped control chars must error.
	bad := []string{
		`{"a": 1} /* open`,
		`{"a": 01}`,
		`{"a": 1.}`,
		`{"a": 1e}`,
		"{\"a\": \"line\nbreak\"}",
	}
	for _, s := range bad {
		if _, err := ParseJSONC(s); err == nil {
			t.Errorf("expected error for %q", s)
		}
	}
}
