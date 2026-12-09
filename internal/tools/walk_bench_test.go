package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// buildLargeSyntheticTree creates a realistic large project tree (~6,000 files):
// - 40 packages x 100 files (.go + .txt) = 4,000 workspace files
// - 2,000 noise files inside $HOME/generated directories (.cache, Library, .cargo, dist)
func buildLargeSyntheticTree(tb testing.TB) string {
	tb.Helper()
	root := tb.TempDir()

	for pkg := 0; pkg < 40; pkg++ {
		dir := filepath.Join(root, "pkg", fmt.Sprintf("mod%02d", pkg), "sub")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			tb.Fatal(err)
		}
		for i := 0; i < 50; i++ {
			goFile := filepath.Join(dir, fmt.Sprintf("file_%03d.go", i))
			src := fmt.Sprintf("package sub\n\n// Func%d handles work.\nfunc Func%d() int { return %d }\n", i, i, i)
			if err := os.WriteFile(goFile, []byte(src), 0o644); err != nil {
				tb.Fatal(err)
			}
			txtFile := filepath.Join(dir, fmt.Sprintf("notes_%03d.txt", i))
			if err := os.WriteFile(txtFile, []byte("hello world\n"), 0o644); err != nil {
				tb.Fatal(err)
			}
		}
	}

	// Noise subtrees typical of $HOME or unignored build caches.
	for _, noise := range []string{"Library/Caches/app", ".cache/pip/wheels", ".cargo/registry/src", "dist/bundles"} {
		for sub := 0; sub < 10; sub++ {
			dir := filepath.Join(root, filepath.FromSlash(noise), fmt.Sprintf("s%02d", sub))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				tb.Fatal(err)
			}
			for i := 0; i < 50; i++ {
				p := filepath.Join(dir, fmt.Sprintf("blob_%03d.dat", i))
				if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
					tb.Fatal(err)
				}
			}
		}
	}

	return root
}

func BenchmarkGlobLargeTree(b *testing.B) {
	root := buildLargeSyntheticTree(b)
	reg := NewRegistry()
	ctx := &Context{Root: root}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := reg.Run(ctx, "glob", `{"pattern":"**/*.go"}`)
		if res.IsErr {
			b.Fatalf("glob error: %s", res.Output)
		}
	}
}

func BenchmarkLsLargeTree(b *testing.B) {
	root := buildLargeSyntheticTree(b)
	reg := NewRegistry()
	ctx := &Context{Root: root}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := reg.Run(ctx, "ls", `{"depth":2}`)
		if res.IsErr {
			b.Fatalf("ls error: %s", res.Output)
		}
	}
}

func BenchmarkRepoMapLargeTree(b *testing.B) {
	root := buildLargeSyntheticTree(b)
	dataDir := b.TempDir()
	reg := NewRegistry()
	ctx := &Context{Root: root, DataDir: dataDir}

	// Warm the disk cache once, then measure incremental repomap refresh.
	if res := reg.Run(ctx, "repomap", `{"budget":1500}`); res.IsErr {
		b.Fatalf("repomap warm error: %s", res.Output)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := reg.Run(ctx, "repomap", `{"budget":1500}`)
		if res.IsErr {
			b.Fatalf("repomap error: %s", res.Output)
		}
	}
}

func BenchmarkGrepDirectory(b *testing.B) {
	root := b.TempDir()
	for pkg := 0; pkg < 20; pkg++ {
		dir := filepath.Join(root, "pkg", fmt.Sprintf("mod%02d", pkg))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		for i := 0; i < 15; i++ {
			p := filepath.Join(dir, fmt.Sprintf("file_%02d.go", i))
			var sb [40]string
			for ln := range sb {
				if ln%10 == 5 {
					sb[ln] = fmt.Sprintf("\t// targetMatchToken_%d_%d\n", pkg, i)
				} else {
					sb[ln] = fmt.Sprintf("\tval%d := computeStep(%d)\n", ln, ln)
				}
			}
			content := "package mod\n\nfunc run() {\n"
			for _, l := range sb {
				content += l
			}
			content += "}\n"
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				b.Fatal(err)
			}
		}
	}

	reg := NewRegistry()
	ctx := &Context{Root: root}
	args := `{"pattern":"targetMatchToken_[0-9]+","output_mode":"content","context":2,"head_limit":200}`

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := reg.Run(ctx, "grep", args)
		if res.IsErr {
			b.Fatalf("grep error: %s", res.Output)
		}
	}
}
