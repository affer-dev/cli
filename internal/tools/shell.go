package tools

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/sandbox"
)

const (
	bashDefaultTimeout = 120 * time.Second
	bashMaxTimeout     = 600 * time.Second
	shellRingMax       = 256 * 1024
	shellRetention     = 5 * time.Minute
	// A foreground command keeps its first bashCaptureHead bytes and its
	// last bashCaptureTail bytes, so a runaway command cannot exhaust memory.
	bashCaptureHead = 4 << 20
	bashCaptureTail = 1 << 20
)

// ShellEntry tracks one background shell.
type ShellEntry struct {
	ID        string
	cmd       *exec.Cmd
	pg        *procGroup
	buf       *ringBuf
	finish    func() // stops the output copier; call when the entry is dropped
	running   bool
	Exited    bool
	ExitCode  int
	StartedAt time.Time
	ExitedAt  time.Time
	readMark  int // cumulative byte offset of last bash_output read
}

type ringBuf struct {
	data    []byte
	baseOff int
	max     int // retained bytes; 0 means shellRingMax
	lock    sync.Mutex
}

func (r *ringBuf) Write(p []byte) (int, error) {
	r.lock.Lock()
	defer r.lock.Unlock()
	limit := r.max
	if limit <= 0 {
		limit = shellRingMax
	}
	r.data = append(r.data, p...)
	// Compact only after doubling, so chatty output costs amortized O(1)
	// per byte instead of a full-buffer copy on every write.
	if len(r.data) > 2*limit {
		drop := len(r.data) - limit
		copy(r.data, r.data[drop:])
		r.data = r.data[:limit]
		r.baseOff += drop
	}
	return len(p), nil
}

func (r *ringBuf) readFrom(off int) (string, int) {
	r.lock.Lock()
	defer r.lock.Unlock()
	end := r.baseOff + len(r.data)
	if off < 0 {
		off = 0
	}
	if off >= end {
		return "", end
	}
	if off < r.baseOff {
		skipped := r.baseOff - off
		return fmt.Sprintf("[... %d earlier bytes were dropped from the background output buffer ...]\n%s", skipped, string(r.data)), end
	}
	return string(r.data[off-r.baseOff:]), end
}

// captureBuffer collects a foreground command's combined output, keeping the
// first bashCaptureHead bytes and the last bashCaptureTail bytes.
type captureBuffer struct {
	mu   sync.Mutex
	head []byte
	tail ringBuf
}

func (c *captureBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	if room := bashCaptureHead - len(c.head); room > 0 {
		k := min(room, len(p))
		c.head = append(c.head, p[:k]...)
		p = p[k:]
	}
	if len(p) > 0 {
		c.tail.max = bashCaptureTail
		_, _ = c.tail.Write(p)
	}
	return n, nil
}

func (c *captureBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tail.lock.Lock()
	defer c.tail.lock.Unlock()
	if c.tail.baseOff == 0 {
		return string(c.head) + string(c.tail.data)
	}
	return string(c.head) + fmt.Sprintf("\n[... %d bytes of output were not kept (capture limit %d MiB) ...]\n", c.tail.baseOff, (bashCaptureHead+bashCaptureTail)>>20) + string(c.tail.data)
}

// ShellTable holds background shells for one Context.
type ShellTable struct {
	mu      sync.Mutex
	shells  map[string]*ShellEntry
	persist map[string]*persistentShell // sessionID -> long-lived foreground shell
	seq     int
}

func newShellTable() *ShellTable { return &ShellTable{shells: map[string]*ShellEntry{}} }

// NewShellTable returns an initialized ShellTable for callers sharing shells across calls.
func NewShellTable() *ShellTable { return newShellTable() }
func (t *ShellTable) pruneExpiredLocked(excludeID string) {
	now := time.Now()
	for id, e := range t.shells {
		if id == excludeID {
			continue
		}
		if e.Exited && now.Sub(e.ExitedAt) > shellRetention {
			if e.finish != nil {
				e.finish()
			}
			delete(t.shells, id)
		}
	}
}

