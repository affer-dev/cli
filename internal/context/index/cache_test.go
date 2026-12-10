package index

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
