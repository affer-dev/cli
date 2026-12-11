// Package hooks dispatches affer's 8 shell hook events.
package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/procenv"
)

// Event is one of the 8 hook events.
type Event string

const (
	PreToolUse       Event = "PreToolUse"
	PostToolUse      Event = "PostToolUse"
	UserPromptSubmit Event = "UserPromptSubmit"
	Stop             Event = "Stop"
	SubagentStop     Event = "SubagentStop"
	PreCompact       Event = "PreCompact"
	SessionStart     Event = "SessionStart"
	SessionEnd       Event = "SessionEnd"
)

const (
	defaultHookTimeout  = 60 * time.Second
	maxHookTimeout      = 300 * time.Second
	maxHookOutputBytes  = 256 << 10
	hookTruncatedSuffix = "\n... (truncated)"
)

// Hook is one configured hook.
type Hook struct {
	Event    Event  `json:"event"`
	ToolName string `json:"toolName,omitempty"` // regex matched against tool_name (or event)
	Command  string `json:"command"`
	Timeout  int    `json:"timeout,omitempty"` // ms, default 60000, max 300000
}

// Payload is the JSON piped to the hook's stdin.
type Payload struct {
	Output    any            `json:"tool_response,omitempty"`
	Cwd       string         `json:"cwd,omitempty"`
	Event     string         `json:"event"`
	ToolName  string         `json:"toolName,omitempty"`
	SessionID string         `json:"sessionID,omitempty"`
	Args      map[string]any `json:"args,omitempty"`
	Prompt    string         `json:"prompt,omitempty"`
	// StopHookActive is true when the turn is already continuing because a
	// Stop hook blocked; hooks check it to avoid endless continuation loops.
	StopHookActive bool `json:"stop_hook_active,omitempty"`
}

// MarshalJSON includes Claude-compatible field names while retaining the
// original Affer aliases so existing hooks continue to work.
func (p Payload) MarshalJSON() ([]byte, error) {
	type original Payload
	return json.Marshal(struct {
		original
		HookEventName string         `json:"hook_event_name"`
		Session       string         `json:"session_id,omitempty"`
		Tool          string         `json:"tool_name,omitempty"`
		Input         map[string]any `json:"tool_input,omitempty"`
	}{original(p), p.Event, p.SessionID, p.ToolName, p.Args})
}

// Decision is a hook's verdict parsed from stdout.
type Decision struct {
	// Context is output for the model: hookSpecificOutput.additionalContext
	// from any event, or plain stdout from UserPromptSubmit and SessionStart
	// (Claude Code semantics). Only hooks that exit 0 contribute.
	Context  string `json:"-"`
	Stderr   string `json:"-"`
	Blocked  bool   `json:"-"`
	Reason   string `json:"reason,omitempty"`
	ExitCode int    `json:"-"`
	Stdout   string `json:"-"`
}

