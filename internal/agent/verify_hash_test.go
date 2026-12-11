package agent

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestFileContentHash_StreamingAccuracyAndNonRegular(t *testing.T) {
	dir := t.TempDir()

	// Multi-chunk regular file (> 64 KiB) to exercise streaming io.Copy path.
	payload := bytes.Repeat([]byte("affer-streaming-hash-check\n"), 4096)
	rel := "large.txt"
	abs := filepath.Join(dir, rel)
	if err := os.WriteFile(abs, payload, 0o600); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	want := sha256.Sum256(payload)

	gotRel, ok := fileContentHash(dir, rel)
	if !ok {
		t.Fatalf("expected ok=true for relative regular file")
	}
	if gotRel != want {
		t.Fatalf("relative hash mismatch: got %x, want %x", gotRel, want)
	}

	gotAbs, ok := fileContentHash("", abs)
	if !ok {
		t.Fatalf("expected ok=true for absolute regular file")
	}
	if gotAbs != want {
		t.Fatalf("absolute hash mismatch: got %x, want %x", gotAbs, want)
	}

	// Directory must return false without erroring/blocking.
	subDir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, ok := fileContentHash(dir, "subdir"); ok {
		t.Fatalf("expected ok=false for directory")
	}

	// Missing file must return false.
	if _, ok := fileContentHash(dir, "missing.txt"); ok {
		t.Fatalf("expected ok=false for missing file")
	}
}

func TestMarkVerifiedIfFresh_FreshStaleAndEditGenRace(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "a.go")
	if err := os.WriteFile(f1, []byte("package a\n"), 0o600); err != nil {
		t.Fatalf("write a.go: %v", err)
	}

	// Empty editedFiles returns true.
	var emptySt sessionRunState
	if !emptySt.markVerifiedIfFresh(dir, 0, nil) {
		t.Fatalf("expected true when no editedFiles are tracked")
	}

	// Fresh verification succeeds and sets verifiedAfterEdit.
	var st sessionRunState
	st.recordEditedFile("a.go")
	gen, hashes := st.verificationSnapshot(dir)
	if !st.markVerifiedIfFresh(dir, gen, hashes) {
		t.Fatalf("expected fresh verification to succeed")
	}
	if _, verified := st.editedFilesSnapshot(); !verified {
		t.Fatalf("expected verifiedAfterEdit=true after fresh verification")
	}

	// Disk modification invalidates verification.
	st.recordEditedFile("a.go")
	gen, hashes = st.verificationSnapshot(dir)
	if err := os.WriteFile(f1, []byte("package a // modified\n"), 0o600); err != nil {
		t.Fatalf("rewrite a.go: %v", err)
	}
	if st.markVerifiedIfFresh(dir, gen, hashes) {
		t.Fatalf("expected false after file changed on disk")
	}
	if _, verified := st.editedFilesSnapshot(); verified {
		t.Fatalf("expected verifiedAfterEdit=false after stale hash")
	}

	// editGen change rejects stale snapshot.
	gen, hashes = st.verificationSnapshot(dir)
	st.recordEditedFile("b.go")
	if st.markVerifiedIfFresh(dir, gen, hashes) {
		t.Fatalf("expected false when editGen changed")
	}

	// Concurrent markVerifiedIfFresh and recordEditedFile under -race.
	f2 := filepath.Join(dir, "b.go")
	if err := os.WriteFile(f2, []byte("package b\n"), 0o600); err != nil {
		t.Fatalf("write b.go: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				g, h := st.verificationSnapshot(dir)
				_ = st.markVerifiedIfFresh(dir, g, h)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				st.recordEditedFile("a.go")
			}
		}()
	}
	wg.Wait()
}
