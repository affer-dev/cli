package ai

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAttachmentCacheUpdateOldestKeyNoStrandedEntries(t *testing.T) {
	invalidateAttachmentCache()
	t.Cleanup(invalidateAttachmentCache)

	dir := t.TempDir()
	// Fill cache to capacity (64 entries).
	files := make([]string, attachmentCacheMaxEntries)
	for i := 0; i < attachmentCacheMaxEntries; i++ {
		p := filepath.Join(dir, fmt.Sprintf("f_%02d.bin", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("payload-%02d", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		files[i] = p
		if _, _, err := readAttachmentBase64(p, "application/octet-stream", ""); err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
	}

	// Update the oldest key (files[0]) with a larger payload so it triggers update + tail move.
	newData := bytes.Repeat([]byte("A"), 2048)
	if err := os.WriteFile(files[0], newData, 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(files[0], future, future)

	if _, _, err := readAttachmentBase64(files[0], "application/octet-stream", ""); err != nil {
		t.Fatalf("update oldest key failed: %v", err)
	}

	// Insert one more unique key to force eviction at capacity.
	extra := filepath.Join(dir, "extra.bin")
	if err := os.WriteFile(extra, []byte("extra-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readAttachmentBase64(extra, "application/octet-stream", ""); err != nil {
		t.Fatalf("read extra failed: %v", err)
	}

	attachmentCacheMu.Lock()
	defer attachmentCacheMu.Unlock()
	if len(attachmentCache) != len(attachmentCacheOrder) {
		t.Fatalf("cache/order mismatch: map=%d order=%d", len(attachmentCache), len(attachmentCacheOrder))
	}
	if len(attachmentCache) > attachmentCacheMaxEntries {
		t.Fatalf("cache entries %d > max %d", len(attachmentCache), attachmentCacheMaxEntries)
	}
	if attachmentCacheBytes > attachmentCacheMaxBytes {
		t.Fatalf("cache bytes %d > max %d", attachmentCacheBytes, attachmentCacheMaxBytes)
	}
	if _, ok := attachmentCache[filepath.Clean(files[0])]; !ok {
		t.Fatalf("recently updated oldest key should remain cached at tail")
	}
	if _, ok := attachmentCache[filepath.Clean(files[1])]; ok {
		t.Fatalf("files[1] (now oldest) should have been evicted")
	}
}

func TestAttachmentReadRejectsOversizedFile(t *testing.T) {
	invalidateAttachmentCache()
	t.Cleanup(invalidateAttachmentCache)

	dir := t.TempDir()
	big := filepath.Join(dir, "huge.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxAttachmentReadBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	_, _, err = readAttachmentBase64(big, "", "")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected bounded size error, got %v", err)
	}

	attachmentCacheMu.Lock()
	_, cached := attachmentCache[filepath.Clean(big)]
	attachmentCacheMu.Unlock()
	if cached {
		t.Fatalf("oversized attachment must not be cached")
	}
}

func TestAttachmentCacheConcurrentUpdatesAndEvictions(t *testing.T) {
	invalidateAttachmentCache()
	t.Cleanup(invalidateAttachmentCache)

	dir := t.TempDir()
	files := make([]string, attachmentCacheMaxEntries+20)
	for i := range files {
		p := filepath.Join(dir, fmt.Sprintf("c_%03d.bin", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("val-%d", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		files[i] = p
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < len(files); i++ {
				p := files[(i+worker*7)%len(files)]
				if _, _, err := readAttachmentBase64(p, "application/octet-stream", ""); err != nil {
					t.Errorf("worker %d read %s: %v", worker, p, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	attachmentCacheMu.Lock()
	defer attachmentCacheMu.Unlock()
	if len(attachmentCache) != len(attachmentCacheOrder) {
		t.Fatalf("concurrent cache/order mismatch: map=%d order=%d", len(attachmentCache), len(attachmentCacheOrder))
	}
	if len(attachmentCache) > attachmentCacheMaxEntries {
		t.Fatalf("concurrent cache entries %d > max %d", len(attachmentCache), attachmentCacheMaxEntries)
	}
}
