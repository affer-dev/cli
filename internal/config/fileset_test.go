package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAtomicWriteOverwriteLeavesNoLeftovers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "affer.json")

	if err := atomicWrite(path, []byte(`{"first": true}`+"\n"), 0o600); err != nil {
		t.Fatalf("first atomicWrite: %v", err)
	}
	if err := atomicWrite(path, []byte(`{"second": true}`+"\n"), 0o600); err != nil {
		t.Fatalf("second atomicWrite: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "{\"second\": true}\n" {
		t.Fatalf("content = %q, want %q", string(got), "{\"second\": true}\n")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "affer.json" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("unexpected leftover files in dir: %v", names)
	}
}
