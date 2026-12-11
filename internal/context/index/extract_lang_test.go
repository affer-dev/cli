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

func TestExtractPythonClassMethods(t *testing.T) {
	src := strings.Join([]string{
		`"""Service module."""`,         // line 1
		`import asyncio`,                // line 2
		``,                              // line 3
		`DEFAULT_LIMIT = 10`,            // line 4
		``,                              // line 5
		`def top_helper():`,             // line 6
		`    def inner_fn():`,           // line 7
		`        return 1`,              // line 8
		`    return inner_fn()`,         // line 9
		``,                              // line 10
		`@dataclass`,                    // line 11
		`class MyClass:`,                // line 12
		`    # comment inside class`,    // line 13
		`    @property`,                 // line 14
		`    def status(self):`,         // line 15
		`        return "ok"`,           // line 16
		``,                              // line 17
		`    @classmethod`,              // line 18
		`    def fetch(cls, url):`,      // line 19
		`        def nested_retry():`,   // line 20
		`            return url`,        // line 21
		`        return nested_retry()`, // line 22
		``,                              // line 23
		`    @staticmethod`,             // line 24
		`    @override`,                 // line 25
		`    async def run(task):`,      // line 26
		`        return task`,           // line 27
		``,                              // line 28
		`AFTER_CLASS = 42`,              // line 29
		``,                              // line 30
		`async def standalone_after():`, // line 31
		`    return AFTER_CLASS`,        // line 32
	}, "\n")

	entry := extractPython("pkg/service.py", []byte(src))

	wantSymbols := []Symbol{
		{Name: "DEFAULT_LIMIT", Kind: "const", Line: 4},
		{Name: "top_helper", Kind: "func", Line: 6},
		{Name: "MyClass", Kind: "class", Line: 12},
		{Name: "MyClass.status", Kind: "method", Line: 15},
		{Name: "MyClass.fetch", Kind: "method", Line: 19},
		{Name: "MyClass.run", Kind: "method", Line: 26},
		{Name: "AFTER_CLASS", Kind: "const", Line: 29},
		{Name: "standalone_after", Kind: "func", Line: 31},
	}
	if !reflect.DeepEqual(entry.Symbols, wantSymbols) {
		t.Fatalf("Symbols = %+v\nwant:     %+v", entry.Symbols, wantSymbols)
	}
	for _, r := range entry.Refs {
		if r == "fetch" || r == "run" || r == "status" {
			t.Fatalf("self-defined method %q should be excluded from Refs: %v", r, entry.Refs)
		}
	}
}

func TestExtractRustImplMethodsAndFreeFunctions(t *testing.T) {
	src := strings.Join([]string{
		`//! Engine module`,                    // line 1
		`pub struct Engine<T> {`,               // line 2
		`    inner: T,`,                        // line 3
		`}`,                                    // line 4
		``,                                     // line 5
		`impl<T> Engine<T> {`,                  // line 6
		`    pub fn new(inner: T) -> Self {`,   // line 7
		`        fn inner_helper() -> usize {`, // line 8
		`            if true { 1 } else { 2 }`, // line 9
		`        }`,                            // line 10
		`        let _ = inner_helper();`,      // line 11
		`        Self { inner }`,               // line 12
		`    }`,                                // line 13
		`    pub async fn run(&self) {`,        // line 14
		`        let f = || { 42 };`,           // line 15
		`        let _ = f();`,                 // line 16
		`    }`,                                // line 17
		`}`,                                    // line 18
		``,                                     // line 19
		`impl<T: Clone> core::fmt::Display for mymod::Engine<T> where T: Send {`, // line 20
		`    fn fmt(&self) -> usize {`,                                           // line 21
		`        0`,                                                              // line 22
		`    }`,                                                                  // line 23
		`}`,                                                                      // line 24
		``,                                                                       // line 25
		`unsafe impl Sync for Engine<u8> {`,                                      // line 26
		`    unsafe fn raw_ptr(&self) {}`,                                        // line 27
		`}`,                                                                      // line 28
		``,                                                                       // line 29
		`pub fn standalone_after() -> usize {`,                                   // line 30
		`    fn nested_in_free() {}`,                                             // line 31
		`    nested_in_free();`,                                                  // line 32
		`    1`,                                                                  // line 33
		`}`,                                                                      // line 34
	}, "\n")

	entry := extractRust("src/engine.rs", []byte(src))

	wantSymbols := []Symbol{
		{Name: "Engine", Kind: "struct", Line: 2},
		{Name: "Engine.new", Kind: "method", Line: 7},
		{Name: "Engine.run", Kind: "method", Line: 14},
		{Name: "Engine.fmt", Kind: "method", Line: 21},
		{Name: "Engine.raw_ptr", Kind: "method", Line: 27},
		{Name: "standalone_after", Kind: "func", Line: 30},
	}
	if !reflect.DeepEqual(entry.Symbols, wantSymbols) {
		t.Fatalf("Rust Symbols = %+v\nwant:          %+v", entry.Symbols, wantSymbols)
	}
	for _, r := range entry.Refs {
		if r == "new" || r == "run" || r == "fmt" || r == "raw_ptr" {
			t.Fatalf("self-defined Rust method %q should be excluded from Refs: %v", r, entry.Refs)
		}
	}
}

