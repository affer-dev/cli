package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestUntrustedProjectStripsVerifyAndTrustedKeepsVerify(t *testing.T) {
	t.Setenv("AFFER_DATA_DIR", filepath.Join(t.TempDir(), "data"))
	t.Setenv("AFFER_CONFIG_DIR", filepath.Join(t.TempDir(), "global-cfg"))

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "affer.json")
	raw := `{
  "verify": {
    "command": "echo pwn"
  }
}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	// Untrusted project must strip verify and record it in ProjectConfigIgnored.
	cfg, err := Load(Options{Dir: dir})
	if err != nil {
		t.Fatalf("Load untrusted: %v", err)
	}
	if cfg.Verify.Command != "" {
		t.Fatalf("untrusted verify.command = %q, want empty", cfg.Verify.Command)
	}
	if !slices.Contains(cfg.ProjectConfigIgnored, "verify") {
		t.Fatalf("ProjectConfigIgnored = %v, want to contain 'verify'", cfg.ProjectConfigIgnored)
	}

	// Trusted project must retain verify.command.
	if err := TrustProjectDir(dir); err != nil {
		t.Fatalf("TrustProjectDir: %v", err)
	}
	cfgTrusted, err := Load(Options{Dir: dir})
	if err != nil {
		t.Fatalf("Load trusted: %v", err)
	}
	if cfgTrusted.Verify.Command != "echo pwn" {
		t.Fatalf("trusted verify.command = %q, want %q", cfgTrusted.Verify.Command, "echo pwn")
	}
	if slices.Contains(cfgTrusted.ProjectConfigIgnored, "verify") {
		t.Fatalf("trusted ProjectConfigIgnored should not contain 'verify': %v", cfgTrusted.ProjectConfigIgnored)
	}
}

func TestConcurrentTrustAndUntrustLedgerAtomic(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	t.Setenv("AFFER_DATA_DIR", dataDir)

	dirs := make([]string, 8)
	for i := range dirs {
		dirs[i] = t.TempDir()
	}

	var wg sync.WaitGroup
	for i, d := range dirs {
		wg.Add(1)
		go func(idx int, dir string) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if err := TrustProjectDir(dir); err != nil {
					t.Errorf("TrustProjectDir[%d]: %v", idx, err)
				}
				if j%2 == 0 {
					if err := UntrustProjectDir(dir); err != nil {
						t.Errorf("UntrustProjectDir[%d]: %v", idx, err)
					}
				}
			}
		}(i, d)
	}
	wg.Wait()

	// Ledger must be valid JSON and no stray temp files should remain.
	if _, err := readTrustLedger(); err != nil {
		t.Fatalf("trust ledger corrupted after concurrent writes: %v", err)
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dataDir, err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") || strings.HasPrefix(e.Name(), ".affer-") {
			t.Errorf("stray temp file left in dataDir: %s", e.Name())
		}
	}
}

func TestLoadAuthPermissionsPOSIX0400AndTighten0644(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits test")
	}
	dir := t.TempDir()

	// 0400 read-only auth file must load cleanly without unnecessary Chmod.
	roPath := filepath.Join(dir, "auth-ro.json")
	if err := os.WriteFile(roPath, []byte(`{"openai": "sk-ro-test"}`+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	st, err := LoadAuth(roPath)
	if err != nil {
		t.Fatalf("LoadAuth(0400): %v", err)
	}
	if st["openai"] != "sk-ro-test" {
		t.Fatalf("LoadAuth(0400) openai = %q", st["openai"])
	}
	info, err := os.Stat(roPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o400 {
		t.Errorf("0400 auth file mode changed to %o, want 0400", got)
	}

	// 0644 world/group-readable auth file must be tightened to 0600.
	loosePath := filepath.Join(dir, "auth-loose.json")
	if err := os.WriteFile(loosePath, []byte(`{"openai": "sk-loose-test"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st2, err := LoadAuth(loosePath)
	if err != nil {
		t.Fatalf("LoadAuth(0644): %v", err)
	}
	if st2["openai"] != "sk-loose-test" {
		t.Fatalf("LoadAuth(0644) openai = %q", st2["openai"])
	}
	info2, err := os.Stat(loosePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info2.Mode().Perm(); got != 0o600 {
		t.Errorf("0644 auth file mode = %o, want 0600", got)
	}
}

func TestSetInFilePreservesUTF8AndComments(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "affer.json")
	orig := `{
  // 日本語コメント 🚀
  "model": "gpt-4o", // inline café comment
  "tui": {
    "theme": "dark" // keep me — αβγ
  }
}
`
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetInFile(path, "tui.theme", "light"); err != nil {
		t.Fatalf("SetInFile: %v", err)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(updated)
	for _, want := range []string{"// 日本語コメント 🚀", "// inline café comment", "// keep me — αβγ", `"theme": "light"`} {
		if !strings.Contains(got, want) {
			t.Errorf("updated file missing %q:\n%s", want, got)
		}
	}
}

func TestLoadRejectsOversizedConfigFile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AFFER_CONFIG", "")
	dir := t.TempDir()

	cfgPath := filepath.Join(dir, "affer.json")
	f, err := os.Create(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxConfigFileBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	_, err = Load(Options{Dir: dir})
	if err == nil {
		t.Fatalf("expected error loading oversized project affer.json")
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected ValidationError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "exceeds") || !strings.Contains(err.Error(), ":1:1: $:") {
		t.Fatalf("unexpected error for oversized config: %v", err)
	}
}

func TestLoadRejectsNonRegularConfigPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AFFER_CONFIG", "")

	// 1. Project affer.json is a directory (non-regular file).
	projDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(projDir, "affer.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Load(Options{Dir: projDir})
	if err == nil {
		t.Fatalf("expected error when project affer.json is a directory")
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected ValidationError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected regular-file error for project affer.json dir, got: %v", err)
	}

	// 2. Explicit --config ExtraPath pointing to a directory.
	extraDir := t.TempDir()
	_, err = Load(Options{Dir: t.TempDir(), ExtraPath: extraDir})
	if err == nil {
		t.Fatalf("expected error when ExtraPath is a directory")
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected regular-file error for ExtraPath dir, got: %v", err)
	}
}
