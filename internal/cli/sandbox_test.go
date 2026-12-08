package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSandboxCLIFlagParsing(t *testing.T) {
	flags, rc := parseRunFlagsWithDiscard([]string{"--sandbox=read-only", "hello"})
	if rc >= 0 || flags.SandboxMode != "read-only" {
		t.Fatalf("flags=%+v rc=%d", flags, rc)
	}

	flags2, rc2 := parseRunFlagsWithDiscard([]string{"--sandbox", "danger-full-access", "hello"})
	if rc2 >= 0 || flags2.SandboxMode != "danger-full-access" {
		t.Fatalf("flags=%+v rc=%d", flags2, rc2)
	}

	_, rcBad := parseRunFlagsWithDiscard([]string{"--sandbox=nope", "hello"})
	if rcBad != ExitUsage {
		t.Fatalf("expected ExitUsage (%d) on bad --sandbox, got %d", ExitUsage, rcBad)
	}

	code, out := runMain(t, "--sandbox=bogus", "doctor")
	if code != ExitUsage || !strings.Contains(out, "invalid sandbox mode") {
		t.Fatalf("global bad --sandbox: code=%d out=%s", code, out)
	}

	codeHelp, helpOut := runMain(t, "--help")
	if codeHelp != ExitOK || !strings.Contains(helpOut, "--sandbox") {
		t.Fatalf("global help missing --sandbox: code=%d out=%s", codeHelp, helpOut)
	}

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "affer.json")
	if err := os.WriteFile(cfgPath, []byte(`{"sandbox":{"mode":"workspace-write"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(IO{Stdout: &strings.Builder{}, Stderr: &strings.Builder{}, Stdin: strings.NewReader("")},
		[]string{"--config", cfgPath, "--sandbox=read-only", "doctor"})
	c.Run()
	if c.SandboxMode != "read-only" {
		t.Fatalf("CLI SandboxMode = %q, want read-only", c.SandboxMode)
	}
	loaded, err := c.loadConfig()
	if err != nil || loaded.Sandbox.Mode != "read-only" {
		t.Fatalf("loadConfig sandbox override failed: cfg=%+v err=%v", loaded, err)
	}
}
