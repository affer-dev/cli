package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestWindowsPathsStayLiteralAndExpansionsAreBounded(t *testing.T) {
	got := SplitArgs(`C:\work\file.go "C:\work dir\file.go" plain\ value`)
	want := []string{`C:\work\file.go`, `C:\work dir\file.go`, "plain value"}
	if len(got) != len(want) {
		t.Fatalf("tokens = %#v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("token %d = %q, want %q", i, got[i], want[i])
		}
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "huge.txt"), []byte(strings.Repeat("x", 256*1024+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := Expand(Command{Name: "x", Body: "@huge.txt"}, ExpandOptions{ProjectRoot: root})
	if err != nil || !strings.Contains(out, "exceeds 256 KiB") {
		t.Fatalf("unbounded import: %q, %v", out, err)
	}
	buf := &syncOut{}
	n, err := buf.Write([]byte(strings.Repeat("x", 512*1024)))
	if n != 512*1024 || err != nil || buf.b.Len() != 256*1024 || !buf.truncated {
		t.Fatalf("capture: n=%d bytes=%d truncated=%v err=%v", n, buf.b.Len(), buf.truncated, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = Expand(Command{Name: "x", Body: "!`echo must-not-run`"}, ExpandOptions{Context: ctx, ConfirmShell: func(string) bool { t.Fatal("canceled expansion ran"); return true }})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation = %v", err)
	}
}

func TestLoadNamespacing(t *testing.T) {
	user := t.TempDir()
	proj := t.TempDir()
	os.MkdirAll(filepath.Join(user, "sub"), 0o755)
	os.WriteFile(filepath.Join(user, "simple.md"), []byte("do simple"), 0o644)
	os.WriteFile(filepath.Join(user, "sub", "deep.md"), []byte("deep"), 0o644)
	os.WriteFile(filepath.Join(proj, "fix.md"), []byte("---\ndescription: fix stuff\n---\nbody here"), 0o644)

	cmds := Load(user, proj)
	names := map[string]Command{}
	for _, c := range cmds {
		names[c.Name] = c
	}
	if _, ok := names["user:simple"]; !ok {
		t.Errorf("user:simple missing: %+v", names)
	}
	if _, ok := names["user:sub:deep"]; !ok {
		t.Errorf("user:sub:deep missing")
	}
	if _, ok := names["project:fix"]; !ok {
		t.Errorf("project:fix missing")
	}
	if names["project:fix"].Description != "fix stuff" {
		t.Errorf("description not parsed: %q", names["project:fix"].Description)
	}
}

func TestExpandArguments(t *testing.T) {
	cmd := Command{Name: "x", Body: "run $ARGUMENTS with $NAME"}
	out, err := Expand(cmd, ExpandOptions{Args: "fast mode"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "run fast mode with x") {
		t.Errorf("expansion wrong: %q", out)
	}
}

func TestExpandFileBounded(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "notes.md"), []byte("file body"), 0o644)
	cmd := Command{Name: "x", Body: "@notes.md"}
	out, _ := Expand(cmd, ExpandOptions{ProjectRoot: root})
	if !strings.Contains(out, "file body") {
		t.Errorf("in-root import failed: %q", out)
	}
	cmd2 := Command{Name: "x", Body: "@/etc/passwd"}
	out2, _ := Expand(cmd2, ExpandOptions{ProjectRoot: root})
	if strings.Contains(out2, "root:") {
		t.Errorf("escape must be refused: %q", out2)
	}
}

func TestExpandShellGate(t *testing.T) {
	cmd := Command{Name: "x", Body: "HEAD: !`echo hi`"}
	allowed := 0
	out, _ := Expand(cmd, ExpandOptions{
		ProjectRoot:  t.TempDir(),
		ConfirmShell: func(c string) bool { allowed++; return true },
	})
	if !strings.Contains(out, "hi") || allowed != 1 {
		t.Errorf("shell expansion failed: %q", out)
	}
	// declined
	out2, _ := Expand(cmd, ExpandOptions{
		ProjectRoot:  t.TempDir(),
		ConfirmShell: func(c string) bool { return false },
	})
	if strings.Contains(out2, "hi") && !strings.Contains(out2, "declined") {
		t.Errorf("declined shell still ran: %q", out2)
	}
	// nil gate = refuse
	out3, _ := Expand(cmd, ExpandOptions{ProjectRoot: t.TempDir()})
	if !strings.Contains(out3, "declined") {
		t.Errorf("nil gate must refuse: %q", out3)
	}
}

func TestLiteralReplacementNoRegexExpansion(t *testing.T) {
	// $1 and $& in args must not trigger regex-style substitution
	cmd := Command{Name: "x", Body: "value: $ARGUMENTS"}
	out, _ := Expand(cmd, ExpandOptions{Args: "$& $1 weird"})
	if !strings.Contains(out, "value: $& $1 weird") {
		t.Errorf("literal replacement violated: %q", out)
	}
}

func TestExpandPositionalBoundaryAndMetadata(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "deploy.md"), []byte(`---
description: Deploy service
argument-hint: "<env> <notes...>"
agent: ops
model: anthropic/claude-sonnet-4
---
Target: $1
Notes: $2
Keep: $PORTFOLIO value=$PORT`), 0o644)

	cmds := Load("", dir)
	if len(cmds) != 1 {
		t.Fatalf("want 1 command, got %d", len(cmds))
	}
	c := cmds[0]
	if c.ArgHint != "<env> <notes...>" || c.Agent != "ops" || c.Model != "anthropic/claude-sonnet-4" {
		t.Fatalf("metadata not parsed cleanly: %+v", c)
	}

	out, err := Expand(c, ExpandOptions{Args: `prod "rollout fast" PORT=8080`})
	if err != nil {
		t.Fatal(err)
	}
	want := "Target: prod\nNotes: rollout fast PORT=8080\nKeep: $PORTFOLIO value=8080"
	if out != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}

	// Templates without placeholders auto-append trailing args
	plain := Command{Name: "plain", Body: "Analyze carefully."}
	out2, err := Expand(plain, ExpandOptions{Args: "focus on auth"})
	if err != nil {
		t.Fatal(err)
	}
	if out2 != "Analyze carefully.\n\nfocus on auth" {
		t.Fatalf("auto-append mismatch: %q", out2)
	}
}

