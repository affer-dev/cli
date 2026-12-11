package tools

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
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

func TestBashAndPersistentShellScrubCredentials(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-leak-test")
	t.Setenv("GITHUB_TOKEN", "ghp-leak-test")
	t.Setenv("AFFER_SAFE_TEST_VAR", "visible-ok")

	// One-shot bash path (no SessionID).
	oneShotCtx, _ := newTestCtx(t)
	res := run(t, oneShotCtx, "bash", `{"command":"echo K=$OPENAI_API_KEY T=$GITHUB_TOKEN S=$AFFER_SAFE_TEST_VAR"}`)
	if res.IsErr {
		t.Fatalf("one-shot bash failed: %s", res.Output)
	}
	if strings.Contains(res.Output, "sk-leak-test") || strings.Contains(res.Output, "ghp-leak-test") {
		t.Fatalf("one-shot bash leaked credentials: %q", res.Output)
	}
	if !strings.Contains(res.Output, "S=visible-ok") {
		t.Fatalf("one-shot bash dropped safe env var: %q", res.Output)
	}

	// Persistent shell path.
	pctx, _ := persistentCtx(t)
	res = run(t, pctx, "bash", `{"command":"echo K=$OPENAI_API_KEY T=$GITHUB_TOKEN S=$AFFER_SAFE_TEST_VAR"}`)
	if res.IsErr {
		t.Fatalf("persistent bash failed: %s", res.Output)
	}
	if strings.Contains(res.Output, "sk-leak-test") || strings.Contains(res.Output, "ghp-leak-test") {
		t.Fatalf("persistent shell leaked credentials: %q", res.Output)
	}
	if !strings.Contains(res.Output, "S=visible-ok") {
		t.Fatalf("persistent shell dropped safe env var: %q", res.Output)
	}
}

func TestPersistentShellSetEDoesNotLeakAndDirSurvivesRespawn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh/bash test")
	}
	ctx, dir := persistentCtx(t)
	sub := filepath.Join(dir, "deep", "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Move into deep/sub and enable set -e.
	res := run(t, ctx, "bash", `{"command":"cd deep/sub && set -e && echo moved"}`)
	if res.IsErr || !strings.Contains(res.Output, "moved") {
		t.Fatalf("cd + set -e failed: %q", res.Output)
	}

	// 2. A subsequent failing command must NOT kill the shell due to leaked set -e.
	res = run(t, ctx, "bash", `{"command":"false; echo survived-after-false"}`)
	if res.IsErr || !strings.Contains(res.Output, "survived-after-false") {
		t.Fatalf("set -e leaked into subsequent command: %+v", res)
	}

	// 3. Force a timeout respawn and verify the respawned shell keeps deep/sub.
	res = run(t, ctx, "bash", `{"command":"sleep 30","timeout":500}`)
	if !strings.Contains(res.Output, "persistent shell was restarted") {
		t.Fatalf("expected restart after timeout: %q", res.Output)
	}
	res = run(t, ctx, "bash", `{"command":"pwd"}`)
	if res.IsErr || !strings.Contains(filepath.ToSlash(res.Output), "deep/sub") {
		t.Fatalf("respawned persistent shell reverted cwd: %q", res.Output)
	}
}

func TestPersistentShellCloseKillsBusyShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh/bash test")
	}
	ctx, _ := persistentCtx(t)
	// Warm up the shell so it exists in ctx.Shells.persist.
	if res := run(t, ctx, "bash", `{"command":"echo ready"}`); res.IsErr {
		t.Fatalf("warmup failed: %q", res.Output)
	}

	done := make(chan Result, 1)
	go func() {
		done <- NewRegistry().Run(ctx, "bash", `{"command":"sleep 30","timeout":30000}`)
	}()

	// Give the busy command a moment to start sleeping, then Close().
	time.Sleep(150 * time.Millisecond)
	start := time.Now()
	ctx.Shells.Close()

	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 4*time.Second {
			t.Fatalf("Close took too long to terminate busy shell: %v", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close skipped busy persistent shell and leaked sleep 30")
	}
}

