package index

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/paths"
)

func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRepoMapFixtureRankingBudgetAndCache(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()

	writeFixtureFile(t, filepath.Join(root, "go.mod"), "module example.com/demo\n\ngo 1.24\n")
	writeFixtureFile(t, filepath.Join(root, ".gitignore"), "ignored_dir/\n*.gen.ts\n")

	// Core hub package imported & referenced by multiple downstream files.
	writeFixtureFile(t, filepath.Join(root, "pkg", "core", "engine.go"), `// Core execution engine coordinating tasks and policies.
package core

const DefaultTimeout = 30

type Engine struct{}

func NewEngine() *Engine { return &Engine{} }
func (e *Engine) Execute() error { return nil }
`)

	// Three callers importing core so graph centrality favors pkg/core/engine.go.
	writeFixtureFile(t, filepath.Join(root, "cmd", "app", "main.go"), `package main
import "example.com/demo/pkg/core"
func main() {
	eng := core.NewEngine()
	_ = eng.Execute()
}
`)
	writeFixtureFile(t, filepath.Join(root, "pkg", "worker", "runner.go"), `package worker
import "example.com/demo/pkg/core"
func RunWorker(e *core.Engine) error { return e.Execute() }
`)
	writeFixtureFile(t, filepath.Join(root, "pkg", "api", "handler.go"), `package api
import "example.com/demo/pkg/core"
func HandleRequest() { _ = core.NewEngine() }
`)

	// Isolated utility file with no dependents.
	writeFixtureFile(t, filepath.Join(root, "pkg", "misc", "leaf.go"), `package misc
func OrphanHelper() string { return "leaf" }
`)

	// Additional supported languages: TS, Python, Rust.
	writeFixtureFile(t, filepath.Join(root, "web", "client.ts"), `// Browser API client
import { formatToken } from "./util";
export interface ClientConfig { baseUrl: string; }
export class ApiClient {
  fetch() { return formatToken("ok"); }
}
`)
	writeFixtureFile(t, filepath.Join(root, "web", "util.ts"), `export function formatToken(s: string): string { return s; }`)
	writeFixtureFile(t, filepath.Join(root, "scripts", "analyze.py"), `"""Session trace analyzer"""
def parse_trace(path):
    return []
`)
	writeFixtureFile(t, filepath.Join(root, "native", "lib.rs"), `//! Fast native helpers
pub struct NativeIndex { count: usize }
pub fn scan_bytes(buf: &[u8]) -> usize { buf.len() }
`)

	// Ignored / excluded paths must never appear in map.
	writeFixtureFile(t, filepath.Join(root, "node_modules", "dep", "index.js"), `export function noisyDep() {}`)
	writeFixtureFile(t, filepath.Join(root, "ignored_dir", "secret.go"), `package secret
func ShouldBeIgnored() {}
`)

	// Initialize git repo + commit so gitignore and churn work cleanly.
	runGit := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = root
		if out, err := c.CombinedOutput(); err != nil {
			t.Skipf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	runGit("add", ".")
	runGit("commit", "-m", "initial")

	// Give extra commit churn to pkg/core/engine.go as well.
	writeFixtureFile(t, filepath.Join(root, "pkg", "core", "engine.go"), `// Core execution engine coordinating tasks and policies.
package core

const DefaultTimeout = 60

type Engine struct{}

func NewEngine() *Engine { return &Engine{} }
func (e *Engine) Execute() error { return nil }
`)
	runGit("add", "pkg/core/engine.go")
	runGit("commit", "-m", "tune core timeout")

	rm, err := Build(context.Background(), Options{
		Root:         root,
		DataDir:      dataDir,
		BudgetTokens: 1500,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if rm.CacheMisses != rm.TotalFiles || rm.CacheHits != 0 {
		t.Fatalf("expected initial cold cache misses=%d hits=%d", rm.CacheMisses, rm.CacheHits)
	}
	if rm.Files[0].Entry.Path != "pkg/core/engine.go" {
		t.Fatalf("expected pkg/core/engine.go ranked #1 due to in-degree + churn, got %+v", rm.Files)
	}
	for _, forbidden := range []string{"node_modules", "ignored_dir", "ShouldBeIgnored", "noisyDep"} {
		if strings.Contains(rm.Rendered, forbidden) {
			t.Fatalf("repo map leaked ignored entry %q:\n%s", forbidden, rm.Rendered)
		}
	}
	for _, want := range []string{
		"pkg/core/engine.go — Engine, NewEngine",
		"Core execution engine coordinating tasks and policies.",
		"web/client.ts",
		"scripts/analyze.py",
		"native/lib.rs",
	} {
		if !strings.Contains(rm.Rendered, want) {
			t.Fatalf("repo map missing %q:\n%s", want, rm.Rendered)
		}
	}

	// Second build without file edits hits cache for every file.
	rmCached, err := Build(context.Background(), Options{
		Root:         root,
		DataDir:      dataDir,
		BudgetTokens: 1500,
	})
	if err != nil {
		t.Fatalf("Build cached: %v", err)
	}
	if rmCached.CacheHits != rmCached.TotalFiles || rmCached.CacheMisses != 0 {
		t.Fatalf("expected full cache hit (hits=%d misses=%d total=%d)", rmCached.CacheHits, rmCached.CacheMisses, rmCached.TotalFiles)
	}

	// Editing one file invalidates only that file on next build.
	time.Sleep(15 * time.Millisecond)
	writeFixtureFile(t, filepath.Join(root, "pkg", "misc", "leaf.go"), `package misc
func OrphanHelper() string { return "leaf" }
func FreshSymbol() int { return 42 }
`)
	rmInval, err := Build(context.Background(), Options{
		Root:         root,
		DataDir:      dataDir,
		BudgetTokens: 1500,
	})
	if err != nil {
		t.Fatalf("Build after edit: %v", err)
	}
	if rmInval.CacheMisses != 1 || rmInval.CacheHits != rmInval.TotalFiles-1 {
		t.Fatalf("expected 1 cache miss after single file edit, got hits=%d misses=%d", rmInval.CacheHits, rmInval.CacheMisses)
	}
	if !strings.Contains(rmInval.Rendered, "FreshSymbol") {
		t.Fatalf("expected refreshed symbol FreshSymbol in map:\n%s", rmInval.Rendered)
	}

	// Budget truncation test: 75 tokens must truncate files and honor token cap.
	rmTiny, err := Build(context.Background(), Options{
		Root:         root,
		DataDir:      dataDir,
		BudgetTokens: 75,
	})
	if err != nil {
		t.Fatalf("Build tiny budget: %v", err)
	}
	if rmTiny.IncludedFiles >= rmTiny.TotalFiles || rmTiny.UsedTokens > 75 {
		t.Fatalf("expected truncation within 75 tokens, got included=%d/%d used=%d\n%s",
			rmTiny.IncludedFiles, rmTiny.TotalFiles, rmTiny.UsedTokens, rmTiny.Rendered)
	}
	if rmTiny.IncludedFiles > 0 && !strings.Contains(rmTiny.Rendered, "pkg/core/engine.go") {
		t.Fatalf("top-ranked file dropped before lower-ranked ones:\n%s", rmTiny.Rendered)
	}

	// ScopePath and Query filtering test.
	rmScoped, err := Build(context.Background(), Options{
		Root:         root,
		DataDir:      dataDir,
		BudgetTokens: 1500,
		ScopePath:    "web",
		Query:        "ApiClient",
	})
	if err != nil {
		t.Fatalf("Build scoped: %v", err)
	}
	if rmScoped.TotalFiles != 2 || rmScoped.Files[0].Entry.Path != "web/client.ts" {
		t.Fatalf("unexpected scoped map: %+v", rmScoped.Files)
	}
}

func TestExtractPythonStripsDocstringsStringsAndComments(t *testing.T) {
	src := `"""Real module summary.

def fake_in_docstring():
    pass

class FakeDocClass:
    pass

FAKE_DOC_CONST = 1
import fake_doc_mod
from fake_doc_pkg import nope
"""
import os, sys as s
from pathlib import Path
# def fake_in_comment(): pass
# import fake_comment_mod

MSG = '''
def fake_in_multiline_str():
    pass
'''
RAW = r"def fake_in_raw(): pass"
FSTR = f'class FakeFStr: pass'

REAL_CONST = 42

class RealService:
    """
    def fake_in_method_doc():
        pass
    """
    pass

async def real_async_handler():
    return os.path.join(s.prefix, str(Path(".")))
`
	entry := extractPython("pkg/service.py", []byte(src))
	if entry.Role != "Real module summary." {
		t.Fatalf("expected Role from leading docstring, got %q", entry.Role)
	}
	wantSyms := map[string]struct {
		kind string
		line int
	}{
		"MSG":                {kind: "const", line: 18},
		"RAW":                {kind: "const", line: 22},
		"FSTR":               {kind: "const", line: 23},
		"REAL_CONST":         {kind: "const", line: 25},
		"RealService":        {kind: "class", line: 27},
		"real_async_handler": {kind: "func", line: 34},
	}
	if len(entry.Symbols) != len(wantSyms) {
		t.Fatalf("unexpected python symbols (%d): %+v", len(entry.Symbols), entry.Symbols)
	}
	for _, sym := range entry.Symbols {
		want, ok := wantSyms[sym.Name]
		if !ok {
			t.Fatalf("unexpected symbol %+v", sym)
		}
		if sym.Kind != want.kind || sym.Line != want.line {
			t.Fatalf("symbol %s: got (%s, line %d), want (%s, line %d)", sym.Name, sym.Kind, sym.Line, want.kind, want.line)
		}
	}
	wantImports := []string{"os", "pathlib", "sys"}
	if strings.Join(entry.Imports, ",") != strings.Join(wantImports, ",") {
		t.Fatalf("python imports: got %v, want %v", entry.Imports, wantImports)
	}
	for _, ref := range entry.Refs {
		if strings.Contains(ref, "fake_") || strings.Contains(ref, "Fake") {
			t.Fatalf("python refs leaked docstring/comment/string token %q: %v", ref, entry.Refs)
		}
	}
}

func TestExtractTSJSIgnoresCommentedImports(t *testing.T) {
	src := `// import dead1 from './dead1';
/*
import dead2 from './dead2';
const d = require('./dead3');
*/
import { liveA } from './liveA';
const liveB = require("./liveB");
// const dead4 = require('./dead4');

export function runClient() {
  return [liveA, liveB];
}
`
	entry := extractTSJS("web/app.ts", "ts", []byte(src))
	wantImports := []string{"./liveA", "./liveB"}
	if strings.Join(entry.Imports, ",") != strings.Join(wantImports, ",") {
		t.Fatalf("ts imports: got %v, want %v", entry.Imports, wantImports)
	}
	if len(entry.Symbols) != 1 || entry.Symbols[0].Name != "runClient" || entry.Symbols[0].Line != 10 {
		t.Fatalf("unexpected ts symbols: %+v", entry.Symbols)
	}
}

func TestExtractRustMultiQualifiersAndMacros(t *testing.T) {
	src := `//! Native bindings
pub async unsafe fn run() {}
pub const unsafe extern "C" fn abi() {}
pub static LIMIT: usize = 1;
macro_rules! check {
    ($x:expr) => { $x };
}
`
	entry := extractRust("src/lib.rs", []byte(src))
	want := []Symbol{
		{Name: "run", Kind: "func", Line: 2},
		{Name: "abi", Kind: "func", Line: 3},
		{Name: "LIMIT", Kind: "static", Line: 4},
		{Name: "check", Kind: "macro", Line: 5},
	}
	if len(entry.Symbols) != len(want) {
		t.Fatalf("rust symbols: got %+v, want %+v", entry.Symbols, want)
	}
	for i := range want {
		if entry.Symbols[i] != want[i] {
			t.Fatalf("rust symbol[%d]: got %+v, want %+v", i, entry.Symbols[i], want[i])
		}
	}
}

func TestBuildSingleFileScopeEnforcesWorkspaceConfinement(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")
	extraDir := filepath.Join(base, "extra")

	writeFixtureFile(t, filepath.Join(root, "inside.go"), "package repo\n\nfunc InsideFunc() {}\n")
	writeFixtureFile(t, filepath.Join(root, "secret.go"), "package repo\n\nfunc SecretFunc() {}\n")
	outsideFile := filepath.Join(outside, "leak.go")
	writeFixtureFile(t, outsideFile, "package outside\n\nfunc LeakedFunc() {}\n")
	extraFile := filepath.Join(extraDir, "allowed.go")
	writeFixtureFile(t, extraFile, "package extra\n\nfunc ExtraFunc() {}\n")

	// Symlink inside workspace pointing outside workspace.
	symPath := filepath.Join(root, "escape.go")
	if err := os.Symlink(outsideFile, symPath); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	// Symlink inside workspace pointing into AdditionalDirs.
	extraSym := filepath.Join(root, "extra_link.go")
	if err := os.Symlink(extraFile, extraSym); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	pol := paths.CompilePathPolicy(paths.PathPolicyConfig{
		Root:             root,
		AdditionalDirs:   []string{extraDir},
		ReadDenyPatterns: []string{"secret.go"},
	})

	// 1. Single-file scope via symlink escaping workspace must be rejected.
	rm, err := Build(context.Background(), Options{Root: root, ScopePath: "escape.go", Policy: pol})
	if err != nil {
		t.Fatalf("Build(escape.go): %v", err)
	}
	if len(rm.Files) != 0 {
		t.Fatalf("symlink outside workspace was indexed: %+v", rm.Files)
	}

	// 2. Single-file scope via ../ traversal outside workspace must be rejected.
	rm, err = Build(context.Background(), Options{Root: root, ScopePath: "../outside/leak.go", Policy: pol})
	if err != nil {
		t.Fatalf("Build(../outside/leak.go): %v", err)
	}
	if len(rm.Files) != 0 {
		t.Fatalf("traversal outside workspace was indexed: %+v", rm.Files)
	}

	// 3. Valid single-file scope inside workspace is indexed normally.
	rm, err = Build(context.Background(), Options{Root: root, ScopePath: "inside.go", Policy: pol})
	if err != nil {
		t.Fatalf("Build(inside.go): %v", err)
	}
	if len(rm.Files) != 1 || rm.Files[0].Entry.Path != "inside.go" {
		t.Fatalf("inside.go not indexed: %+v", rm.Files)
	}

	// 4. Valid single-file scope targeting AdditionalDirs is indexed normally.
	rm, err = Build(context.Background(), Options{Root: root, ScopePath: "extra_link.go", Policy: pol})
	if err != nil {
		t.Fatalf("Build(extra_link.go): %v", err)
	}
	if len(rm.Files) != 1 || rm.Files[0].Entry.Path != "extra_link.go" {
		t.Fatalf("extra_link.go in AdditionalDirs not indexed: %+v", rm.Files)
	}

	// 5. ReadDenyPatterns still blocks denied files inside workspace.
	rm, err = Build(context.Background(), Options{Root: root, ScopePath: "secret.go", Policy: pol})
	if err != nil {
		t.Fatalf("Build(secret.go): %v", err)
	}
	if len(rm.Files) != 0 {
		t.Fatalf("ReadDenyPatterns failed to block secret.go: %+v", rm.Files)
	}
}

func TestExtractGoUTF8DocLineAndFormatMapUTF8Truncation(t *testing.T) {
	// Package doc >84 bytes with multi-byte UTF-8 runes straddling byte 81.
	goSrc := "// " + strings.Repeat("a", 79) + "—日本語パッケージ説明ドキュメント\npackage demo\n\nfunc Run() {}\n"
	entry := extractGo("pkg/demo.go", []byte(goSrc))
	if !utf8.ValidString(entry.Role) {
		t.Fatalf("extractGo Role produced invalid UTF-8: %q", entry.Role)
	}
	if !strings.HasSuffix(entry.Role, "...") {
		t.Fatalf("extractGo Role = %q, want ... suffix", entry.Role)
	}

	// Tight budgets landing inside em-dash (" — ") and multi-byte UTF-8 path/role must stay valid UTF-8.
	files := []RankedFile{
		{
			Entry: FileEntry{
				Path:     "pkg/日本語/モジュール.go",
				Language: "go",
				Role:     "処理エンジン — 状態管理と検証",
				Symbols:  []Symbol{{Name: "RunEngine", Kind: "func"}},
			},
		},
	}
	for budget := 11; budget <= 30; budget++ {
		out, included, _ := formatMap(files, budget, "")
		if included != 1 {
			t.Fatalf("budget=%d: included=%d, want 1", budget, included)
		}
		if !utf8.ValidString(out) {
			t.Fatalf("budget=%d: formatMap produced invalid UTF-8: %q", budget, out)
		}
	}
}

func TestBuildOverlapsGitChurnDeterministically(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	runGit("init")
	writeFixtureFile(t, filepath.Join(root, "alpha.go"), "package demo\n\nfunc Alpha() int { return 1 }\n")
	writeFixtureFile(t, filepath.Join(root, "beta.go"), "package demo\n\nfunc Beta() int { return 2 }\n")
	runGit("add", ".")
	runGit("commit", "-m", "init")

	writeFixtureFile(t, filepath.Join(root, "alpha.go"), "package demo\n\nfunc Alpha() int { return 3 }\n")
	runGit("add", "alpha.go")
	runGit("commit", "-m", "touch alpha")

	data1 := t.TempDir()
	data2 := t.TempDir()

	rm1, err := Build(context.Background(), Options{Root: root, DataDir: data1, BudgetTokens: 1024})
	if err != nil {
		t.Fatalf("Build 1: %v", err)
	}
	rm2, err := Build(context.Background(), Options{Root: root, DataDir: data2, BudgetTokens: 1024})
	if err != nil {
		t.Fatalf("Build 2: %v", err)
	}
	if rm1.Rendered != rm2.Rendered {
		t.Fatalf("cold builds diverged:\n--- 1 ---\n%s\n--- 2 ---\n%s", rm1.Rendered, rm2.Rendered)
	}
	c1, err := loadCache(data1, root)
	if err != nil || c1 == nil {
		t.Fatalf("loadCache 1: %v", err)
	}
	if c1.GitChurn["alpha.go"] != 2 || c1.GitChurn["beta.go"] != 1 {
		t.Fatalf("unexpected GitChurn: %+v", c1.GitChurn)
	}

	// Canceled context must return promptly without leaking the churn goroutine.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Build(cctx, Options{Root: root, DataDir: t.TempDir(), BudgetTokens: 1024}); err == nil {
		t.Fatalf("expected error on canceled context")
	}
}
