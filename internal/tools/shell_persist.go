package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/procenv"
)

// persistentShellIdle is how long a persistent shell may sit unused before it
// is reaped and respawned on the next command.
const persistentShellIdle = 10 * time.Minute

// persistentShell is a long-lived bash process owned by one session. It keeps
// environment, aliases and cwd across bash tool calls, avoiding a process
// spawn per command and preserving state like a real terminal session.
//
// Protocol: each command is submitted as a brace group with stdin redirected
// from /dev/null (so commands like `cat` cannot consume protocol bytes),
// followed by a marker printf carrying the exit code and a pwd line carrying
// the resulting directory. The reader scans the byte stream for the unique
// per-command marker; everything before it is the command's output.
type persistentShell struct {
	bin  string
	args []string

	sem      chan struct{} // capacity 1: serializes commands on this shell
	mu       sync.Mutex    // guards the fields below
	cmd      *exec.Cmd
	pg       *procenv.ProcessGroup
	cleanup  func()
	stdin    io.WriteCloser
	reader   *bufio.Reader
	pr       *os.File
	waitDone chan struct{} // closed when cmd.Wait returns
	dead     bool
	dir      string
	nonce    uint64
	lastAt   time.Time
}

func newPersistentShell(bin string, args []string) *persistentShell {
	return &persistentShell{bin: bin, args: append([]string(nil), args...), sem: make(chan struct{}, 1)}
}

func (s *persistentShell) spawn(dir string) error {
	inR, inW, err := os.Pipe()
	if err != nil {
		return err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return err
	}
	prep, err := procenv.DefaultRunner().Prepare(context.Background(), procenv.Spec{
		ShellPath: s.bin,
		ShellArgs: s.args,
		Dir:       dir,
	})
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return err
	}
	cmd := prep.Cmd
	procenv.PrepareTree(cmd)
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = outW
	if err := cmd.Start(); err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		if prep.Cleanup != nil {
			prep.Cleanup()
		}
		return err
	}
	_ = inR.Close()
	_ = outW.Close()
	s.cmd = cmd
	s.cleanup = prep.Cleanup
	s.stdin = inW
	s.pr = outR
	s.reader = bufio.NewReaderSize(outR, 64*1024)
	s.pg = procenv.AssignProcessGroup(cmd)
	s.dir = dir
	s.dead = false
	s.lastAt = time.Now()
	wd := make(chan struct{})
	s.waitDone = wd
	go func() {
		_ = cmd.Wait()
		close(wd)
		s.mu.Lock()
		if s.cmd == cmd {
			s.dead = true
		}
		s.mu.Unlock()
	}()
	return nil
}

// killLocked terminates the shell and its whole process tree, then drops all
// handles so the next run respawns fresh. Caller must hold s.mu.
func (s *persistentShell) killLocked() {
	if s.pg != nil && s.cmd != nil {
		s.pg.Kill(s.cmd)
		s.pg.Release()
	}
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	if s.pr != nil {
		_ = s.pr.Close()
	}
	if s.waitDone != nil {
		select {
		case <-s.waitDone:
		case <-time.After(2 * time.Second):
		}
	}
	if s.cleanup != nil {
		s.cleanup()
		s.cleanup = nil
	}
	s.cmd = nil
	s.pg = nil
	s.stdin = nil
	s.reader = nil
	s.pr = nil
	s.waitDone = nil
	s.dead = true
}

// ensureAliveLocked respawns the shell when it is dead or idle too long.
// Caller must hold s.mu.
func (s *persistentShell) ensureAliveLocked() {
	if s.cmd != nil {
		if !s.dead && time.Since(s.lastAt) <= persistentShellIdle {
			return
		}
		s.killLocked() // dead or idle-reaped: drop handles, then respawn
	}
	_ = s.spawn(s.dir)
}

type persistentRunResult struct {
	output string
	rc     int
	pwd    string
	killed bool // timed out or canceled; shell was killed and will respawn
	err    error
}

