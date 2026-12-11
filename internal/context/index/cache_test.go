package index

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCacheKeyForRootCaseSensitivity(t *testing.T) {
	if got1, got2 := cacheKeyForRoot(`C:\Repo\App`, "windows"), cacheKeyForRoot(`c:\repo\app`, "windows"); got1 != got2 {
		t.Fatalf("windows keys differ for case-only paths: %q vs %q", got1, got2)
	}
	if got1, got2 := cacheKeyForRoot("/Repo/App", "linux"), cacheKeyForRoot("/repo/app", "linux"); got1 == got2 {
		t.Fatalf("linux keys unexpectedly collided for different-case paths: %q", got1)
	}
	if got1, got2 := cacheKeyForRoot("/Repo/App", "darwin"), cacheKeyForRoot("/repo/app", "darwin"); got1 == got2 {
		t.Fatalf("darwin keys unexpectedly collided for different-case paths: %q", got1)
	}
}

func TestLoadCacheRejectsOversizedAndInvalidPayloads(t *testing.T) {
	dataDir := t.TempDir()
	root := filepath.Join(t.TempDir(), "repo")
	dst := cacheFilePath(dataDir, root)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}

	// Oversized file rejected via loadCacheLimited with os.ErrInvalid.
	if err := os.WriteFile(dst, bytes.Repeat([]byte("a"), 256), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCacheLimited(dataDir, root, 128); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("oversized loadCacheLimited error = %v, want os.ErrInvalid", err)
	}

	// Wrong version rejected with os.ErrInvalid.
	if err := os.WriteFile(dst, []byte(`{"version":999,"files":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCache(dataDir, root); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("wrong version loadCache error = %v, want os.ErrInvalid", err)
	}

	// Nil Files map rejected with os.ErrInvalid.
	if err := os.WriteFile(dst, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCache(dataDir, root); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("nil files loadCache error = %v, want os.ErrInvalid", err)
	}
}

func TestSaveCacheOverwriteCleanTempAndPerms(t *testing.T) {
	dataDir := t.TempDir()
	root := filepath.Join(t.TempDir(), "repo")

	p1 := cachePayload{
		Version:   cacheFormatVersion,
		GitHead:   "abc111",
		UpdatedAt: 100,
		Files:     map[string]FileEntry{"a.go": {Path: "a.go"}},
	}
	if err := saveCache(dataDir, root, p1); err != nil {
		t.Fatalf("first saveCache: %v", err)
	}

	p2 := cachePayload{
		Version:   cacheFormatVersion,
		GitHead:   "def222",
		UpdatedAt: 200,
		Files:     map[string]FileEntry{"b.go": {Path: "b.go"}},
	}
	if err := saveCache(dataDir, root, p2); err != nil {
		t.Fatalf("second saveCache overwrite: %v", err)
	}

	loaded, err := loadCache(dataDir, root)
	if err != nil {
		t.Fatalf("loadCache: %v", err)
	}
	if loaded.GitHead != "def222" || len(loaded.Files) != 1 || loaded.Files["b.go"].Path != "b.go" {
		t.Fatalf("unexpected loaded cache: %+v", loaded)
	}

	dst := cacheFilePath(dataDir, root)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("cache file perm = %o, want 0600", perm)
		}
	}

	entries, err := os.ReadDir(filepath.Dir(dst))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".idx-") && strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file found: %s", e.Name())
		}
	}
}

func TestLoadCacheLimitedRejectsDirectory(t *testing.T) {
	dataDir := t.TempDir()
	root := filepath.Join(t.TempDir(), "repo")
	dst := cacheFilePath(dataDir, root)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCacheLimited(dataDir, root, maxIndexCacheBytes); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("directory loadCacheLimited error = %v, want os.ErrInvalid", err)
	}
}

func TestLoadCacheInMemoryHitInvalidationAndConcurrentBuild(t *testing.T) {
	dataDir := t.TempDir()
	root := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p1 := cachePayload{
		Version:   cacheFormatVersion,
		GitHead:   "head-111",
		UpdatedAt: 100,
		GitChurn:  map[string]int{"main.go": 2},
		Files:     map[string]FileEntry{"main.go": {Path: "main.go"}},
	}
	if err := saveCache(dataDir, root, p1); err != nil {
		t.Fatalf("saveCache: %v", err)
	}

	// saveCache populated memCache; immediate loadCache (even within <2s SHA-256 window)
	// must avoid json.Unmarshal.
	before := cacheUnmarshalCount.Load()
	got, err := loadCache(dataDir, root)
	if err != nil {
		t.Fatalf("loadCache warm: %v", err)
	}
	if got.GitHead != "head-111" {
		t.Fatalf("GitHead = %q, want head-111", got.GitHead)
	}
	if after := cacheUnmarshalCount.Load(); after != before {
		t.Fatalf("warm loadCache triggered %d unmarshals, want 0", after-before)
	}

	// Backdate mtime > 2s so stat-only fast path is exercised too.
	dst := cacheFilePath(dataDir, root)
	oldTime := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(dst, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	// First load updates stored mtime via SHA-256 hit (still 0 unmarshals), second hits stat-only fast path.
	for i := 0; i < 2; i++ {
		got, err = loadCache(dataDir, root)
		if err != nil {
			t.Fatalf("loadCache stat fast-path %d: %v", i, err)
		}
		if got.GitHead != "head-111" {
			t.Fatalf("stat fast-path GitHead = %q, want head-111", got.GitHead)
		}
	}
	if after := cacheUnmarshalCount.Load(); after != before {
		t.Fatalf("stat fast-path triggered %d unmarshals, want 0", after-before)
	}

	// Mutating returned maps must NOT corrupt the cached entry.
	got.Files["injected.go"] = FileEntry{Path: "injected.go"}
	got.GitChurn["main.go"] = 999
	got2, err := loadCache(dataDir, root)
	if err != nil {
		t.Fatalf("loadCache after caller mutation: %v", err)
	}
	if _, leaked := got2.Files["injected.go"]; leaked {
		t.Fatal("caller map mutation leaked into cached Files")
	}
	if got2.GitChurn["main.go"] != 2 {
		t.Fatalf("caller map mutation leaked into cached GitChurn: got %d, want 2", got2.GitChurn["main.go"])
	}

	// Same-second, same-size overwrite on disk must immediately invalidate via SHA-256 check.
	rawNew := []byte(`{"version":1,"gitHead":"head-222","updatedAt":100,"gitChurn":{"main.go":2},"files":{"main.go":{"path":"main.go"}}}`)
	if err := os.WriteFile(dst, rawNew, 0o600); err != nil {
		t.Fatal(err)
	}
	got3, err := loadCache(dataDir, root)
	if err != nil {
		t.Fatalf("loadCache after same-second overwrite: %v", err)
	}
	if got3.GitHead != "head-222" {
		t.Fatalf("after overwrite GitHead = %q, want head-222", got3.GitHead)
	}

	// Concurrent Build calls sharing the same DataDir must be race-free.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := Build(context.Background(), Options{Root: root, DataDir: dataDir})
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Build error: %v", err)
	}
}

func BenchmarkLoadCacheWarm(b *testing.B) {
	dataDir := b.TempDir()
	root := filepath.Join(b.TempDir(), "bench-repo")

	files := make(map[string]FileEntry, 500)
	churn := make(map[string]int, 500)
	for i := 0; i < 500; i++ {
		p := fmt.Sprintf("internal/pkg%02d/file_%03d.go", i%20, i)
		files[p] = FileEntry{
			Path:            p,
			Language:        "go",
			ModTimeUnixNano: 1700000000 + int64(i),
			SizeBytes:       2048,
			Symbols: []Symbol{
				{Name: fmt.Sprintf("Func%03d", i), Kind: "function", Line: 10},
				{Name: fmt.Sprintf("Type%03d", i), Kind: "type", Line: 25},
			},
			Imports: []string{"context", "fmt", "strings"},
		}
		churn[p] = i % 10
	}
	payload := cachePayload{
		Version:   cacheFormatVersion,
		GitHead:   "deadbeef1234",
		UpdatedAt: time.Now().Unix(),
		GitChurn:  churn,
		Files:     files,
	}
	if err := saveCache(dataDir, root, payload); err != nil {
		b.Fatal(err)
	}
	// Backdate mtime > 2s so the warm stat-validated fast path is benchmarked.
	dst := cacheFilePath(dataDir, root)
	oldTime := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(dst, oldTime, oldTime); err != nil {
		b.Fatal(err)
	}
	// Prime the entry's mtime in memCache.
	if _, err := loadCache(dataDir, root); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := loadCache(dataDir, root)
		if err != nil || len(got.Files) != 500 {
			b.Fatalf("loadCache = (%v, %v)", got, err)
		}
	}
}