func registerBash(r *Registry) {
	r.add(Def{
		Name: "bash",
		Description: "Execute a Bash command, using Git Bash on Windows (not PowerShell or cmd.exe). " +
			"Quote paths containing spaces; on Windows use forward-slash paths such as C:/project or /c/project. " +
			"The working directory persists across calls after cd (even if a later command fails). " +
			"Defaults & timeouts: default timeout is 120s (120000 ms); maximum is 600s (600000 ms); timeouts and cancellations kill the entire process group. " +
			"Output & backpressure: verbose passing test/build output (>20 lines or >2048 bytes) is compacted into a summary with a saved full-log path; " +
			"failing output (>11,500 bytes) prioritizes failure diagnostics while saving the full log; any result above 11,500 bytes is shortened with a saved-output path for read. " +
			"Foreground capture keeps at most 6 MiB (4 MiB head + 1 MiB tail), so redirect larger output to a file. " +
			"Prefer read/grep/glob/ls for file discovery and reading, and edit/patch for file modifications—reserve bash for builds, tests, git, and runtime commands. " +
			"For long-running commands, set run_in_background=true and poll bash_output with the returned shell_id (stop with kill_shell). " +
			"Banned network commands are refused. Check exit status before claiming success.",
		Params: objSchema(map[string]any{
			"command":           strP("The Bash command to execute."),
			"timeout":           map[string]any{"type": "integer", "description": "Optional timeout in milliseconds (alias: timeout_ms). Default: 120000 (120s); max: 600000 (600s)."},
			"run_in_background": map[string]any{"type": "boolean", "description": "Run the command detached in the background and return a shell_id for bash_output / kill_shell. Default: false."},
			"description":       strP("Brief 3-8 word summary of what this command does."),
		}, "command"),
	}, func(ctx *Context, args map[string]any) Result {
		if ctx.Shells == nil {
			ctx.Shells = newShellTable()
		}
		command := argStr(args, "command")
		if command == "" {
			return Result{IsErr: true, Output: "empty command"}
		}
		if reason := CheckBannedCommand(command, ctx.Banned); reason != "" {
			return Result{IsErr: true, Output: "banned command: " + reason}
		}
		defaultTimeout, maxTimeout := shellTimeouts(ctx)
		timeout := defaultTimeout
		if v, ok := argInt(args, "timeout", "timeout_ms"); ok && v > 0 {
			timeout = time.Duration(v) * time.Millisecond
		}
		if timeout > maxTimeout {
			timeout = maxTimeout
		}

		if argBool(args, "run_in_background") {
			return runBackground(ctx, command)
		}
		return runForeground(ctx, command, timeout)
	})
}

func shellFor(ctx *Context) string {
	if ctx != nil && ctx.ShellPath != "" {
		return ctx.ShellPath
	}
	return findBash()
}

type preparedShellCmd struct {
	cmd     *exec.Cmd
	cleanup func()
	backend string
	mode    sandbox.Mode
}

func shellCommand(ctx *Context, command string) (*preparedShellCmd, error) {
	args := []string{"-c", command}
	if ctx != nil && len(ctx.ShellArgs) > 0 {
		args = append(append([]string(nil), ctx.ShellArgs...), args...)
	}
	bin := shellFor(ctx)
	if ctx == nil || strings.TrimSpace(ctx.SandboxMode) == "" {
		return &preparedShellCmd{cmd: exec.Command(bin, args...), cleanup: func() {}, backend: "none"}, nil
	}
	mode, err := sandbox.ParseMode(ctx.SandboxMode)
	if err != nil {
		ctx.emitSandboxEvent("error", "sandbox", err.Error())
		return nil, err
	}
	sb := ctx.Sandbox
	if sb == nil {
		sb = sandbox.Default()
	}
	execSpec, cleanup, err := sb.Prepare(ctx.GoContext(), sandbox.Spec{
		WorkspaceRoot: ctx.Root,
		Mode:          mode,
		AllowNetwork:  ctx.SandboxAllowNet,
		ExtraWritable: ctx.sandboxWritableDirs(),
		Command:       bin,
		Args:          args,
	})
	if cleanup == nil {
		cleanup = func() {}
	}
	if err != nil {
		cleanup()
		ctx.emitSandboxEvent("error", "sandbox", err.Error())
		return nil, err
	}
	if execSpec.Warning != "" {
		ctx.warnSandboxOnce(execSpec.Warning)
	}
	cmd := exec.Command(execSpec.Program, execSpec.Args...)
	if len(execSpec.Env) > 0 {
		cmd.Env = mergeProcessEnv(os.Environ(), execSpec.Env)
	}
	return &preparedShellCmd{
		cmd:     cmd,
		cleanup: cleanup,
		backend: execSpec.Backend,
		mode:    mode,
	}, nil
}

func (ctx *Context) sandboxWritableDirs() []string {
	if ctx == nil {
		return nil
	}
	ctx.dirsMu.RLock()
	extra := append([]string(nil), ctx.AdditionalDirs...)
	ctx.dirsMu.RUnlock()
	out := make([]string, 0, len(ctx.SandboxExtraDirs)+len(extra))
	out = append(out, ctx.SandboxExtraDirs...)
	out = append(out, extra...)
	return out
}

