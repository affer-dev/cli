package tools

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestStoreAttachmentBlobConcurrent(t *testing.T) {
	dir := t.TempDir()
	// Minimal valid PNG header + payload.
	payload := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("abc123"), 512)...)

	const workers = 16
	var wg sync.WaitGroup
	paths := make([]string, workers)
	errs := make([]error, workers)
	start := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			paths[idx], errs[idx] = StoreAttachmentBlob(payload, "image/png", dir)
		}(i)
	}
	close(start)
	wg.Wait()

	wantPath := attachmentBlobPath(dir, payload, "image/png")
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if paths[i] != wantPath {
			t.Fatalf("worker %d path = %q, want %q", i, paths[i], wantPath)
		}
	}

	got, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read stored blob: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("stored blob content mismatch")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".blob-") {
			t.Fatalf("leftover temp blob file found: %s", ent.Name())
		}
	}
}

func TestResolveAttachmentsRejectsOversizedFile(t *testing.T) {
	root := t.TempDir()
	bigPath := filepath.Join(root, "huge.txt")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxAttachmentBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = ResolveAttachmentsWithOptions(root, "@huge.txt", nil, ResolveAttachmentOptions{})
	if err == nil || !strings.Contains(err.Error(), "exceeds 10 MiB") {
		t.Fatalf("expected exceeds 10 MiB error, got %v", err)
	}

	// Also exercise readBoundedAttachment directly to verify LimitReader enforcement
	// independent of any prior os.Stat size check.
	_, err = readBoundedAttachment(bigPath, "huge.txt")
	if err == nil || !strings.Contains(err.Error(), "exceeds 10 MiB") {
		t.Fatalf("expected bounded reader exceeds 10 MiB error, got %v", err)
	}
}

func TestPathWithinRootAndDriveNormalization(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "sub", "file.txt")
	if err := os.MkdirAll(filepath.Dir(inside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inside, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "escape.txt")
	if err := os.WriteFile(outside, []byte("no"), 0o644); err != nil {
		t.Fatal(err)
	}

	if !pathWithinRoot(root, inside) {
		t.Fatalf("expected %q to be within %q", inside, root)
	}
	if pathWithinRoot(root, outside) {
		t.Fatalf("expected %q to be outside %q", outside, root)
	}

	if got := normalizeDriveLetter(`C:\Users\dev\repo`); got != `c:\Users\dev\repo` {
		t.Fatalf("normalizeDriveLetter upper = %q, want %q", got, `c:\Users\dev\repo`)
	}
	if got := normalizeDriveLetter(`c:\Users\dev\repo`); got != `c:\Users\dev\repo` {
		t.Fatalf("normalizeDriveLetter lower = %q, want %q", got, `c:\Users\dev\repo`)
	}
	if got := normalizeDriveLetter(`/home/dev/repo`); got != `/home/dev/repo` {
		t.Fatalf("normalizeDriveLetter unix = %q, want %q", got, `/home/dev/repo`)
	}
}
