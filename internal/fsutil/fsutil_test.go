package fsutil

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestReadBoundedRegularFile(t *testing.T) {
	dir := t.TempDir()

	// Missing file preserves os.ErrNotExist.
	_, _, err := ReadBoundedRegularFile(filepath.Join(dir, "missing.txt"), 1024)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing err = %v, want os.ErrNotExist", err)
	}

	// Regular file at exact boundary succeeds and returns FileInfo.
	payload := bytes.Repeat([]byte("a"), 64)
	exactPath := filepath.Join(dir, "exact.txt")
	if err := os.WriteFile(exactPath, payload, 0o600); err != nil {
		t.Fatalf("write exact: %v", err)
	}
	got, fi, err := ReadBoundedRegularFile(exactPath, 64)
	if err != nil {
		t.Fatalf("exact boundary err = %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("exact content mismatch")
	}
	if fi == nil || fi.Size() != 64 {
		t.Fatalf("unexpected FileInfo: %v", fi)
	}

	// Oversized file (maxBytes+1) returns ErrFileTooLarge.
	overPath := filepath.Join(dir, "over.txt")
	if err := os.WriteFile(overPath, bytes.Repeat([]byte("b"), 65), 0o600); err != nil {
		t.Fatalf("write over: %v", err)
	}
	if _, _, err := ReadBoundedRegularFile(overPath, 64); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("oversized err = %v, want ErrFileTooLarge", err)
	}

	// Directory returns ErrNotRegularFile.
	subDir := filepath.Join(dir, "sub")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, _, err := ReadBoundedRegularFile(subDir, 1024); !errors.Is(err, ErrNotRegularFile) {
		t.Fatalf("directory err = %v, want ErrNotRegularFile", err)
	}
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "a", "b", "file.txt")

	// Creates parent directories and writes file.
	if err := WriteFileAtomic(nested, []byte("first\n"), 0o640); err != nil {
		t.Fatalf("first WriteFileAtomic: %v", err)
	}
	got, err := os.ReadFile(nested)
	if err != nil {
		t.Fatalf("read first: %v", err)
	}
	if string(got) != "first\n" {
		t.Fatalf("got %q, want %q", string(got), "first\n")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(nested)
		if err != nil {
			t.Fatalf("stat first: %v", err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Fatalf("mode = %o, want 0640", info.Mode().Perm())
		}
	}

	// Overwrite with mode==0 preserves existing permissions and leaves no temp files.
	if err := WriteFileAtomic(nested, []byte("second\n"), 0); err != nil {
		t.Fatalf("second WriteFileAtomic: %v", err)
	}
	got, err = os.ReadFile(nested)
	if err != nil {
		t.Fatalf("read second: %v", err)
	}
	if string(got) != "second\n" {
		t.Fatalf("got %q, want %q", string(got), "second\n")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(nested)
		if err != nil {
			t.Fatalf("stat second: %v", err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Fatalf("preserved mode = %o, want 0640", info.Mode().Perm())
		}
	}

	entries, err := os.ReadDir(filepath.Dir(nested))
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "file.txt" {
		t.Fatalf("unexpected leftover files: %v", entries)
	}
}
