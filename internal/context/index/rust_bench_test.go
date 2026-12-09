package index

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExtractRustLifetimesCharLiteralsAndRawStrings(t *testing.T) {
	src := `//! Module doc
use std::collections::HashMap;

pub struct Borrowed<'a, 'b: 'a> {
    first: &'a str,
    second: &'b str,
    tag: char,
}

impl<'a, 'b: 'a> Borrowed<'a, 'b> {
    pub fn new(first: &'a str, second: &'b str) -> Self {
        let quote = '\'';
        let nl = '\n';
        let hex = '\x7f';
        let uni = '\u{1F600}';
        let plain = 'a';
        let _ = (quote, nl, hex, uni, plain);
        Self { first, second, tag: 'z' }
    }
}

pub fn pick_static<'a>(input: &'a str) -> &'static str {
    let _ = input;
    let fake_raw = r#"
        pub fn FakeInsideRawString() {}
        pub struct FakeStructInRaw {}
    "#;
    let fake_raw2 = r##"
        "# pub fn FakeInsideDoubleHashRaw() {}
    "##;
    let fake_bytes = br#"pub fn FakeInsideByteRaw() {}"#;
    let fake_cstr = cr#"pub fn FakeInsideCStrRaw() {}"#;
    let _ = (fake_raw, fake_raw2, fake_bytes, fake_cstr);
    /* outer comment
       /* nested comment
          pub fn FakeInsideNestedComment() {}
       */
       pub struct FakeInsideOuterComment {}
    */
    "ok"
}

pub trait Formatter<'a> {
    fn format_item(&self, item: &'a str) -> String;
}

pub enum ParseState {
    Ready,
    Done,
}

pub fn trailing_after_lifetimes(_x: &'_ str) -> usize {
    42
}
`
	f := extractRust("src/lib.rs", []byte(src))
	symNames := make(map[string]bool, len(f.Symbols))
	for _, s := range f.Symbols {
		symNames[s.Name] = true
	}

	for _, want := range []string{"Borrowed", "pick_static", "Formatter", "ParseState", "trailing_after_lifetimes"} {
		if !symNames[want] {
			t.Errorf("expected Rust symbol %q to be extracted, got %+v", want, f.Symbols)
		}
	}
	for _, forbidden := range []string{
		"FakeInsideRawString",
		"FakeStructInRaw",
		"FakeInsideDoubleHashRaw",
		"FakeInsideByteRaw",
		"FakeInsideCStrRaw",
		"FakeInsideNestedComment",
		"FakeInsideOuterComment",
	} {
		if symNames[forbidden] {
			t.Errorf("unexpected fake Rust symbol %q extracted from comment or raw string", forbidden)
		}
	}
}

func TestReadGitHeadDirectAndPackedRefs(t *testing.T) {
	ctx := context.Background()

	t.Run("symbolic ref", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
		writeFixtureFile(t, filepath.Join(root, ".git", "refs", "heads", "main"), "1111111111111111111111111111111111111111\n")
		if got := readGitHead(ctx, root); got != "1111111111111111111111111111111111111111" {
			t.Fatalf("readGitHead symbolic = %q, want 1111...", got)
		}
	})

	t.Run("detached HEAD", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, filepath.Join(root, ".git", "HEAD"), "2222222222222222222222222222222222222222\n")
		if got := readGitHead(ctx, root); got != "2222222222222222222222222222222222222222" {
			t.Fatalf("readGitHead detached = %q, want 2222...", got)
		}
	})

	t.Run("packed refs", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/release\n")
		writeFixtureFile(t, filepath.Join(root, ".git", "packed-refs"), "# pack-refs with: peeled fully-peeled\n3333333333333333333333333333333333333333 refs/heads/release\n")
		if got := readGitHead(ctx, root); got != "3333333333333333333333333333333333333333" {
			t.Fatalf("readGitHead packed = %q, want 3333...", got)
		}
	})

	t.Run("worktree gitdir file", func(t *testing.T) {
		parent := t.TempDir()
		commonDir := filepath.Join(parent, "main.git")
		wtGitDir := filepath.Join(commonDir, "worktrees", "wt1")
		wtRoot := filepath.Join(parent, "wt1")
		writeFixtureFile(t, filepath.Join(wtRoot, ".git"), "gitdir: "+wtGitDir+"\n")
		writeFixtureFile(t, filepath.Join(wtGitDir, "commondir"), "../..\n")
		writeFixtureFile(t, filepath.Join(wtGitDir, "HEAD"), "ref: refs/heads/feature\n")
		writeFixtureFile(t, filepath.Join(commonDir, "refs", "heads", "feature"), "4444444444444444444444444444444444444444\n")
		if got := readGitHead(ctx, wtRoot); got != "4444444444444444444444444444444444444444" {
			t.Fatalf("readGitHead worktree = %q, want 4444...", got)
		}
	})

	t.Run("non-git directory", func(t *testing.T) {
		root := t.TempDir()
		if got := readGitHead(ctx, root); got != "" {
			t.Fatalf("readGitHead non-git = %q, want empty", got)
		}
	})
}

