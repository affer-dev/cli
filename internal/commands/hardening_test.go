package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCRLFWithoutFrontmatterExpandsCleanly(t *testing.T) {
	dir := t.TempDir()
	raw := "Line one: $ARGUMENTS\r\nLine two\r\nLine three\rLine four"
	if err := os.WriteFile(filepath.Join(dir, "win.md"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	cmds := Load("", dir)
	if len(cmds) != 1 {
		t.Fatalf("loaded %d commands, want 1", len(cmds))
	}
	if strings.Contains(cmds[0].Body, "\r") {
		t.Fatalf("loaded body still contains CR: %q", cmds[0].Body)
	}
	out, err := Expand(cmds[0], ExpandOptions{Args: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "\r") {
		t.Fatalf("expanded output still contains CR: %q", out)
	}
	want := "Line one: hello\nLine two\nLine three\nLine four"
	if out != want {
		t.Fatalf("got %q, want %q", out, want)
	}
}

func TestFrontmatterBalancedQuoteStripping(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{`"simple"`, `simple`},
		{`'single'`, `single`},
		{`""inner""`, `"inner"`},
		{`"say 'hi'"`, `say 'hi'`},
		{`"mismatched'`, `"mismatched'`},
		{`trailing"`, `trailing"`},
		{`'leading`, `'leading`},
		{`""`, ``},
		{`"`, `"`},
	}
	for _, tc := range cases {
		if got := stripBalancedQuotes(tc.in); got != tc.want {
			t.Errorf("stripBalancedQuotes(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	dir := t.TempDir()
	content := "---\r\ndescription: \"say 'hello'\"\r\nargument-hint: \"\"nested\"\"\r\nagent: \"unmatched'\r\n---\r\nbody"
	if err := os.WriteFile(filepath.Join(dir, "q.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cmds := Load("", dir)
	if len(cmds) != 1 {
		t.Fatalf("loaded %d commands, want 1", len(cmds))
	}
	c := cmds[0]
	if c.Description != "say 'hello'" {
		t.Errorf("Description = %q, want %q", c.Description, "say 'hello'")
	}
	if c.ArgHint != `"nested"` {
		t.Errorf("ArgHint = %q, want %q", c.ArgHint, `"nested"`)
	}
	if c.Agent != `"unmatched'` {
		t.Errorf("Agent = %q, want %q", c.Agent, `"unmatched'`)
	}
}

func TestLoadSkipsOversizedCommandFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "small.md"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "huge.md"), []byte(strings.Repeat("x", maxCommandFileBytes+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	cmds := Load("", dir)
	if len(cmds) != 1 || cmds[0].Name != "project:small" {
		t.Fatalf("expected only project:small to load, got %+v", cmds)
	}
}

func TestRunShellTimeoutKillsGrandchild(t *testing.T) {
	start := time.Now()
	out, err := Expand(Command{Name: "x", Body: "out: !`sleep 30 & sleep 30 & wait`"}, ExpandOptions{
		ProjectRoot:  t.TempDir(),
		ConfirmShell: func(string) bool { return true },
		ShellTimeout: 150 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected expand error: %v", err)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("runShell timeout hung for %v (grandchild not killed)", elapsed)
	}
	if !strings.Contains(out, "[command error:") {
		t.Fatalf("expected command error marker on timeout, got %q", out)
	}
}

func TestWithinAndNormalizeWindowsDrive(t *testing.T) {
	driveCases := []struct {
		in, want string
	}{
		{`c:\Users\dev\repo`, `C:\Users\dev\repo`},
		{`C:\Users\dev\repo`, `C:\Users\dev\repo`},
		{`d:/work/file.go`, `D:/work/file.go`},
		{`e:`, `E:`},
		{`/usr/local/bin`, `/usr/local/bin`},
		{`relative/path`, `relative/path`},
		{`a:notadriveroot`, `a:notadriveroot`},
	}
	for _, tc := range driveCases {
		if got := normalizeWindowsDrive(tc.in); got != tc.want {
			t.Errorf("normalizeWindowsDrive(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	root := t.TempDir()
	inside := filepath.Join(root, "sub", "file.txt")
	outside := filepath.Join(filepath.Dir(root), "other.txt")
	if !within(root, inside) {
		t.Errorf("within(%q, %q) = false, want true", root, inside)
	}
	if !within(root, root) {
		t.Errorf("within(%q, %q) = false, want true", root, root)
	}
	if within(root, outside) {
		t.Errorf("within(%q, %q) = true, want false", root, outside)
	}
}