type hookDecisionJSON struct {
	Decision           string `json:"decision"`
	PermissionDecision string `json:"permissionDecision"`
	Reason             string `json:"reason"`
	HookSpecificOutput struct {
		AdditionalContext        string `json:"additionalContext"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

type compiledRegex struct {
	re  *regexp.Regexp
	err error
}

const maxRegexCacheEntries = 256

var (
	regexCacheMu sync.RWMutex
	regexCache   = make(map[string]compiledRegex)

	prepareHook = func(ctx context.Context, spec procenv.Spec) (*procenv.Prepared, error) {
		return procenv.DefaultRunner().Prepare(ctx, spec)
	}

	warnInvalidRegex = func(pattern string, err error) {
		fmt.Fprintf(os.Stderr, "affer: hooks: invalid toolName regex %q: %v\n", pattern, err)
	}
)

func compileToolRegex(pattern string) (*regexp.Regexp, error) {
	regexCacheMu.RLock()
	entry, ok := regexCache[pattern]
	regexCacheMu.RUnlock()
	if ok {
		return entry.re, entry.err
	}
	re, err := regexp.Compile(pattern)
	entry = compiledRegex{re: re, err: err}
	regexCacheMu.Lock()
	if existing, exists := regexCache[pattern]; exists {
		regexCacheMu.Unlock()
		return existing.re, existing.err
	}
	if len(regexCache) >= maxRegexCacheEntries {
		clear(regexCache)
	}
	regexCache[pattern] = entry
	regexCacheMu.Unlock()
	return entry.re, entry.err
}

func clampHookTimeout(ms int) time.Duration {
	if ms <= 0 {
		return defaultHookTimeout
	}
	maxMs := int(maxHookTimeout / time.Millisecond)
	if ms >= maxMs {
		return maxHookTimeout
	}
	return time.Duration(ms) * time.Millisecond
}

// cappedBuffer buffers up to limit bytes and discards excess writes cleanly so
// a noisy hook subprocess never blocks on a full pipe or exhausts memory.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newCappedBuffer(limit int) *cappedBuffer {
	return &cappedBuffer{limit: limit}
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	if c.limit > 0 {
		room := c.limit - c.buf.Len()
		if room <= 0 {
			c.truncated = true
			return n, nil
		}
		if len(p) > room {
			p = p[:room]
			c.truncated = true
		}
	}
	_, _ = c.buf.Write(p)
	return n, nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.truncated {
		b := c.buf.Bytes()
		// Trim at most 3 trailing bytes if truncation split a multi-byte UTF-8 rune.
		trimmed := 0
		for len(b) > 0 && trimmed < 3 {
			r, size := utf8.DecodeLastRune(b)
			if r != utf8.RuneError || size != 1 {
				break
			}
			if utf8.RuneStart(b[len(b)-1]) {
				b = b[:len(b)-1]
				break
			}
			b = b[:len(b)-1]
			trimmed++
		}
		return string(b) + hookTruncatedSuffix
	}
	return c.buf.String()
}

func (c *cappedBuffer) Truncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.truncated
}

func (c *cappedBuffer) RawBytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]byte, c.buf.Len())
	copy(out, c.buf.Bytes())
	return out
}

// Dispatch runs all matching hooks for the event in order.
// A hook blocks when: exit code 2, or stdout JSON {"decision":"block"}
// / {"permissionDecision":"deny"}. First block wins. Without a block, the
// result is nil unless some hook returned model context (Decision.Context).
func Dispatch(ctx context.Context, hooks []Hook, ev Event, payload Payload, projectDir string) *Decision {
	if ctx == nil {
		ctx = context.Background()
	}
	var combined *Decision
	payload.Event = string(ev)
	payload.Cwd = projectDir
	var payloadJSON []byte
	for _, h := range hooks {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if h.Event != ev {
			continue
		}
		target := payload.ToolName
		if target == "" {
			target = string(ev)
		}
		if h.ToolName != "" {
			re, err := compileToolRegex(h.ToolName)
			if err != nil {
				warnInvalidRegex(h.ToolName, err)
				continue
			}
			if !re.MatchString(target) {
				continue
			}
		}
		if payloadJSON == nil {
			var err error
			payloadJSON, err = json.Marshal(payload)
			if err != nil {
				return &Decision{Blocked: true, ExitCode: 1, Reason: fmt.Sprintf("hook error: marshal payload: %v", err)}
			}
		}
		dec, shouldBlock := runSingleHook(ctx, h, ev, payloadJSON, projectDir)
		if shouldBlock {
			return dec
		}
		if dec != nil && dec.Context != "" {
			if combined == nil {
				combined = &Decision{}
			}
			if combined.Context != "" {
				combined.Context += "\n"
			}
			combined.Context += dec.Context
			combined.Stdout += dec.Stdout
		}
	}
	return combined
}

func runSingleHook(ctx context.Context, h Hook, ev Event, payloadJSON []byte, projectDir string) (*Decision, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := clampHookTimeout(h.Timeout)
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	command := h.Command
	if runtime.GOOS == "windows" {
		if _, statErr := os.Stat(command); statErr == nil {
			command = filepath.ToSlash(command)
		}
	}
	prep, prepErr := prepareHook(hctx, procenv.Spec{
		UseLoginShell: true,
		Command:       command,
		Dir:           projectDir,
		Env:           map[string]string{"AFFER_PROJECT_DIR": projectDir},
	})
	if prep != nil && prep.Cleanup != nil {
		defer prep.Cleanup()
	}
	if prepErr != nil {
		return &Decision{Blocked: true, ExitCode: 1, Reason: fmt.Sprintf("hook error: %v", prepErr)}, true
	}

	cmd := prep.Cmd
	cmd.Stdin = bytes.NewReader(payloadJSON)
	out := newCappedBuffer(maxHookOutputBytes)
	errOut := newCappedBuffer(maxHookOutputBytes)
	cmd.Stdout = out
	cmd.Stderr = errOut
	// A descendant that escapes the process group (setsid, or any child
	// on platforms without group kill) can keep the output pipes open;
	// without a WaitDelay, Wait (and thus the hook timeout) blocks until
	// that process exits.
	cmd.WaitDelay = 2 * time.Second

	var err error
	timedOut := false
	if startErr := cmd.Start(); startErr != nil {
		err = startErr
	} else {
		pg := procenv.AssignProcessGroup(cmd)
		defer pg.Release()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err = <-done:
		case <-hctx.Done():
			timedOut = true
			pg.Kill(cmd)
			<-done
			err = hctx.Err()
		}
	}

	stdoutStr := out.String()
	stderrStr := errOut.String()
	dec := &Decision{Stdout: stdoutStr, Stderr: stderrStr}
	if err != nil {
		if timedOut {
			dec.Blocked = true
			dec.ExitCode = 1
			dec.Reason = formatHookError(err, stderrStr)
			return dec, true
		}
		if exitErr, ok := err.(*exec.ExitError); ok {
			dec.ExitCode = exitErr.ExitCode()
		} else {
			dec.Blocked = true
			dec.ExitCode = 1
			dec.Reason = formatHookError(err, stderrStr)
			return dec, true // infrastructure failure blocks conservatively
		}
	}
	if dec.ExitCode == 2 {
		dec.Blocked = true
		dec.Reason = strings0(stderrStr, strings0(stdoutStr, "blocked by hook "+h.Command))
		return dec, true
	}
	rawTrimmed := bytes.TrimSpace(out.RawBytes())
	var hd hookDecisionJSON
	parsed := json.Unmarshal(rawTrimmed, &hd) == nil
	if parsed && dec.ExitCode == 0 {
		if hd.Decision == "block" || hd.PermissionDecision == "deny" || hd.HookSpecificOutput.PermissionDecision == "deny" {
			dec.Blocked = true
			dec.Reason = strings0(hd.Reason, strings0(hd.HookSpecificOutput.PermissionDecisionReason, "blocked by hook "+h.Command))
			return dec, true
		}
	}
	if dec.ExitCode != 0 {
		return nil, false // a failed hook's output is not model context
	}
	if parsed {
		dec.Context = strings.TrimSpace(hd.HookSpecificOutput.AdditionalContext)
	} else if ev == UserPromptSubmit || ev == SessionStart {
		if !(out.Truncated() && bytes.HasPrefix(rawTrimmed, []byte("{"))) {
			dec.Context = strings.TrimSpace(stdoutStr)
		}
	}
	return dec, false
}

func formatHookError(err error, stderrStr string) string {
	stderrTrimmed := strings.TrimSpace(stderrStr)
	if stderrTrimmed == "" {
		return fmt.Sprintf("hook error: %v", err)
	}
	return fmt.Sprintf("hook error: %v: %s", err, stderrTrimmed)
}

func strings0(s, fallback string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return fallback
	}
	return s
}