func TestExtractTSJSClassMethodsAndControlFlowFiltering(t *testing.T) {
	src := strings.Join([]string{
		`export class ApiClient {`,                              // line 1
		`  private count = 0;`,                                  // line 2
		`  constructor(private readonly base: string) {}`,       // line 3
		`  public async fetchData<T>(id: string): Promise<T> {`, // line 4
		`    if (id.length > 0) {`,                              // line 5
		`      for (let i = 0; i < 3; i++) {`,                   // line 6
		`        while (false) {}`,                              // line 7
		`      }`,                                               // line 8
		`    }`,                                                 // line 9
		`    function nestedHelper() { return id; }`,            // line 10
		`    try {`,                                             // line 11
		`      return nestedHelper() as unknown as T;`,          // line 12
		`    } catch (err) {`,                                   // line 13
		`      throw err;`,                                      // line 14
		`    }`,                                                 // line 15
		`  }`,                                                   // line 16
		`  static create(url: string) {`,                        // line 17
		`    return new ApiClient(url);`,                        // line 18
		`  }`,                                                   // line 19
		`  get total(): number { return this.count; }`,          // line 20
		`  set total(v: number) { this.count = v; }`,            // line 21
		`  protected override render() {}`,                      // line 22
		`}`,                                                     // line 23
		``,                                                      // line 24
		`export abstract class BaseWorker {`,                    // line 25
		`  abstract execute(job: string): void;`,                // line 26
		`}`,                                                     // line 27
		``,                                                      // line 28
		`export function standaloneHelper() { return 1; }`, // line 29
	}, "\n")

	entry := extractTSJS("src/client.ts", "ts", []byte(src))

	wantSymbols := []Symbol{
		{Name: "ApiClient", Kind: "class", Line: 1},
		{Name: "ApiClient.constructor", Kind: "method", Line: 3},
		{Name: "ApiClient.fetchData", Kind: "method", Line: 4},
		{Name: "ApiClient.create", Kind: "method", Line: 17},
		{Name: "ApiClient.total", Kind: "method", Line: 20},
		{Name: "ApiClient.total", Kind: "method", Line: 21},
		{Name: "ApiClient.render", Kind: "method", Line: 22},
		{Name: "BaseWorker", Kind: "class", Line: 25},
		{Name: "BaseWorker.execute", Kind: "method", Line: 26},
		{Name: "standaloneHelper", Kind: "func", Line: 29},
	}
	if !reflect.DeepEqual(entry.Symbols, wantSymbols) {
		t.Fatalf("TS Symbols = %+v\nwant:        %+v", entry.Symbols, wantSymbols)
	}
	for _, r := range entry.Refs {
		if r == "fetchData" || r == "create" || r == "render" || r == "execute" {
			t.Fatalf("self-defined TS method %q should be excluded from Refs: %v", r, entry.Refs)
		}
	}
}