func (ctx *Context) emitSandboxEvent(level, source, message string) {
	if ctx != nil && ctx.OnSandboxEvent != nil && message != "" {
		ctx.OnSandboxEvent(level, source, message)
	}
}

func (ctx *Context) warnSandboxOnce(msg string) {
	if ctx == nil || msg == "" {
		return
	}
	ctx.sandboxWarnOnce.Do(func() {
		ctx.emitSandboxEvent("warn", "sandbox", msg)
		errOut := ctx.Stderr
		if errOut == nil && ctx.OnSandboxEvent == nil {
			errOut = os.Stderr
		}
		if errOut != nil {
			fmt.Fprintln(errOut, msg)
		}
	})
}

func mergeProcessEnv(base, overrides []string) []string {
	idx := make(map[string]int, len(base))
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		idx[k] = len(out)
		out = append(out, kv)
	}
	for _, kv := range overrides {
		k, _, _ := strings.Cut(kv, "=")
		if pos, ok := idx[k]; ok {
			out[pos] = kv
		} else {
			idx[k] = len(out)
			out = append(out, kv)
		}
	}
	return out
}

func looksLikeSandboxDenial(output string) bool {
	low := strings.ToLower(output)
	for _, tok := range []string{
		"read-only file system",
		"permission denied",
		"operation not permitted",
		"sandbox-exec",
		"bwrap",
		"landlock",
	} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

func summarizeSandboxFailure(output string) string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > 200 {
				return line[:200] + "..."
			}
			return line
		}
	}
	return "non-zero exit under sandbox"
}

func shellTimeouts(ctx *Context) (time.Duration, time.Duration) {
	def, maxOut := bashDefaultTimeout, bashMaxTimeout
	if ctx != nil {
		if ctx.BashDefaultTimeoutMs > 0 {
			def = time.Duration(ctx.BashDefaultTimeoutMs) * time.Millisecond
		}
		if ctx.BashMaxTimeoutMs > 0 {
			maxOut = time.Duration(ctx.BashMaxTimeoutMs) * time.Millisecond
		}
	}
	if maxOut < def {
		maxOut = def
	}
	return def, maxOut
}

func wrapCommandWithCwd(command, cwdFile string) string {
	esc := strings.ReplaceAll(filepath.ToSlash(cwdFile), "'", `'\''`)
	return fmt.Sprintf("__affer_cwd_file='%s'\ntrap '__affer_rc=$?; pwd -W 2>/dev/null >\"$__affer_cwd_file\" || pwd -P >\"$__affer_cwd_file\"; exit \"$__affer_rc\"' EXIT\n%s", esc, command)
}

// startWithPipe runs cmd with combined stdout+stderr on an os.Pipe and copies
// it into w. Using a real file instead of a custom writer means cmd.Wait()
// returns when the process exits — a command that leaves a grandchild holding
// the pipe open can no longer stall Wait until the tool timeout (the "pipe
// hang" fastsh-style runners fix). finish must be called once Wait has
// resolved: it drains briefly, then closes the read end so the copier cannot
// outlive orphaned pipe writers.
func startWithPipe(cmd *exec.Cmd, w io.Writer) (func(), error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}
	_ = pw.Close() // only the child's (and its descendants') write ends remain
	copyDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(w, pr)
		close(copyDone)
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			select {
			case <-copyDone:
			case <-time.After(300 * time.Millisecond):
			}
			_ = pr.Close()
			<-copyDone
		})
	}, nil
}

