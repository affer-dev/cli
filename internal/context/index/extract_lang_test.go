package index

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClampRoleUTF8AndASCII(t *testing.T) {
	// ASCII <= 84 bytes preserved verbatim.
	short := strings.Repeat("a", 84)
	if got := clampRole(short); got != short {
		t.Fatalf("clampRole(84 ASCII) = %q, want verbatim", got)
	}

	// Multi-byte UTF-8 straddling byte 81 (80 ASCII bytes + 3-byte CJK/em-dash/arrow runes).
	for _, s := range []string{
		strings.Repeat("a", 80) + "—日本語テスト",
		strings.Repeat("b", 79) + "→→→→",
		strings.Repeat("é", 50),
	} {
		got := clampRole(s)
		if !utf8.ValidString(got) {
			t.Fatalf("clampRole produced invalid UTF-8: %q", got)
		}
		if !strings.HasSuffix(got, "...") {
			t.Fatalf("clampRole(%q) = %q, want ... suffix", s, got)
		}
	}
}

func TestExtractTSJSLineNumbersAfterEscapedNewlineAndMultilineImports(t *testing.T) {
	src := strings.Join([]string{
		`import defaultExport, {`, // line 1
		`  Alpha,`,                // line 2
		`  Beta,`,                 // line 3
		`} from './utils'`,        // line 4
		`import type {`,           // line 5
		`  Widget,`,               // line 6
		`} from './types'`,        // line 7
		`export {`,                // line 8
		`  Helper,`,               // line 9
		`} from './reexport'`,     // line 10
		`// import { Ignored } from './commented'`, // line 11
		"const s = `line1\\",                       // line 12
		"line2`",                                   // line 13
		`export function targetFn() {}`,            // line 14
	}, "\n")

	entry := extractTSJS("src/app.ts", "ts", []byte(src))

	wantImports := []string{"./reexport", "./types", "./utils"}
	if !reflect.DeepEqual(entry.Imports, wantImports) {
		t.Fatalf("Imports = %#v, want %#v", entry.Imports, wantImports)
	}

	var found *Symbol
	for i := range entry.Symbols {
		if entry.Symbols[i].Name == "targetFn" {
			found = &entry.Symbols[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("targetFn symbol not found in %+v", entry.Symbols)
	}
	if found.Line != 14 {
		t.Fatalf("targetFn Line = %d, want 14 (escaped newline shifted line numbers)", found.Line)
	}
}

func TestExtractTSJSRegexQuotesAndMultilineTemplateLiterals(t *testing.T) {
	src := strings.Join([]string{
		`const re = /'/g;`,                           // line 1
		`const re2 = /"/g;`,                          // line 2
		"const tmpl = `line1",                        // line 3
		"function fake() {}",                         // line 4
		"line3`",                                     // line 5
		`import { x } from './after'`,                // line 6
		`export function afterRegex() { return x; }`, // line 7
	}, "\n")

	entry := extractTSJS("src/regex.ts", "ts", []byte(src))

	wantImports := []string{"./after"}
	if !reflect.DeepEqual(entry.Imports, wantImports) {
		t.Fatalf("Imports = %#v, want %#v", entry.Imports, wantImports)
	}

	var gotAfter *Symbol
	for i := range entry.Symbols {
		if entry.Symbols[i].Name == "fake" {
			t.Fatalf("fake symbol inside multiline template literal should be stripped: %+v", entry.Symbols)
		}
		if entry.Symbols[i].Name == "afterRegex" {
			gotAfter = &entry.Symbols[i]
		}
	}
	if gotAfter == nil {
		t.Fatalf("afterRegex symbol not found in %+v", entry.Symbols)
	}
	if gotAfter.Kind != "func" || gotAfter.Line != 7 {
		t.Fatalf("afterRegex = %+v, want {Name:afterRegex Kind:func Line:7}", *gotAfter)
	}
}

func TestExtractTSConstEnumAndBareImports(t *testing.T) {
	src := strings.Join([]string{
		`import './polyfill'`,                       // line 1
		`import "reflect-metadata";`,                // line 2
		`// import './ignored'`,                     // line 3
		`/* import './block-ignored' */`,            // line 4
		`export const enum Status { Active, Idle }`, // line 5
		`const enum LocalKind { A }`,                // line 6
	}, "\n")

	entry := extractTSJS("src/enums.ts", "ts", []byte(src))

	wantImports := []string{"./polyfill", "reflect-metadata"}
	if !reflect.DeepEqual(entry.Imports, wantImports) {
		t.Fatalf("Imports = %#v, want %#v", entry.Imports, wantImports)
	}

	wantSymbols := []Symbol{
		{Name: "Status", Kind: "enum", Line: 5},
		{Name: "LocalKind", Kind: "enum", Line: 6},
	}
	if !reflect.DeepEqual(entry.Symbols, wantSymbols) {
		t.Fatalf("Symbols = %+v, want %+v", entry.Symbols, wantSymbols)
	}
}

func TestExtractRustVisibilityQualifiedMods(t *testing.T) {
	src := strings.Join([]string{
		`pub(crate) mod engine;`,
		`pub(super) mod helpers;`,
		`pub(in crate::bar) mod internal_mod;`,
		`pub mod public_mod;`,
		`mod private_mod;`,
	}, "\n")

	entry := extractRust("src/lib.rs", []byte(src))

	wantImports := []string{
		"mod::engine",
		"mod::helpers",
		"mod::internal_mod",
		"mod::private_mod",
		"mod::public_mod",
	}
	if !reflect.DeepEqual(entry.Imports, wantImports) {
		t.Fatalf("Imports = %#v, want %#v", entry.Imports, wantImports)
	}
}