func TestPersistentShellExitTeardownAndRespawn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh/bash test")
	}
	ctx, _ := persistentCtx(t)
	for _, cmd := range []string{"exit 0", "exit 7"} {
		res := run(t, ctx, "bash", `{"command":"`+cmd+`"}`)
		if !res.IsErr {
			t.Fatalf("%q: expected error result when shell exits, got %q", cmd, res.Output)
		}
		// Immediate next command must cleanly respawn and succeed without racing waitDone.
		next := run(t, ctx, "bash", `{"command":"echo respawned-ok"}`)
		if next.IsErr || !strings.Contains(next.Output, "respawned-ok") {
			t.Fatalf("after %q, immediate next command failed: %+v", cmd, next)
		}
	}
}

func TestPersistentShellCRLFNormalization(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh/bash test")
	}
	ctx, dir := persistentCtx(t)
	sub := filepath.Join(dir, "crlfsub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	res := run(t, ctx, "bash", `{"command":"cd crlfsub\r\necho crlf-ok\r\n"}`)
	if res.IsErr || !strings.Contains(res.Output, "crlf-ok") {
		t.Fatalf("CRLF command failed: %+v", res)
	}
	if ctx.Cwd == nil || !strings.HasSuffix(filepath.ToSlash(*ctx.Cwd), "/crlfsub") {
		t.Fatalf("CRLF command did not preserve pwd: %v", ctx.Cwd)
	}
}

func TestPersistentShellMarkerOverflowAndRespawn(t *testing.T) {
	// Unit-test readUntilMarker overflow directly.
	marker := "<<<AFFER_DONE_1:"
	overflowInput := marker + strings.Repeat("9", 9000)
	var out captureBuffer
	_, _, err := readUntilMarker(bufio.NewReader(strings.NewReader(overflowInput)), &out, marker)
	if err == nil || !strings.Contains(err.Error(), "marker overflow") {
		t.Fatalf("readUntilMarker overflow err = %v, want marker overflow", err)
	}

	// Verify spawn initializes lastAt and run tears down on EOF/exec error then respawns cleanly.
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh/bash test")
	}
	ctx, _ := persistentCtx(t)
	ps := ctx.Shells.persistent(ctx.SessionID, shellFor(ctx), ctx.ShellArgs)
	res := run(t, ctx, "bash", `{"command":"exec true"}`)
	if !res.IsErr {
		t.Fatalf("exec true expected shell error, got %q", res.Output)
	}
	ps.mu.Lock()
	wasDead := ps.dead && ps.cmd == nil
	lastAtZero := ps.lastAt.IsZero()
	ps.mu.Unlock()
	if !wasDead {
		t.Fatalf("expected shell to be torn down immediately on readUntilMarker error")
	}
	if lastAtZero {
		t.Fatalf("expected lastAt to be initialized")
	}
	next := run(t, ctx, "bash", `{"command":"echo clean-after-exec"}`)
	if next.IsErr || !strings.Contains(next.Output, "clean-after-exec") {
		t.Fatalf("respawn after exec failed: %+v", next)
	}
}

