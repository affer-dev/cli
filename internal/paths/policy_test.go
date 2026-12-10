package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPathPolicyAllowRootConfinementAndAllowPathReadRules(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	addDir := filepath.Join(base, "extra")
	for _, d := range []string{root, outside, addDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	inFile := filepath.Join(root, "ok.go")
	denyFile := filepath.Join(root, "secret.env")
	outFile := filepath.Join(outside, "leak.go")
	addFile := filepath.Join(addDir, "extra.go")
	for _, f := range []string{inFile, denyFile, outFile, addFile} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	symOut := filepath.Join(root, "sym_out.go")
	if err := os.Symlink(outFile, symOut); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	pol := CompilePathPolicy(PathPolicyConfig{
		Root:             root,
		AdditionalDirs:   []string{addDir},
		ReadDenyPatterns: []string{"*.env"},
	})

	if !pol.AllowRoot(inFile) {
		t.Fatal("AllowRoot should allow file inside Root")
	}
	if !pol.AllowRoot(addFile) {
		t.Fatal("AllowRoot should allow file inside AdditionalDirs")
	}
	if pol.AllowRoot(outFile) {
		t.Fatal("AllowRoot should reject file outside workspace")
	}
	if pol.AllowRoot(symOut) {
		t.Fatal("AllowRoot should reject symlink resolving outside workspace")
	}
	if pol.AllowPath(denyFile) {
		t.Fatal("AllowPath should reject file matching ReadDenyPatterns")
	}
	if !pol.AllowPath(inFile) {
		t.Fatal("AllowPath should allow non-denied file")
	}
}
