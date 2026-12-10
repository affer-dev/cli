package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `auth login` must not overwrite an unreadable auth.json (losing other keys).
func TestAuthLoginKeepsCorruptAuthFile(t *testing.T) {
	tmp := t.TempDir()
	cfgHome := filepath.Join(tmp, "cfg")
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")
	authPath := filepath.Join(cfgHome, "affer", "auth.json")
	if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
		t.Fatal(err)
	}
	corrupt := "{\"openai\": \"sk-keep\", oops\n"
	if err := os.WriteFile(authPath, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	c := New(IO{Stdout: &sb, Stderr: &sb, Stdin: strings.NewReader("")}, []string{"auth", "login", "anthropic", "sk-new"})
	if code := c.Run(); code == ExitOK {
		t.Fatalf("login over corrupt auth.json should fail; out=%s", sb.String())
	}
	got, _ := os.ReadFile(authPath)
	if string(got) != corrupt {
		t.Fatalf("auth.json was rewritten:\n%s", got)
	}
}

// Global flags after -c/--continue must still be parsed as global flags.
func TestContinueFlagKeepsParsingGlobalFlags(t *testing.T) {
	code, out := runMain(t, "-c", "--version")
	if code != ExitOK || !strings.Contains(out, "afference ") {
		t.Fatalf("afference -c --version: code=%d out=%q", code, out)
	}
}