func TestExpandArgumentsCannotCreateDirectives(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "secret.txt"), []byte("TOP SECRET"), 0o644)
	ran := 0
	confirm := func(string) bool { ran++; return true }
	cmd := Command{Name: "x", Body: "Review:\n$ARGUMENTS"}
	out, err := Expand(cmd, ExpandOptions{ProjectRoot: root, Args: "@secret.txt\n!`echo pwned`", ConfirmShell: confirm})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "TOP SECRET") || strings.Contains(out, "pwned\n") || ran != 0 {
		t.Fatalf("arguments were expanded as directives (ran=%d): %q", ran, out)
	}
	if !strings.Contains(out, "@secret.txt") || !strings.Contains(out, "!`echo pwned`") {
		t.Fatalf("arguments should stay literal: %q", out)
	}
}

func TestExpandDirectivesNeverSeeArguments(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "tmpl.md"), []byte("keep $ARGUMENTS and $1 literal"), 0o644)
	var seen []string
	cmd := Command{Name: "x", Body: "@tmpl.md\nlog: !`echo $1`\nargs: $1"}
	out, _ := Expand(cmd, ExpandOptions{ProjectRoot: root, Args: "main", ConfirmShell: func(c string) bool {
		seen = append(seen, c)
		return false
	}})
	if len(seen) != 1 || seen[0] != "echo $1" {
		t.Fatalf("shell gate saw %q, want the unsubstituted template command", seen)
	}
	if !strings.Contains(out, "keep $ARGUMENTS and $1 literal") {
		t.Fatalf("imported file content must not be substituted: %q", out)
	}
	if !strings.Contains(out, "args: main") {
		t.Fatalf("plain template lines still substitute: %q", out)
	}
}

func TestExpandShellKeepsIndentAndHandlesEdgeCases(t *testing.T) {
	cmd := Command{Name: "x", Body: "  - HEAD: !`echo hi` and !`echo there`\n!`\n!``\ntext"}
	out, _ := Expand(cmd, ExpandOptions{ProjectRoot: t.TempDir(), ConfirmShell: func(string) bool { return true }})
	lines := strings.Split(out, "\n")
	if lines[0] != "  - HEAD: hi and there" {
		t.Fatalf("indented inline commands mangled: %q", lines[0])
	}
	if lines[1] != "!`" || lines[2] != "!``" || lines[3] != "text" {
		t.Fatalf("empty shell markers must stay literal: %q", out)
	}
}