func runForeground(ctx *Context, command string, timeout time.Duration) Result {
	if res, ok := runPersistentShell(ctx, command, timeout); ok {
		return res
	}
	var cwdFile string
	execCmd := command
	if ctx != nil && ctx.Cwd != nil {
		if tmp, err := os.CreateTemp("", "affer-cwd-*"); err == nil {
			cwdFile = tmp.Name()
			_ = tmp.Close()
			defer os.Remove(cwdFile)
			execCmd = wrapCommandWithCwd(command, cwdFile)
		}
	}

	prep, err := shellCommand(ctx, execCmd)
	if err != nil {
		return Result{IsErr: true, Output: err.Error()}
	}
	defer prep.cleanup()
	cmd := prep.cmd
	cmd.Dir = ctx.currentDir()
	cmd.SysProcAttr = procAttrGroup()
	var out captureBuffer
	finish, err := startWithPipe(cmd, &out)
	if err != nil {
		return Result{IsErr: true, Output: err.Error()}
	}
	defer finish()
	pg := assignProcessGroup(cmd)
	defer pg.release()

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var status string
	var timedOut bool
	var canceled bool
	var runErr error
	select {
	case runErr = <-done:
		if runErr != nil {
			status = fmt.Sprintf("[exit: %v]", runErr)
		}
		if cwdFile != "" {
			if raw, err := os.ReadFile(cwdFile); err == nil {
				nextDir := strings.TrimSpace(strings.TrimRight(string(raw), "\r\n"))
				if nextDir != "" {
					nextDir = filepath.Clean(filepath.FromSlash(nextDir))
					if info, err := os.Stat(nextDir); err == nil && info.IsDir() {
						*ctx.Cwd = nextDir
					}
				}
			}
		}
	case <-timer.C:
		timedOut = true
		pg.kill(cmd)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		status = fmt.Sprintf("[timed out after %s; process group killed]", timeout)
	case <-ctx.GoContext().Done():
		canceled = true
		pg.kill(cmd)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		status = "[canceled; process group killed]"
	}
	if status != "" {
		status = "\n" + status
	}
	rawOut := decodeConsoleOutput(out.String())
	if runErr != nil && prep.backend != "none" && prep.mode != sandbox.ModeDangerFullAccess && looksLikeSandboxDenial(rawOut) {
		ctx.emitSandboxEvent("warn", "sandbox.denial", fmt.Sprintf("command denied under sandbox (%s/%s): %s", prep.backend, prep.mode, summarizeSandboxFailure(rawOut)))
	}
	isErr := timedOut || canceled || runErr != nil
	output := ctx.formatShellOutput(command, rawOut, isErr, status)
	return Result{IsErr: isErr, Output: output}
}

func runBackground(ctx *Context, command string) Result {
	prep, err := shellCommand(ctx, command)
	if err != nil {
		return Result{IsErr: true, Output: err.Error()}
	}
	cmd := prep.cmd
	ctx.Shells.mu.Lock()
	ctx.Shells.pruneExpiredLocked("")
	ctx.Shells.seq++
	id := fmt.Sprintf("shell_%d", ctx.Shells.seq)
	cmd.Dir = ctx.currentDir()
	cmd.SysProcAttr = procAttrGroup()
	entry := &ShellEntry{ID: id, cmd: cmd, buf: &ringBuf{}, running: true, StartedAt: time.Now()}
	finish, err := startWithPipe(cmd, entry.buf)
	if err != nil {
		ctx.Shells.mu.Unlock()
		prep.cleanup()
		return Result{IsErr: true, Output: err.Error()}
	}
	entry.finish = finish
	entry.pg = assignProcessGroup(cmd)
	ctx.Shells.shells[id] = entry
	ctx.Shells.mu.Unlock()
	go func() {
		err := cmd.Wait()
		entry.pg.release()
		ctx.Shells.mu.Lock()
		entry.running = false
		entry.Exited = true
		entry.ExitedAt = time.Now()
		if err != nil {
			entry.ExitCode = 1
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() > 0 {
				entry.ExitCode = exitErr.ExitCode()
			}
			_, _ = entry.buf.Write([]byte("\n[exit: " + err.Error() + "]"))
		}
		ctx.Shells.mu.Unlock()
		outStr, _ := entry.buf.readFrom(0)
		if err != nil && prep.backend != "none" && prep.mode != sandbox.ModeDangerFullAccess && looksLikeSandboxDenial(outStr) {
			ctx.emitSandboxEvent("warn", "sandbox.denial", fmt.Sprintf("background command denied under sandbox (%s/%s): %s", prep.backend, prep.mode, summarizeSandboxFailure(outStr)))
		}
		prep.cleanup()
	}()
	return Result{Output: fmt.Sprintf("started in background as %s (use bash_output to poll)", id)}
}

