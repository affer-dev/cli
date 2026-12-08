package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/paths"
)

func TestGrepBlocksSymlinkEscapeAndFileLevelDeny(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	workspace := t.TempDir()
	outside := t.TempDir()

	// Readable file inside workspace.
	if err := os.WriteFile(filepath.Join(workspace, "visible.go"), []byte("package main\n// NEEDLE_TOKEN visible\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Denied file inside workspace (matches file-level Read(**/*.env) deny rule).
	if err := os.WriteFile(filepath.Join(workspace, ".env"), []byte("API_SECRET=NEEDLE_TOKEN_ENV\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "sub", "prod.env"), []byte("DB_PASS=NEEDLE_TOKEN_SUBENV\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Outside file referenced via symlink inside workspace.
	outsideSecret := filepath.Join(outside, "escaped.go")
	if err := os.WriteFile(outsideSecret, []byte("package outside\n// NEEDLE_TOKEN_ESCAPED\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(workspace, "escape_link.go")); err != nil {
		t.Fatal(err)
	}

	policy := paths.CompilePathPolicy(paths.PathPolicyConfig{
		Root:             workspace,
		ReadDenyPatterns: []string{"**/*.env", ".env"},
	})
	ctx := &Context{
		Root:       workspace,
		ReadPolicy: policy,
	}
	reg := NewRegistry()

	for _, mode := range []string{"content", "files", "count"} {
		t.Run(mode, func(t *testing.T) {
			res := reg.Run(ctx, "grep", `{"pattern":"NEEDLE_TOKEN","output_mode":"`+mode+`"}`)
			if res.IsErr {
				t.Fatalf("grep(%s) failed: %s", mode, res.Output)
			}
			if strings.Contains(res.Output, "NEEDLE_TOKEN_ESCAPED") || strings.Contains(res.Output, "escape_link.go") {
				t.Fatalf("grep(%s) leaked symlink escape outside workspace:\n%s", mode, res.Output)
			}
			if strings.Contains(res.Output, "NEEDLE_TOKEN_ENV") || strings.Contains(res.Output, "NEEDLE_TOKEN_SUBENV") || strings.Contains(res.Output, ".env") {
				t.Fatalf("grep(%s) leaked file-level denied .env:\n%s", mode, res.Output)
			}
			if mode == "count" {
				if !strings.Contains(res.Output, "1 matches") {
					t.Fatalf("grep(count) want 1 matches, got:\n%s", res.Output)
				}
			} else if !strings.Contains(res.Output, "visible.go") {
				t.Fatalf("grep(%s) missed visible.go:\n%s", mode, res.Output)
			}
		})
	}
}