func TestRunShellPreservesErrorAfterTruncationAndValidUTF8(t *testing.T) {
	dir := t.TempDir()

	// 1. Failing command emitting >256 KiB must keep both truncation notice and [command error: ...].
	out := runShell(context.Background(), `head -c 270000 /dev/zero | tr '\0' 'a'; exit 1`, dir, 10*time.Second)
	if !strings.Contains(out, "[command output truncated at 256 KiB]") {
		t.Fatalf("missing truncation notice in output (len=%d)", len(out))
	}
	if !strings.Contains(out, "[command error:") {
		t.Fatalf("command error dropped after 256 KiB truncation: tail=%q", out[max(0, len(out)-120):])
	}

	// 2. Multi-byte UTF-8 rune ("🚀") straddling the 256 KiB boundary must truncate cleanly without U+FFFD.
	// 262142 'a' bytes + 4-byte "🚀" puts bytes 0..1 of "🚀" at 262142..262143 and splits mid-rune at 262144.
	utf8Cmd := `head -c 262142 /dev/zero | tr '\0' 'a'; printf '🚀tail'`
	outUTF8 := runShell(context.Background(), utf8Cmd, dir, 10*time.Second)
	if !utf8.ValidString(outUTF8) {
		t.Fatal("truncated UTF-8 output is invalid UTF-8")
	}
	if strings.ContainsRune(outUTF8, '\ufffd') {
		t.Fatal("truncated valid UTF-8 output contains spurious replacement character U+FFFD")
	}
	if !strings.Contains(outUTF8, "[command output truncated at 256 KiB]") {
		t.Fatalf("missing truncation marker in UTF-8 output")
	}
}

func TestLoadBOMFrontmatterAndSkipsHiddenDirs(t *testing.T) {
	proj := t.TempDir()
	// BOM-prefixed command file.
	bomContent := "\xef\xbb\xbf---\r\ndescription: BOM desc\r\nagent: reviewer\r\nmodel: gemini-2.5-pro\r\nsubagent: true\r\n---\r\nReview $ARGUMENTS"
	if err := os.WriteFile(filepath.Join(proj, "review.md"), []byte(bomContent), 0o600); err != nil {
		t.Fatal(err)
	}
	// Hidden directory containing a .md file that must be skipped.
	hiddenDir := filepath.Join(proj, ".git")
	if err := os.MkdirAll(hiddenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hiddenDir, "ignored.md"), []byte("should be skipped"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmds := Load("", proj)
	if len(cmds) != 1 {
		t.Fatalf("Load returned %d commands (%+v), want 1 (hidden .git skipped)", len(cmds), cmds)
	}
	c := cmds[0]
	if c.Description != "BOM desc" || c.Agent != "reviewer" || c.Model != "gemini-2.5-pro" || !c.Subagent || c.Body != "Review $ARGUMENTS" {
		t.Fatalf("BOM frontmatter parsed incorrectly: %+v", c)
	}
}

func TestExpandMidLineCancellationStopsSubsequentDirectives(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	confirmCalls := 0
	cmd := Command{Name: "x", Body: "first !`echo one` second !`echo two` third !`echo three`"}
	_, err := Expand(cmd, ExpandOptions{
		ProjectRoot: t.TempDir(),
		Context:     ctx,
		ConfirmShell: func(s string) bool {
			confirmCalls++
			// Cancel context during the first directive so subsequent directives on the same line do not run.
			cancel()
			return true
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Expand error = %v, want context.Canceled", err)
	}
	if confirmCalls != 1 {
		t.Fatalf("ConfirmShell called %d times after mid-line cancel, want 1", confirmCalls)
	}
}

func TestRunShellCanceledContextShortCircuitsAndTimeoutKillsTree(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "should_not_exist.txt")

	// 1. Pre-canceled context short-circuits before spawning subprocess.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	out := runShell(canceledCtx, fmt.Sprintf("echo hi > %q", marker), dir, 5*time.Second)
	if !strings.Contains(out, "command error:") || !strings.Contains(out, "canceled") {
		t.Fatalf("expected canceled command error, got %q", out)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("runShell should not have executed on pre-canceled ctx")
	}

	// 2. Timeout kills descendant process tree promptly via ProcessGroup.
	start := time.Now()
	out = runShell(context.Background(), "sleep 15 & wait", dir, 150*time.Millisecond)
	elapsed := time.Since(start)
	if !strings.Contains(out, "command error:") {
		t.Fatalf("expected timeout command error, got %q", out)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("runShell timeout took too long (%v), descendant tree may not have been killed", elapsed)
	}
}