func registerBashOutput(r *Registry) {
	r.add(Def{
		Name: "bash_output",
		Description: "Read incremental stdout/stderr from a background shell started with bash(run_in_background=true), " +
			"along with its status (running or exited with exit code). " +
			"Returns only new output since the last read; exited shells are retained for 5 minutes (256 KiB ring buffer).",
		Params: objSchema(map[string]any{
			"shell_id": strP("The shell_id returned by bash when started with run_in_background=true."),
		}, "shell_id"),
	}, func(ctx *Context, args map[string]any) Result {
		id := argStr(args, "shell_id")
		if ctx.Shells == nil {
			return Result{IsErr: true, Output: "no background shells"}
		}
		ctx.Shells.mu.Lock()
		defer ctx.Shells.mu.Unlock()
		ctx.Shells.pruneExpiredLocked(id)
		e, ok := ctx.Shells.shells[id]
		if !ok {
			return Result{IsErr: true, Output: "unknown shell " + id}
		}
		// Retention: drop exited entries older than 5m.
		if e.Exited && time.Since(e.ExitedAt) > shellRetention {
			delete(ctx.Shells.shells, id)
			return Result{IsErr: true, Output: id + " expired (exited >5m ago)"}
		}
		var newOut string
		newOut, e.readMark = e.buf.readFrom(e.readMark)
		status := "running"
		if e.Exited {
			status = fmt.Sprintf("exited (%d)", e.ExitCode)
		}
		return Result{Output: fmt.Sprintf("%s: %s\n%s", id, status, decodeConsoleOutput(newOut))}
	})
}

func registerKillShell(r *Registry) {
	r.add(Def{
		Name: "kill_shell",
		Description: "Terminate a background shell's entire process group and remove it from the shell table. " +
			"Use to stop long-running servers, watchers, or stuck background commands.",
		Params: objSchema(map[string]any{
			"shell_id": strP("The shell_id of the background shell to terminate."),
		}, "shell_id"),
	}, func(ctx *Context, args map[string]any) Result {
		id := argStr(args, "shell_id")
		if ctx.Shells == nil {
			return Result{IsErr: true, Output: "no background shells"}
		}
		ctx.Shells.mu.Lock()
		defer ctx.Shells.mu.Unlock()
		ctx.Shells.pruneExpiredLocked(id)
		e, ok := ctx.Shells.shells[id]
		if !ok {
			return Result{IsErr: true, Output: "unknown shell " + id}
		}
		e.pg.kill(e.cmd)
		if e.finish != nil {
			e.finish()
		}
		delete(ctx.Shells.shells, id)
		return Result{Output: "killed " + id}
	})
}

func (ctx *Context) currentDir() string {
	if ctx.Cwd != nil && *ctx.Cwd != "" {
		return *ctx.Cwd
	}
	return ctx.Root
}

var bannedDefault = []string{"curl", "wget", "nc", "ncat", "netcat", "telnet", "ssh", "scp", "ftp", "sftp"}

// checkBannedRe strips FD duplications like 2>&1 — but never >&file.
var fdDupRe = regexp.MustCompile(`\d*>\s*&\s*\d+|\d*<\s*&\s*\d+`)

// stripFDRedup removes only true FD duplications (2>&1, 1>&2) so plain
// redirections stay visible to banned/injection scanners.
func stripFDRedup(s string) string {
	return fdDupRe.ReplaceAllString(s, " ")
}

// CheckBannedCommand scans a command (including wrappers, subshells and
// Windows .exe paths) for banned binaries. Returns the offending binary or "".
// This is a guardrail against accidental use of network/OS tools, not a
// security boundary: it matches a denylist, so the permission engine remains
// the real gate. bypassPermissions skips prompts, not this check.
func CheckBannedCommand(command string, banned []string) string {
	if len(banned) == 0 {
		banned = bannedDefault
	}
	for _, argv := range ShellInvocations(command) {
		for _, name := range banned {
			if len(argv) > 0 && commandBase(argv[0]) == commandBase(name) {
				return name
			}
		}
	}
	return ""
}

// HasBashInjection reports shell metacharacter injection risk: command
// substitution, process substitution, redirections, or backgrounding.
// True FD duplications (2>&1) are NOT injection; >& file IS.
func HasBashInjection(command string) bool {
	s := stripFDRedup(command)
	s = regexp.MustCompile(`(?:^|[ \t])[012]?>[ \t]*/dev/null(?:[ \t]|$)`).ReplaceAllString(s, " ")
	var inS, inD bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' && !inD:
			inS = !inS
		case c == '"' && !inS:
			inD = !inD
		case c == '`' && !inS:
			return true // backtick substitution
		case c == '\\' && !inS:
			i++
		case c == '$' && !inS && i+1 < len(s) && s[i+1] == '(':
			return true // $(...)
		case c == '<' && !inS && !inD && i+1 < len(s) && s[i+1] == '(':
			return true
		case c == '>' && !inS && !inD && i+1 < len(s) && s[i+1] == '(':
			return true
		case (c == '>' || c == '<') && !inS && !inD:
			// redirection >, >>, <, <<
			return true
		case c == '&' && !inS && !inD:
			if i+1 >= len(s) || s[i+1] != '&' {
				return true // single & backgrounding
			}
			i++
		}
	}
	return false
}