func TestWarmCacheSkipsRewriteAndScopedPreservesFullCache(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()

	writeFixtureFile(t, filepath.Join(root, "go.mod"), "module example.com/cachetest\n\ngo 1.24\n")
	writeFixtureFile(t, filepath.Join(root, "pkg", "a", "a.go"), "package a\nfunc Alpha() {}\n")
	writeFixtureFile(t, filepath.Join(root, "pkg", "b", "b.go"), "package b\nfunc Beta() {}\n")

	// Cold build populates cache.
	rm1, err := Build(context.Background(), Options{Root: root, DataDir: dataDir, BudgetTokens: 1000})
	if err != nil {
		t.Fatalf("cold build: %v", err)
	}
	if rm1.CacheMisses != 2 || rm1.CacheHits != 0 {
		t.Fatalf("cold build hits=%d misses=%d, want 0/2", rm1.CacheHits, rm1.CacheMisses)
	}

	cp := cacheFilePath(dataDir, root)
	st1, err := os.Stat(cp)
	if err != nil {
		t.Fatalf("stat cache file: %v", err)
	}

	// Warm build must skip rewriting the cache file.
	time.Sleep(25 * time.Millisecond)
	rm2, err := Build(context.Background(), Options{Root: root, DataDir: dataDir, BudgetTokens: 1000})
	if err != nil {
		t.Fatalf("warm build: %v", err)
	}
	if rm2.CacheHits != 2 || rm2.CacheMisses != 0 {
		t.Fatalf("warm build hits=%d misses=%d, want 2/0", rm2.CacheHits, rm2.CacheMisses)
	}
	st2, err := os.Stat(cp)
	if err != nil {
		t.Fatalf("stat cache file after warm build: %v", err)
	}
	if !st1.ModTime().Equal(st2.ModTime()) {
		t.Fatalf("expected warm build to skip cache rewrite, mtime changed %v -> %v", st1.ModTime(), st2.ModTime())
	}

	// Scoped build must only return pkg/a and must not clobber pkg/b from cache.
	rmScoped, err := Build(context.Background(), Options{Root: root, DataDir: dataDir, ScopePath: "pkg/a", BudgetTokens: 1000})
	if err != nil {
		t.Fatalf("scoped build: %v", err)
	}
	if rmScoped.TotalFiles != 1 || rmScoped.Files[0].Entry.Path != "pkg/a/a.go" {
		t.Fatalf("unexpected scoped result: %+v", rmScoped.Files)
	}

	// Single-file scope must work as well.
	rmSingle, err := Build(context.Background(), Options{Root: root, DataDir: dataDir, ScopePath: "pkg/b/b.go", BudgetTokens: 1000})
	if err != nil {
		t.Fatalf("single-file scoped build: %v", err)
	}
	if rmSingle.TotalFiles != 1 || rmSingle.Files[0].Entry.Path != "pkg/b/b.go" {
		t.Fatalf("unexpected single-file scoped result: %+v", rmSingle.Files)
	}

	// Subsequent full build must still hit cache for both files.
	rm3, err := Build(context.Background(), Options{Root: root, DataDir: dataDir, BudgetTokens: 1000})
	if err != nil {
		t.Fatalf("full build after scoped: %v", err)
	}
	if rm3.CacheHits != 2 || rm3.CacheMisses != 0 {
		t.Fatalf("full build after scoped hits=%d misses=%d, want 2/0", rm3.CacheHits, rm3.CacheMisses)
	}
}

func buildBenchFixture(b *testing.B, numPkgs, filesPerPkg int) string {
	b.Helper()
	root := b.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/bench\n\ngo 1.24\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	for p := 0; p < numPkgs; p++ {
		dir := filepath.Join(root, "pkg", fmt.Sprintf("p%02d", p))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		for f := 0; f < filesPerPkg; f++ {
			var sb strings.Builder
			fmt.Fprintf(&sb, "// Package p%02d file %d.\npackage p%02d\n\n", p, f, p)
			if p > 0 {
				fmt.Fprintf(&sb, "import \"example.com/bench/pkg/p%02d\"\n\n", p-1)
			}
			for s := 0; s < 5; s++ {
				fmt.Fprintf(&sb, "type Service_%d_%d_%d struct{ ID int }\n", p, f, s)
				fmt.Fprintf(&sb, "func Run_%d_%d_%d(v int) int { return v + %d }\n", p, f, s, s)
			}
			if p > 0 {
				fmt.Fprintf(&sb, "var _ = p%02d.Run_%d_0_0\n", p-1, p-1)
			}
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d.go", f)), []byte(sb.String()), 0o644); err != nil {
				b.Fatal(err)
			}
		}
	}
	return root
}

func BenchmarkBuildColdCache(b *testing.B) {
	root := buildBenchFixture(b, 10, 10)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dataDir := b.TempDir()
		if _, err := Build(context.Background(), Options{Root: root, DataDir: dataDir, BudgetTokens: 2000}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBuildWarmCache(b *testing.B) {
	root := buildBenchFixture(b, 10, 10)
	dataDir := b.TempDir()
	if _, err := Build(context.Background(), Options{Root: root, DataDir: dataDir, BudgetTokens: 2000}); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Build(context.Background(), Options{Root: root, DataDir: dataDir, BudgetTokens: 2000}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBuildScoped(b *testing.B) {
	root := buildBenchFixture(b, 10, 10)
	dataDir := b.TempDir()
	if _, err := Build(context.Background(), Options{Root: root, DataDir: dataDir, BudgetTokens: 2000}); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Build(context.Background(), Options{Root: root, DataDir: dataDir, ScopePath: "pkg/p03", BudgetTokens: 2000}); err != nil {
			b.Fatal(err)
		}
	}
}
