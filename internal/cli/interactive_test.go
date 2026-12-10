package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestCmdTUIHelpFlags(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		var out, errOut bytes.Buffer
		c := New(IO{Stdout: &out, Stderr: &errOut}, []string{"tui", flag})
		if code := c.Run(); code != ExitOK {
			t.Fatalf("afference tui %s: code=%d want ExitOK (out=%q err=%q)", flag, code, out.String(), errOut.String())
		}
		if !strings.Contains(out.String(), "usage: afference tui") {
			t.Fatalf("afference tui %s: stdout=%q, want usage text", flag, out.String())
		}
		if errOut.Len() != 0 {
			t.Fatalf("afference tui %s: unexpected stderr=%q", flag, errOut.String())
		}
	}
}

func TestCmdTUIEmptySessionAndResumeFlagsRejected(t *testing.T) {
	for _, arg := range []string{"--session=", "--resume=", "-s="} {
		var out, errOut bytes.Buffer
		c := New(IO{Stdout: &out, Stderr: &errOut}, []string{"tui", arg})
		if code := c.Run(); code != ExitUsage {
			t.Fatalf("afference tui %s: code=%d want ExitUsage (out=%q err=%q)", arg, code, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "requires a value") {
			t.Fatalf("afference tui %s: stderr=%q, want requires a value", arg, errOut.String())
		}
	}
}

func TestParseTUIFlagsEqualsAndEndOfFlags(t *testing.T) {
	var out, errOut bytes.Buffer

	flags, code := parseTUIFlags([]string{"--session=abc", "--", "-explain", "--not-a-flag"}, &out, &errOut)
	if code != -1 || flags == nil {
		t.Fatalf("parseTUIFlags(--session=abc -- -explain): code=%d err=%q", code, errOut.String())
	}
	if flags.SessionID != "abc" {
		t.Fatalf("SessionID = %q, want abc", flags.SessionID)
	}
	if got := strings.Join(flags.Prompt, " "); got != "-explain --not-a-flag" {
		t.Fatalf("Prompt = %q, want %q", got, "-explain --not-a-flag")
	}

	flags2, code2 := parseTUIFlags([]string{"--resume=xyz", "--offline", "-s=override"}, &out, &errOut)
	if code2 != -1 || flags2 == nil {
		t.Fatalf("parseTUIFlags(--resume=xyz): code=%d err=%q", code2, errOut.String())
	}
	if flags2.SessionID != "override" || !flags2.Offline {
		t.Fatalf("unexpected flags2: %+v", flags2)
	}
}
