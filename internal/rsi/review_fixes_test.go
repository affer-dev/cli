package rsi

import (
	"path/filepath"
	"testing"
)

func TestEvalSeedPathRejectsEscapes(t *testing.T) {
	work := t.TempDir()
	for _, bad := range []string{"", ".", "..", "../x", "a/../../x", "/etc/passwd", "../../home/u/.bashrc"} {
		if _, err := evalSeedPath(work, bad); err == nil {
			t.Errorf("%q: expected rejection", bad)
		}
	}
	got, err := evalSeedPath(work, "src/a.go")
	if err != nil || got != filepath.Join(work, "src", "a.go") {
		t.Fatalf("valid path: got %q err %v", got, err)
	}
	if _, err := evalSeedPath(work, "..foo/x"); err != nil {
		t.Errorf("..foo is a normal name: %v", err)
	}
}