func TestBackgroundShellFlushesTrailingOutputBeforeExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh/bash test")
	}
	ctx, _ := newTestCtx(t)
	res := run(t, ctx, "bash", `{"command":"echo line1; printf 'TRAILING_MARKER_END\\n'; exit 2","run_in_background":true}`)
	if res.IsErr {
		t.Fatalf("start background failed: %+v", res)
	}
	// Extract shell_N from "started in background as shell_1 (use bash_output to poll)"
	fields := strings.Fields(res.Output)
	var shellID string
	for _, f := range fields {
		if strings.HasPrefix(f, "shell_") {
			shellID = f
			break
		}
	}
	if shellID == "" {
		t.Fatalf("could not extract shell_id from %q", res.Output)
	}

	var combined strings.Builder
	deadline := time.Now().Add(5 * time.Second)
	exited := false
	for time.Now().Before(deadline) {
		out := run(t, ctx, "bash_output", `{"shell_id":"`+shellID+`"}`)
		if out.IsErr {
			t.Fatalf("bash_output failed: %+v", out)
		}
		combined.WriteString(out.Output)
		if strings.Contains(out.Output, "exited (2)") {
			exited = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !exited {
		t.Fatalf("background shell did not exit in time; output=%q", combined.String())
	}
	full := combined.String()
	markerIdx := strings.Index(full, "TRAILING_MARKER_END")
	exitIdx := strings.Index(full, "[exit:")
	if markerIdx < 0 {
		t.Fatalf("missing trailing stdout before exited status: %q", full)
	}
	if exitIdx < 0 || markerIdx > exitIdx {
		t.Fatalf("expected TRAILING_MARKER_END before [exit: trailer, got %q", full)
	}
}

func TestBackgroundShellGrandchildPipeDrainsCleanly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh/bash test")
	}
	ctx, _ := newTestCtx(t)
	start := time.Now()
	res := run(t, ctx, "bash", `{"command":"sleep 10 & echo grandchild-parent-done","run_in_background":true}`)
	if res.IsErr {
		t.Fatalf("start background failed: %+v", res)
	}
	var shellID string
	for _, f := range strings.Fields(res.Output) {
		if strings.HasPrefix(f, "shell_") {
			shellID = f
			break
		}
	}
	if shellID == "" {
		t.Fatalf("could not extract shell_id from %q", res.Output)
	}

	var combined strings.Builder
	deadline := time.Now().Add(4 * time.Second)
	exited := false
	for time.Now().Before(deadline) {
		out := run(t, ctx, "bash_output", `{"shell_id":"`+shellID+`"}`)
		if out.IsErr {
			t.Fatalf("bash_output failed: %+v", out)
		}
		combined.WriteString(out.Output)
		if strings.Contains(out.Output, "exited (0)") {
			exited = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !exited {
		t.Fatalf("background shell with grandchild did not drain/exit in time; output=%q", combined.String())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("grandchild background drain took too long: %v", elapsed)
	}
	if !strings.Contains(combined.String(), "grandchild-parent-done") {
		t.Fatalf("missing parent output: %q", combined.String())
	}
	// Clean up background process group.
	_ = run(t, ctx, "kill_shell", `{"shell_id":"`+shellID+`"}`)
}

func TestSummarizeSandboxFailureUTF8Safe(t *testing.T) {
	// 3-byte runes (300 bytes) and 4-byte runes (400 bytes) exceed 200-byte limit.
	for _, raw := range []string{
		strings.Repeat("中", 100),
		"a" + strings.Repeat("🚀", 80),
	} {
		got := summarizeSandboxFailure(raw)
		if !utf8.ValidString(got) {
			t.Fatalf("summarizeSandboxFailure produced invalid UTF-8: %x", []byte(got))
		}
		if !strings.HasSuffix(got, "...") {
			t.Fatalf("expected ellipsis suffix, got %q", got)
		}
		if len(got) > 203 {
			t.Fatalf("summary len=%d exceeds 203: %q", len(got), got)
		}
	}
}

func TestPersistentShellBraceGroupPwdAndExitTracking(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh/bash test")
	}
	ctx, dir := persistentCtx(t)
	sub := filepath.Join(dir, "brace", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	// Verify cd tracking, exit code capture, and set -e recovery with the
	// non-forking brace-group pwd probe.
	res := run(t, ctx, "bash", `{"command":"cd brace/dir && echo pid=$$ sub=$BASH_SUBSHELL"}`)
	if res.IsErr || !strings.Contains(res.Output, "sub=0") {
		t.Fatalf("unexpected result: %+v", res)
	}
	if ctx.Cwd == nil || !strings.HasSuffix(filepath.ToSlash(*ctx.Cwd), "/brace/dir") {
		t.Fatalf("ctx.Cwd = %v, want suffix /brace/dir", ctx.Cwd)
	}

	// Enable set -e in a succeeding command; set +e after the brace group must prevent leaking it.
	if setERes := run(t, ctx, "bash", `{"command":"set -e; true"}`); setERes.IsErr {
		t.Fatalf("set -e; true failed: %+v", setERes)
	}

	// Subsequent failing command must preserve exact exit code 42 and cwd without killing the shell.
	ps := ctx.Shells.persistent(ctx.SessionID, shellFor(ctx), ctx.ShellArgs)
	failRes, ok := ps.run(context.Background(), "(exit 42)", 5*time.Second)
	if !ok || failRes.err != nil || failRes.rc != 42 {
		t.Fatalf("expected rc=42 without shell error, got ok=%v res=%+v", ok, failRes)
	}
	if !strings.HasSuffix(filepath.ToSlash(failRes.pwd), "/brace/dir") {
		t.Fatalf("failRes.pwd = %q, want suffix /brace/dir", failRes.pwd)
	}

	// Subsequent command runs in the same shell PID and directory.
	after := run(t, ctx, "bash", `{"command":"echo ok-after-fail && pwd"}`)
	if after.IsErr || !strings.Contains(after.Output, "ok-after-fail") || !strings.Contains(filepath.ToSlash(after.Output), "/brace/dir") {
		t.Fatalf("post-failure command failed: %+v", after)
	}
}

func BenchmarkPersistentShellRun(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("POSIX sh/bash benchmark")
	}
	dir := b.TempDir()
	st := newShellTable()
	b.Cleanup(st.Close)
	cwd := dir
	ctx := &Context{Root: dir, Cwd: &cwd, Shells: st, SessionID: "bench-persist"}
	ps := st.persistent(ctx.SessionID, shellFor(ctx), ctx.ShellArgs)
	// Warm up shell spawn outside timed loop.
	if r, ok := ps.run(context.Background(), "true", 5*time.Second); !ok || r.err != nil || r.rc != 0 {
		b.Fatalf("warmup failed: ok=%v res=%+v", ok, r)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r, ok := ps.run(context.Background(), "true", 5*time.Second)
		if !ok || r.err != nil || r.rc != 0 {
			b.Fatalf("run failed: ok=%v res=%+v", ok, r)
		}
	}
}

