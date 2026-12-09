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