// run executes one command in the persistent shell. Commands are serialized
// per shell; ctx cancellation while waiting for the shell aborts the call.
func (s *persistentShell) run(ctx context.Context, command string, timeout time.Duration) (persistentRunResult, bool) {
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return persistentRunResult{killed: true, err: ctx.Err()}, true
	}

	s.mu.Lock()
	s.ensureAliveLocked()
	if s.cmd == nil || s.dead || s.stdin == nil || s.reader == nil {
		s.mu.Unlock()
		return persistentRunResult{}, false // spawn failed; caller falls back
	}
	stdin, reader := s.stdin, s.reader
	s.nonce++
	nonceSeq := s.nonce
	s.mu.Unlock()

	nonce := fmt.Sprintf("%d-%d", time.Now().UnixNano(), nonceSeq)
	marker := "<<<AFFER_DONE_" + nonce + ":"
	normCmd := strings.TrimRight(strings.ReplaceAll(command, "\r\n", "\n"), "\r")
	payload := "{\n" + normCmd + "\n} < /dev/null\n__affer_ec=$?\nset +e\n" +
		"printf '\\n" + marker + "%d>>>\\n' \"$__affer_ec\"\n" +
		"{ pwd -W 2>/dev/null || pwd -P; } 2>/dev/null\n"
	if _, err := io.WriteString(stdin, payload); err != nil {
		s.mu.Lock()
		s.killLocked()
		s.mu.Unlock()
		return persistentRunResult{}, false
	}

	var out captureBuffer
	type readRes struct {
		rc  int
		pwd string
		err error
	}
	resCh := make(chan readRes, 1)
	go func() {
		rc, pwd, err := readUntilMarker(reader, &out, marker)
		resCh <- readRes{rc: rc, pwd: pwd, err: err}
	}()

	var timer *time.Timer
	var timerC <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		timerC = timer.C
	}

	select {
	case r := <-resCh:
		s.mu.Lock()
		s.lastAt = time.Now()
		if r.err != nil {
			s.killLocked()
		} else if r.pwd != "" {
			s.dir = normalizeMSYSDrive(r.pwd)
		}
		s.mu.Unlock()
		return persistentRunResult{
			output: decodeConsoleOutput(out.String()),
			rc:     r.rc,
			pwd:    r.pwd,
			err:    r.err,
		}, true
	case <-timerC:
	case <-ctx.Done():
	}

	// Timed out or canceled: the command cannot be interrupted inside the
	// persistent shell, so kill the whole shell (it respawns next call).
	s.mu.Lock()
	s.killLocked()
	s.mu.Unlock()
	select {
	case r := <-resCh:
		return persistentRunResult{
			output: decodeConsoleOutput(out.String()),
			rc:     r.rc,
			pwd:    r.pwd,
			killed: true,
			err:    r.err,
		}, true
	case <-time.After(2 * time.Second):
		return persistentRunResult{killed: true, err: errors.New("shell kill did not drain")}, true
	}
}

// readUntilMarker streams reader output into out until the marker line for
// this command arrives, then reads the pwd line that follows it. Returns the
// command's exit code and final directory.
func readUntilMarker(r *bufio.Reader, out *captureBuffer, marker string) (int, string, error) {
	carry := make([]byte, 0, len(marker)+64)
	buf := make([]byte, 32*1024)
	work := make([]byte, 0, len(buf)+len(marker)+64)
	const maxScan = 8192
	markerBytes := []byte(marker)
	markerEnd := []byte(">>>")
	rc := -1
	phase := 0 // 0 = command output, 1 = reading pwd line
	var pwd strings.Builder

	debug := os.Getenv("AFFERSHELL_DEBUG") != ""
	for {
		n, err := r.Read(buf)
		if debug && n > 0 {
			fmt.Fprintf(os.Stderr, "RSHELL chunk %q carry=%q phase=%d\n", string(buf[:n]), string(carry), phase)
		}
		if n > 0 {
			work = append(work[:0], carry...)
			work = append(work, buf[:n]...)
			data := work
			carry = carry[:0]

			if phase == 0 {
				if i := bytes.Index(data, markerBytes); i >= 0 {
					_, _ = out.Write(data[:i])
					rest := data[i+len(markerBytes):]
					if j := bytes.Index(rest, markerEnd); j >= 0 {
						rc, _ = strconv.Atoi(string(rest[:j]))
						carry = append(carry, rest[j+3:]...)
						data = data[:0] // fully consumed; phase 1 scans carry
						phase = 1
					} else {
						carry = append(carry, data[i:]...)
						if len(carry) > maxScan {
							return rc, "", errors.New("affer: command marker overflow")
						}
						continue
					}
				} else {
					keep := markerOverlap(data, markerBytes)
					emit := len(data) - keep
					_, _ = out.Write(data[:emit])
					carry = append(carry, data[emit:]...)
				}
			}

			if phase == 1 {
				// Fold this chunk's unconsumed bytes into carry, then scan
				// carry line by line for the pwd output.
				carry = append(carry, data...)
				for len(carry) > 0 {
					nl := bytes.IndexByte(carry, '\n')
					if nl < 0 {
						if len(carry) > 65536 {
							return rc, "", errors.New("affer: pwd line overflow")
						}
						break
					}
					line := carry[:nl]
					carry = carry[nl+1:]
					if t := strings.TrimSpace(string(line)); t != "" {
						pwd.WriteString(t)
						return rc, pwd.String(), nil
					}
				}
			}
		}
		if err != nil {
			return rc, pwd.String(), err
		}
	}
}

