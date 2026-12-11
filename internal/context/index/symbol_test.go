package index

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestLookupSymbolExactSubstringMethodAndReferences(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")

	writeFixtureFile(t, filepath.Join(root, "go.mod"), "module example.com/symtest\n\ngo 1.24\n")
	writeFixtureFile(t, filepath.Join(root, "core", "engine.go"), `// Package core runs the engine.
package core

type Engine struct{}

func NewEngine() *Engine { return &Engine{} }
func (e *Engine) Execute() error { return nil }
`)
	writeFixtureFile(t, filepath.Join(root, "worker", "worker.go"), `package worker

import "example.com/symtest/core"

func RunWorker(e *core.Engine) error { return e.Execute() }
`)
	writeFixtureFile(t, filepath.Join(root, "api", "handler.go"), `package api

import "example.com/symtest/core"

func HandleRequest() { _ = core.NewEngine() }
`)

	opts := Options{Root: root, DataDir: dataDir}

	// 1. Exact match + referencing files.
	res, err := LookupSymbol(context.Background(), opts, "NewEngine")
	if err != nil {
		t.Fatalf("LookupSymbol exact failed: %v", err)
	}
	if len(res.Matches) == 0 {
		t.Fatalf("expected match for NewEngine, got 0")
	}
	if res.Matches[0].Symbol.Name != "NewEngine" || res.Matches[0].Path != "core/engine.go" {
		t.Fatalf("unexpected top match: %+v", res.Matches[0])
	}
	if !strings.Contains(res.Rendered, "api/handler.go") {
		t.Errorf("expected api/handler.go as referencing file:\n%s", res.Rendered)
	}

	// 2. Method suffix match (Execute -> Engine.Execute) + references.
	resMethod, err := LookupSymbol(context.Background(), opts, "Execute")
	if err != nil {
		t.Fatalf("LookupSymbol method failed: %v", err)
	}
	if len(resMethod.Matches) == 0 || !strings.HasSuffix(resMethod.Matches[0].Symbol.Name, "Execute") {
		t.Fatalf("expected Execute method match, got %+v", resMethod.Matches)
	}
	if !strings.Contains(resMethod.Rendered, "worker/worker.go") {
		t.Errorf("expected worker/worker.go referencing Execute:\n%s", resMethod.Rendered)
	}

	// 3. Case-insensitive substring match.
	resSub, err := LookupSymbol(context.Background(), opts, "eng")
	if err != nil {
		t.Fatalf("LookupSymbol substring failed: %v", err)
	}
	if len(resSub.Matches) < 2 {
		t.Fatalf("expected multiple matches for 'eng', got %d: %+v", len(resSub.Matches), resSub.Matches)
	}

	// 4. Missing symbol returns empty matches cleanly.
	resMiss, err := LookupSymbol(context.Background(), opts, "DefinitelyNoSuchSymbolXYZ")
	if err != nil {
		t.Fatalf("LookupSymbol missing failed: %v", err)
	}
	if len(resMiss.Matches) != 0 || resMiss.Rendered != "" {
		t.Fatalf("expected 0 matches for missing symbol, got %+v", resMiss)
	}
}

func BenchmarkLookupSymbolWarmCache(b *testing.B) {
	root := buildBenchFixture(b, 10, 5)
	dataDir := filepath.Join(b.TempDir(), "data")
	opts := Options{Root: root, DataDir: dataDir}

	// Warm disk cache once.
	if _, err := Build(context.Background(), opts); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := LookupSymbol(context.Background(), opts, "Run_0_0_0")
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Matches) == 0 {
			b.Fatal("expected non-empty symbol matches")
		}
	}
}

func TestLookupSymbolPythonClassMethods(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")

	writeFixtureFile(t, filepath.Join(root, "pkg", "client.py"), `class MyClass:
    @classmethod
    def fetch(cls, url):
        def inner_helper():
            return url
        return inner_helper()

    async def run(self):
        return True
`)
	writeFixtureFile(t, filepath.Join(root, "pkg", "caller.py"), `from pkg.client import MyClass

def main():
    return MyClass.fetch("https://example.com")
`)

	opts := Options{Root: root, DataDir: dataDir}

	resExact, err := LookupSymbol(context.Background(), opts, "MyClass.fetch")
	if err != nil {
		t.Fatalf("LookupSymbol(MyClass.fetch): %v", err)
	}
	if len(resExact.Matches) == 0 || resExact.Matches[0].Symbol.Name != "MyClass.fetch" || resExact.Matches[0].Symbol.Kind != "method" {
		t.Fatalf("LookupSymbol(MyClass.fetch) = %+v, want method MyClass.fetch", resExact.Matches)
	}

	resShort, err := LookupSymbol(context.Background(), opts, "fetch")
	if err != nil {
		t.Fatalf("LookupSymbol(fetch): %v", err)
	}
	if len(resShort.Matches) == 0 || resShort.Matches[0].Symbol.Name != "MyClass.fetch" {
		t.Fatalf("LookupSymbol(fetch) = %+v, want MyClass.fetch", resShort.Matches)
	}
	if !strings.Contains(resShort.Rendered, "pkg/caller.py") {
		t.Errorf("expected pkg/caller.py as referencing file for fetch:\n%s", resShort.Rendered)
	}
}
