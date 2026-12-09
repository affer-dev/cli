package schema

import (
	"errors"
	"strings"
	"testing"
)

func TestJSONCNestingDepthGuard(t *testing.T) {
	// Exactly maxJSONCDepth nested arrays should succeed.
	okArr := strings.Repeat("[", maxJSONCDepth) + strings.Repeat("]", maxJSONCDepth)
	if _, err := ParseJSONC(okArr); err != nil {
		t.Fatalf("depth %d arrays should succeed, got: %v", maxJSONCDepth, err)
	}

	// Exceeding maxJSONCDepth in arrays returns *ParseError.
	badArr := strings.Repeat("[", maxJSONCDepth+1) + strings.Repeat("]", maxJSONCDepth+1)
	_, err := ParseJSONC(badArr)
	var pe *ParseError
	if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "nesting depth exceeds maximum") {
		t.Fatalf("depth %d arrays = %v, want *ParseError about nesting depth", maxJSONCDepth+1, err)
	}

	// Exceeding maxJSONCDepth in objects returns *ParseError.
	badObj := strings.Repeat(`{"a":`, maxJSONCDepth+1) + `1` + strings.Repeat(`}`, maxJSONCDepth+1)
	_, err = ParseJSONC(badObj)
	pe = nil
	if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "nesting depth exceeds maximum") {
		t.Fatalf("depth %d objects = %v, want *ParseError about nesting depth", maxJSONCDepth+1, err)
	}
}

func TestJSONCSurrogatePairs(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"valid pair", `"\uD83D\uDE00"`, "😀"},
		{"lone high at end", `"\uD800"`, "\uFFFD"},
		{"lone high then BMP", `"\uD800\u0041"`, "\uFFFDA"},
		{"chained high then valid pair", `"\uD800\uD83D\uDE00"`, "\uFFFD😀"},
		{"lone low", `"\uDC00"`, "\uFFFD"},
		{"two lone highs", `"\uD800\uD801"`, "\uFFFD\uFFFD"},
		{"lone high then plain char", `"\uD800Z"`, "\uFFFDZ"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, err := ParseJSONC(tc.in)
			if err != nil {
				t.Fatalf("ParseJSONC(%s): %v", tc.in, err)
			}
			if n.Kind != KindString || n.Str != tc.want {
				t.Fatalf("ParseJSONC(%s) = %q (%x), want %q (%x)", tc.in, n.Str, []byte(n.Str), tc.want, []byte(tc.want))
			}
		})
	}
}

func TestJSONCLiteralWordBoundaries(t *testing.T) {
	valid := []string{
		`[true, false, null]`,
		`{"a": true, "b": false, "c": null}`,
		`true`,
		`false`,
		`null`,
	}
	for _, in := range valid {
		if _, err := ParseJSONC(in); err != nil {
			t.Errorf("ParseJSONC(%q) unexpected error: %v", in, err)
		}
	}

	invalid := []string{
		`true1`,
		`true_x`,
		`[true1]`,
		`[true_x]`,
		`false0`,
		`null_1`,
		`{"a": null1}`,
	}
	for _, in := range invalid {
		_, err := ParseJSONC(in)
		var pe *ParseError
		if !errors.As(err, &pe) {
			t.Errorf("ParseJSONC(%q) = %v, want *ParseError", in, err)
		}
	}
}

func BenchmarkMatchWord(b *testing.B) {
	src := []rune("true,false,null")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		p := &jsoncParser{src: src, line: 1, col: 1}
		if !p.matchWord("true") {
			b.Fatal("expected true")
		}
		p.next() // ,
		if !p.matchWord("false") {
			b.Fatal("expected false")
		}
		p.next() // ,
		if !p.matchWord("null") {
			b.Fatal("expected null")
		}
	}
}
