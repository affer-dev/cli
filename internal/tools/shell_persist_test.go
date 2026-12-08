package tools

import (
	"strings"
	"testing"
	"time"
)

func persistentCtx(t *testing.T) (*Context, string) {
	t.Helper()
	dir := t.TempDir()
	cwd := dir
	st := newShellTable()
	t.Cleanup(st.Close)
	return &Context{Root: dir, Cwd: &cwd, Shells: st, SessionID: "persist-test"}, dir
}

// A command that exits while a grandchild still holds the output pipe must
// not stall until the tool timeout (the fastsh "pipe hang").
func TestBashGrandchildDoesNotHang(t *testing.T) {
	ctx, _ := newTestCtx(t)
	start := time.Now()
	res := run(t, ctx, "bash", `{"command":"sleep 15 & echo done","timeout":30000}`)
	elapsed := time.Since(start)
	if elapsed > 8*time.Second {
		t.Fatalf("grandchild-held pipe stalled Wait for %v: %q", elapsed, res.Output)
	}
	if res.IsErr || !strings.Contains(res.Output, "done") {
		t.Fatalf("unexpected result: %q", res.Output)
	}
}

func TestPersistentShellKeepsEnvAndCwd(t *testing.T) {
	ctx, dir := persistentCtx(t)
	res := run(t, ctx, "bash", `{"command":"export AFFER_T=hello42; mkdir -p sub; cd sub"}`)
	if res.IsErr {
		t.Fatalf("setup failed: %q", res.Output)
	}
	res = run(t, ctx, "bash", `{"command":"echo val=$AFFER_T; pwd"}`)
	if res.IsErr || !strings.Contains(res.Output, "val=hello42") {
		t.Fatalf("env did not persist: %q", res.Output)
	}
	if !strings.Contains(res.Output, "sub") {
		t.Fatalf("cwd did not persist: %q", res.Output)
	}
	if ctx.Cwd == nil || !strings.HasSuffix(*ctx.Cwd, "sub") {
		t.Fatalf("ctx.Cwd not synced: %v", ctx.Cwd)
	}
	// A non-persistent context in the same root starts at Root, not sub/.
	other := &Context{Root: dir, Shells: ctx.Shells, SessionID: "other"}
	res = run(t, other, "bash", `{"command":"pwd"}`)
	if strings.Contains(res.Output, "sub") {
		t.Fatalf("cwd leaked across sessions: %q", res.Output)
	}
}

func TestPersistentShellExitCodeAndStderr(t *testing.T) {
	ctx, _ := persistentCtx(t)
	res := run(t, ctx, "bash", `{"command":"echo oops >&2; exit 3"}`)
	if !res.IsErr {
		t.Fatalf("expected error result: %q", res.Output)
	}
	if !strings.Contains(res.Output, "oops") {
		t.Fatalf("stderr missing: %q", res.Output)
	}
	res = run(t, ctx, "bash", `{"command":"echo still-alive"}`)
	if res.IsErr || !strings.Contains(res.Output, "still-alive") {
		t.Fatalf("shell did not survive failing command: %q", res.Output)
	}
}

func TestPersistentShellTimeoutRestarts(t *testing.T) {
	ctx, _ := persistentCtx(t)
	start := time.Now()
	res := run(t, ctx, "bash", `{"command":"sleep 30","timeout":1000}`)
	elapsed := time.Since(start)
	if elapsed > 15*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
	if !strings.Contains(res.Output, "persistent shell was restarted") {
		t.Fatalf("expected restart notice: %q", res.Output)
	}
	res = run(t, ctx, "bash", `{"command":"echo back"}`)
	if res.IsErr || !strings.Contains(res.Output, "back") {
		t.Fatalf("shell did not respawn: %q", res.Output)
	}
}

func TestPersistentShellMultilineAndSubstitution(t *testing.T) {
	ctx, _ := persistentCtx(t)
	res := run(t, ctx, "bash", `{"command":"for i in 1 2 3; do\n  echo line$i\ndone"}`)
	if res.IsErr {
		t.Fatalf("multiline failed: %q", res.Output)
	}
	for _, want := range []string{"line1", "line2", "line3"} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("missing %q in %q", want, res.Output)
		}
	}
}