// markerOverlap returns the length of the longest suffix of data that is a
// proper prefix of marker, so a marker split across reads is not emitted.
func markerOverlap(data, marker []byte) int {
	max := len(data)
	if max >= len(marker) {
		max = len(marker) - 1
	}
	for l := max; l > 0; l-- {
		if bytes.HasSuffix(data, marker[:l]) {
			return l
		}
	}
	return 0
}

// persistent returns the session's persistent shell, creating it on first use.
func (t *ShellTable) persistent(sessionID, bin string, args []string) *persistentShell {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.persist == nil {
		t.persist = map[string]*persistentShell{}
	}
	s := t.persist[sessionID]
	if s == nil {
		s = newPersistentShell(bin, args)
		t.persist[sessionID] = s
	}
	return s
}

// reapIdlePersistent kills persistent shells idle beyond persistentShellIdle.
// Non-blocking: shells busy running a command are skipped.
func (t *ShellTable) reapIdlePersistent() {
	t.mu.Lock()
	shells := make([]*persistentShell, 0, len(t.persist))
	for _, s := range t.persist {
		shells = append(shells, s)
	}
	t.mu.Unlock()
	for _, s := range shells {
		select {
		case s.sem <- struct{}{}:
		default:
			continue
		}
		s.mu.Lock()
		if s.cmd != nil && !s.dead && time.Since(s.lastAt) > persistentShellIdle {
			s.killLocked()
		}
		s.mu.Unlock()
		<-s.sem
	}
}

// Close deterministically terminates every persistent shell, including shells
// currently busy running a command. Safe to call multiple times.
func (t *ShellTable) Close() {
	t.mu.Lock()
	shells := make([]*persistentShell, 0, len(t.persist))
	for _, s := range t.persist {
		shells = append(shells, s)
	}
	t.mu.Unlock()
	for _, s := range shells {
		s.mu.Lock()
		if s.cmd != nil {
			s.killLocked()
		}
		s.mu.Unlock()
	}
}

// runPersistentShell attempts to run command in the session's persistent
// shell. Returns ok=false when the persistent path does not apply (sandboxed
// commands, missing session, spawn failure) so the caller can fall back to a
// one-shot bash -c.
func runPersistentShell(ctx *Context, command string, timeout time.Duration) (Result, bool) {
	if ctx == nil || ctx.Shells == nil || ctx.SessionID == "" {
		return Result{}, false
	}
	if strings.TrimSpace(ctx.SandboxMode) != "" {
		return Result{}, false
	}
	ps := ctx.Shells.persistent(ctx.SessionID, shellFor(ctx), ctx.ShellArgs)
	ps.mu.Lock()
	if ps.dir == "" {
		ps.dir = ctx.currentDir()
	}
	ps.mu.Unlock()
	ctx.Shells.reapIdlePersistent()
	oc, ok := ps.run(ctx.GoContext(), command, timeout)
	if !ok {
		return Result{}, false
	}
	if oc.pwd != "" && ctx.Cwd != nil {
		*ctx.Cwd = normalizeMSYSDrive(oc.pwd)
	}
	isErr := oc.rc != 0
	status := ""
	if oc.killed {
		isErr = true
		status = "\n[command did not finish; persistent shell was restarted]"
	} else if oc.err != nil && oc.rc < 0 {
		isErr = true
		status = "\n[persistent shell error: " + oc.err.Error() + "; shell restarted]"
	}
	return Result{
		IsErr:  isErr,
		Output: ctx.formatShellOutput(command, oc.output, isErr, status),
	}, true
}
