package paths

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestHomeWalkCaseInsensitiveSkipsAndBFS(t *testing.T) {
	home := t.TempDir()
	origHome := userHomeDirFn
	userHomeDirFn = func() (string, error) { return home, nil }
	defer func() { userHomeDirFn = origHome }()

	if !IsBroadRoot(home) {
		t.Fatalf("expected IsBroadRoot(%q) = true", home)
	}
	if IsBroadRoot(filepath.Join(home, "Documents", "proj")) {
		t.Fatal("expected project subdirectory not to be broad root")
	}

	mkFile := func(rel string) {
		t.Helper()
		full := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Profile debris (mixed case) that MUST be skipped on broad roots.
	for _, junk := range []string{
		"appdata/Roaming/foo.go",
		"AppData/Local/bar.go",
		"OneDrive/sync.go",
		"OneDrive - Contoso/cloud.go",
		"scoop/apps/tool/a.go",
		".android/avd/b.go",
		"Application Data/legacy.go",
		"go/pkg/mod/cache.go",
	} {
		mkFile(junk)
	}

	// Deep nested file (depth 7) under a normal folder "aaa_deep" (lexicographically BEFORE "zzz_proj").
	mkFile("aaa_deep/l2/l3/l4/l5/l6/deep.go")
	// Shallow target file (depth 2) under "zzz_proj".
	mkFile("zzz_proj/main.go")

	var got []string
	depthCapped := false
	err := DefaultWalker().Walk(context.Background(), WalkRequest{
		Root:         home,
		Pattern:      "**/*.go",
		MaxDepth:     5,
		MaxMatches:   1,
		BreadthFirst: true,
		DepthCapped:  &depthCapped,
	}, func(e WalkEntry) error {
		got = append(got, e.Rel)
		return nil
	})
	if err != nil && err != ErrWalkMatchCap {
		t.Fatalf("Walk failed: %v", err)
	}
	if !slices.Equal(got, []string{"zzz_proj/main.go"}) {
		t.Fatalf("BFS should find shallow zzz_proj/main.go first and skip debris; got %v", got)
	}

	// Full depth-capped BFS without MaxMatches should mark depthCapped=true and omit depth-7 file.
	got = nil
	depthCapped = false
	err = DefaultWalker().Walk(context.Background(), WalkRequest{
		Root:         home,
		Pattern:      "**/*.go",
		MaxDepth:     5,
		BreadthFirst: true,
		DepthCapped:  &depthCapped,
	}, func(e WalkEntry) error {
		got = append(got, e.Rel)
		return nil
	})
	if err != nil {
		t.Fatalf("Walk failed: %v", err)
	}
	if !depthCapped {
		t.Fatal("expected DepthCapped=true due to aaa_deep exceeding depth 5")
	}
	if !slices.Equal(got, []string{"zzz_proj/main.go"}) {
		t.Fatalf("expected only shallow zzz_proj/main.go, got %v", got)
	}
}
