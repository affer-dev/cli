package index

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestPythonRelativeImportEdgesBoostRank(t *testing.T) {
	entries := []FileEntry{
		{Path: "pkg/sub/a.py", Language: "py", Imports: []string{".helper", "..common"}},
		{Path: "pkg/sub/b.py", Language: "py", Imports: []string{".helper", "..common"}},
		{Path: "pkg/sub/helper.py", Language: "py"},
		{Path: "pkg/common.py", Language: "py"},
		{Path: "pkg/sub/unused.py", Language: "py"},
	}

	ranked := rankFiles(t.TempDir(), entries, nil, Options{})
	scoreByPath := map[string]float64{}
	for _, rf := range ranked {
		scoreByPath[rf.Entry.Path] = rf.Score
	}

	if scoreByPath["pkg/sub/helper.py"] <= scoreByPath["pkg/sub/unused.py"] {
		t.Fatalf("expected relative .helper target to outrank unused.py: helper=%f unused=%f",
			scoreByPath["pkg/sub/helper.py"], scoreByPath["pkg/sub/unused.py"])
	}
	if scoreByPath["pkg/common.py"] <= scoreByPath["pkg/sub/unused.py"] {
		t.Fatalf("expected relative ..common target to outrank unused.py: common=%f unused=%f",
			scoreByPath["pkg/common.py"], scoreByPath["pkg/sub/unused.py"])
	}
}

func TestNormalizeGitNumstatPath(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"internal/foo.go", "internal/foo.go"},
		{"a/old.go => b/new.go", "b/new.go"},
		{"internal/{old => new}/x.go", "internal/new/x.go"},
		{"internal/{ => sub}/x.go", "internal/sub/x.go"},
		{"internal/{sub => }/x.go", "internal/x.go"},
		{"  ", ""},
	}
	for _, tc := range cases {
		if got := normalizeGitNumstatPath(tc.in); got != tc.want {
			t.Errorf("normalizeGitNumstatPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMatchesQueryCaseInsensitiveFields(t *testing.T) {
	e := FileEntry{
		Path: "internal/auth/TokenStore.go",
		Role: "Manages OAuth refresh lifecycle",
		Symbols: []Symbol{
			{Name: "RotateSessionKey"},
			{Name: "ValidateJWT"},
		},
	}

	if !matchesQuery(e, []string{"tokenstore"}) {
		t.Error("expected path match")
	}
	if !matchesQuery(e, []string{"oauth"}) {
		t.Error("expected role match")
	}
	if !matchesQuery(e, []string{"rotatesession"}) {
		t.Error("expected symbol match")
	}
	if matchesQuery(e, []string{"nonexistent", "other"}) {
		t.Error("unexpected false positive match")
	}
	if matchesQuery(e, nil) {
		t.Error("empty terms should not match")
	}
}

func BenchmarkRankFilesWithQuery(b *testing.B) {
	const numFiles = 200
	const symsPerFile = 30
	entries := make([]FileEntry, numFiles)
	for i := 0; i < numFiles; i++ {
		syms := make([]Symbol, symsPerFile)
		for j := 0; j < symsPerFile; j++ {
			syms[j] = Symbol{
				Kind: "func",
				Name: fmt.Sprintf("ComputeMetric_%03d_%02d", i, j),
				Line: j + 1,
			}
		}
		entries[i] = FileEntry{
			Path:     fmt.Sprintf("internal/pkg%02d/file_%03d.go", i%20, i),
			Language: "go",
			Role:     "Handles workspace indexing and ranking heuristics",
			Symbols:  syms,
		}
	}
	root := b.TempDir()
	opts := Options{Query: "ComputeMetric_150_12 ranking"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ranked := rankFiles(root, entries, nil, opts)
		if len(ranked) != numFiles {
			b.Fatalf("ranked len = %d", len(ranked))
		}
	}
}

func TestReadGoModulePathCommentsTabsAndQuotes(t *testing.T) {
	cases := []struct {
		name  string
		goMod string
		want  string
	}{
		{"inline_comment", "module github.com/acme/app // main\n\ngo 1.24\n", "github.com/acme/app"},
		{"tab_separated", "module\tgithub.com/acme/app\n\ngo 1.24\n", "github.com/acme/app"},
		{"quoted_path", "module \"github.com/acme/app\" // quoted\n\ngo 1.24\n", "github.com/acme/app"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(tc.goMod), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := readGoModulePath(dir); got != tc.want {
				t.Fatalf("readGoModulePath = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTSESMRelativeImportEdgesBoostRank(t *testing.T) {
	entries := []FileEntry{
		{Path: "src/a.ts", Language: "ts", Imports: []string{"./helper.js", "./widget.jsx", "./util.mjs"}},
		{Path: "src/b.ts", Language: "ts", Imports: []string{"./helper.js", "./widget.jsx", "./util.mjs"}},
		{Path: "src/helper.ts", Language: "ts"},
		{Path: "src/widget.tsx", Language: "ts"},
		{Path: "src/util.mts", Language: "ts"},
		{Path: "src/unused.ts", Language: "ts"},
	}

	ranked := rankFiles(t.TempDir(), entries, nil, Options{})
	scoreByPath := map[string]float64{}
	for _, rf := range ranked {
		scoreByPath[rf.Entry.Path] = rf.Score
	}
	for _, target := range []string{"src/helper.ts", "src/widget.tsx", "src/util.mts"} {
		if scoreByPath[target] <= scoreByPath["src/unused.ts"] {
			t.Fatalf("expected %s to outrank unused.ts: target=%f unused=%f",
				target, scoreByPath[target], scoreByPath["src/unused.ts"])
		}
	}
}