func TestPersistentShellTimeoutKillsGrandchildTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group kill test")
	}
	ctx, dir := persistentCtx(t)
	pidFile := filepath.Join(dir, "grandchild.pid")
	cmd := fmt.Sprintf("sh -c 'sleep 60 & echo $! > %q; wait'", pidFile)

	start := time.Now()
	res := run(t, ctx, "bash", fmt.Sprintf(`{"command":%q,"timeout":400}`, cmd))
	elapsed := time.Since(start)
	if !strings.Contains(res.Output, "persistent shell was restarted") {
		t.Fatalf("expected timeout restart notice, got: %+v", res)
	}
	if strings.Contains(res.Output, "shell kill did not drain") {
		t.Fatalf("grandchild held pipe open and stalled drain: %q", res.Output)
	}
	if elapsed > 1800*time.Millisecond {
		t.Fatalf("timeout + process-tree kill took %v (expected <1.8s without 2s drain stall)", elapsed)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("grandchild pid file not written: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid grandchild pid %q: %v", string(rawPID), err)
	}

	// Verify the grandchild process was terminated with the process group.
	// In containers where PID 1 does not reap zombies, a SIGKILLed grandchild
	// may linger in state Z; treat both missing and zombie processes as dead.
	processAlive := func(p int) bool {
		out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(p)).Output()
		if err != nil {
			return false
		}
		st := strings.TrimSpace(string(out))
		return st != "" && !strings.HasPrefix(st, "Z")
	}
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) && processAlive(pid) {
		time.Sleep(25 * time.Millisecond)
	}
	if processAlive(pid) {
		_ = exec.Command("kill", "-9", strconv.Itoa(pid)).Run()
		t.Fatalf("grandchild process %d survived persistent shell timeout kill", pid)
	}

	// Subsequent command respawns cleanly.
	next := run(t, ctx, "bash", `{"command":"echo respawned-clean"}`)
	if next.IsErr || !strings.Contains(next.Output, "respawned-clean") {
		t.Fatalf("respawned shell failed: %+v", next)
	}
}

func TestKillShellConcurrentWithBackgroundExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX background shell race test")
	}
	ctx, _ := newTestCtx(t)
	reg := NewRegistry()
	for i := 0; i < 6; i++ {
		res := reg.Run(ctx, "bash", `{"command":"echo bg-start; sleep 0.05; echo bg-end","run_in_background":true}`)
		if res.IsErr {
			t.Fatalf("start bg shell %d failed: %s", i, res.Output)
		}
		fields := strings.Fields(res.Output)
		var shellID string
		for _, f := range fields {
			if strings.HasPrefix(f, "shell_") {
				shellID = f
				break
			}
		}
		if shellID == "" {
			t.Fatalf("could not parse shell_id from %q", res.Output)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func(id string) {
			defer wg.Done()
			_ = reg.Run(ctx, "bash_output", fmt.Sprintf(`{"shell_id":%q}`, id))
		}(shellID)
		go func(id string) {
			defer wg.Done()
			_ = reg.Run(ctx, "kill_shell", fmt.Sprintf(`{"shell_id":%q}`, id))
		}(shellID)
		wg.Wait()
	}
}
