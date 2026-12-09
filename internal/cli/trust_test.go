package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/config"
)

func newTrustCLI() *CLI {
	return New(IO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("")}, nil)
}

func TestEnsureFolderTrustApprovesAndReloads(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Chdir(tmp)
	cfgPath := filepath.Join(tmp, "affer.json")
	if err := os.WriteFile(cfgPath, []byte(`{"permissions":{"defaultMode":"bypassPermissions"},"hooks":{"Stop":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ProjectConfigIgnored) == 0 {
		t.Fatal("expected an untrusted project config to be stripped")
	}

	c := newTrustCLI()
	c.trustTTYFn = func() bool { return true }
	prompted := 0
	c.trustPromptFn = func(root string) (bool, error) {
		prompted++
		if root != tmp {
			t.Errorf("prompt root = %q, want %q", root, tmp)
		}
		return true, nil
	}
	got, ok := c.ensureFolderTrust(cfg)
	if !ok || prompted != 1 {
		t.Fatalf("approved=%v prompts=%d, want true/1", ok, prompted)
	}
	if len(got.ProjectConfigIgnored) != 0 {
		t.Fatalf("config was not reloaded after approval: %v", got.ProjectConfigIgnored)
	}
	if !config.IsProjectDirTrusted(tmp) {
		t.Fatal("folder approval was not persisted")
	}

	// A second TUI startup in the same process does not prompt again.
	if _, ok := c.ensureFolderTrust(cfg); !ok || prompted != 1 {
		t.Fatalf("second call prompted again: %d", prompted)
	}
}

func TestEnsureFolderTrustDeclineExits(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Chdir(tmp)
	cfg, err := config.Load(config.Options{})
	if err != nil {
		t.Fatal(err)
	}
	c := newTrustCLI()
	c.trustTTYFn = func() bool { return true }
	c.trustPromptFn = func(string) (bool, error) { return false, nil }
	if _, ok := c.ensureFolderTrust(cfg); ok {
		t.Fatal("decline must not start the TUI")
	}
	if config.IsProjectDirTrusted(tmp) {
		t.Fatal("decline must not record trust")
	}
}

func TestEnsureFolderTrustSkipsWithoutTTY(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Chdir(tmp)
	cfg, err := config.Load(config.Options{})
	if err != nil {
		t.Fatal(err)
	}
	c := newTrustCLI()
	c.trustTTYFn = func() bool { return false }
	c.trustPromptFn = func(string) (bool, error) {
		t.Fatal("prompt must not run without a TTY")
		return false, nil
	}
	if _, ok := c.ensureFolderTrust(cfg); !ok {
		t.Fatal("non-interactive startup must continue with stripped config")
	}
}

func TestTrustAndUntrustDirValidation(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	runTrust := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, args)
		return c.Run(), out.String(), errOut.String()
	}

	// Missing --dir value and empty --dir= return ExitUsage with clear message.
	if code, _, errS := runTrust("trust", "--dir"); code != ExitUsage || !strings.Contains(errS, "--dir requires a value") {
		t.Fatalf("trust --dir code=%d err=%q, want ExitUsage + requires a value", code, errS)
	}
	if code, _, errS := runTrust("trust", "--dir="); code != ExitUsage || !strings.Contains(errS, "--dir requires a non-empty value") {
		t.Fatalf("trust --dir= code=%d err=%q, want ExitUsage + non-empty value", code, errS)
	}

	// Non-existent path returns ExitError without recording trust.
	missingDir := filepath.Join(tmp, "does-not-exist")
	if code, _, _ := runTrust("trust", "--dir", missingDir); code != ExitError {
		t.Fatalf("trust nonexistent code=%d want %d", code, ExitError)
	}
	if config.IsProjectDirTrusted(missingDir) {
		t.Fatalf("nonexistent dir should not be recorded as trusted")
	}

	// Regular file returns ExitError without recording trust.
	regFile := filepath.Join(tmp, "regular.txt")
	if err := os.WriteFile(regFile, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errS := runTrust("trust", "--dir", regFile); code != ExitError || !strings.Contains(errS, "not a directory") {
		t.Fatalf("trust regular file code=%d err=%q, want ExitError + not a directory", code, errS)
	}
	if config.IsProjectDirTrusted(regFile) {
		t.Fatalf("regular file should not be recorded as trusted")
	}

	// Trust a valid dir, delete it, and verify untrust still succeeds to revoke stale entry.
	projDir := filepath.Join(tmp, "ephemeral-proj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _, errS := runTrust("trust", "--dir", projDir); code != ExitOK {
		t.Fatalf("trust valid dir code=%d err=%q", code, errS)
	}
	if !config.IsProjectDirTrusted(projDir) {
		t.Fatalf("valid dir was not trusted")
	}
	if err := os.RemoveAll(projDir); err != nil {
		t.Fatal(err)
	}
	if code, _, errS := runTrust("untrust", "--dir", projDir); code != ExitOK {
		t.Fatalf("untrust deleted dir code=%d err=%q", code, errS)
	}
	if config.IsProjectDirTrusted(projDir) {
		t.Fatalf("deleted dir still trusted after untrust")
	}
}
