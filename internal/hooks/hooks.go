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
	"time"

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

// Hook is one configured hook.
type Hook struct {
	Event    Event  `json:"event"`
	ToolName string `json:"toolName,omitempty"` // regex matched against tool_name (or event)
	Command  string `json:"command"`
	Timeout  int    `json:"timeout,omitempty"` // ms, default 60000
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

// Dispatch runs all matching hooks for the event in order.
// A hook blocks when: exit code 2, or stdout JSON {"decision":"block"}
// / {"permissionDecision":"deny"}. First block wins. Without a block, the
// result is nil unless some hook returned model context (Decision.Context).
func Dispatch(ctx context.Context, hooks []Hook, ev Event, payload Payload, projectDir string) *Decision {
	var combined *Decision
	payload.Event = string(ev)
	payload.Cwd = projectDir
	for _, h := range hooks {
		if h.Event != ev {
			continue
		}
		target := payload.ToolName
		if target == "" {
			target = string(ev)
		}
		if h.ToolName != "" {
			re, err := regexp.Compile(h.ToolName)
			if err != nil || !re.MatchString(target) {
				continue
			}
		}
		timeout := 60 * time.Second
		if h.Timeout > 0 {
			timeout = time.Duration(h.Timeout) * time.Millisecond
		}
		hctx, cancel := context.WithTimeout(ctx, timeout)
		payloadJSON, _ := json.Marshal(payload)
		command := h.Command
		if runtime.GOOS == "windows" {
			if _, statErr := os.Stat(command); statErr == nil {
				command = filepath.ToSlash(command)
			}
		}
		cmd := exec.Command(shellPath(), "-c", command)
		cmd.Dir = projectDir
		cmd.Env = withEnvVar(procenv.Filtered(os.Environ()), "AFFER_PROJECT_DIR", projectDir)
		cmd.SysProcAttr = procAttrGroup()
		cmd.Stdin = bytes.NewReader(payloadJSON)
		var out bytes.Buffer
		cmd.Stdout = &out
		var errOut bytes.Buffer
		cmd.Stderr = &errOut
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
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err = <-done:
			case <-hctx.Done():
				timedOut = true
				killProcessGroup(cmd)
				<-done
				err = hctx.Err()
			}
		}
		cancel()
		dec := &Decision{Stdout: out.String(), Stderr: errOut.String()}
		if err != nil {
			if timedOut {
				dec.Blocked = true
				dec.ExitCode = 1
				dec.Reason = fmt.Sprintf("hook error: %v: %s", err, strings.TrimSpace(errOut.String()))
				return dec
			}
			if exitErr, ok := err.(*exec.ExitError); ok {
				dec.ExitCode = exitErr.ExitCode()
			} else {
				dec.Blocked = true
				dec.ExitCode = 1
				dec.Reason = fmt.Sprintf("hook error: %v: %s", err, strings.TrimSpace(errOut.String()))
				return dec // infrastructure failure blocks conservatively
			}
		}
		if dec.ExitCode == 2 {
			dec.Blocked = true
			dec.Reason = strings0(errOut.String(), strings0(out.String(), "blocked by hook "+h.Command))
			return dec
		}
		var hd hookDecisionJSON
		parsed := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &hd) == nil
		if parsed && dec.ExitCode == 0 {
			if hd.Decision == "block" || hd.PermissionDecision == "deny" || hd.HookSpecificOutput.PermissionDecision == "deny" {
				dec.Blocked = true
				dec.Reason = strings0(hd.Reason, strings0(hd.HookSpecificOutput.PermissionDecisionReason, "blocked by hook "+h.Command))
				return dec
			}
		}
		if dec.ExitCode != 0 {
			continue // a failed hook's output is not model context
		}
		if parsed {
			dec.Context = strings.TrimSpace(hd.HookSpecificOutput.AdditionalContext)
		} else if ev == UserPromptSubmit || ev == SessionStart {
			dec.Context = strings.TrimSpace(out.String())
		}
		if dec.Context != "" {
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

func strings0(s, fallback string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return fallback
	}
	return s
}

func withEnvVar(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if runtime.GOOS == "windows" {
			if len(e) >= len(prefix) && strings.EqualFold(e[:len(prefix)], prefix) {
				continue
			}
		} else if strings.HasPrefix(e, prefix) {
			continue
		}
		out = append(out, e)
	}
	return append(out, prefix+val)
}

func shellPath() string {
	if v := os.Getenv("SHELL"); v != "" {
		if runtime.GOOS != "windows" || !isWindowsAppsStub(v) {
			return v
		}
	}
	if runtime.GOOS == "windows" {
		if p := findGitBash(); p != "" {
			return p
		}
	}
	return "bash"
}

func isWindowsAppsStub(p string) bool {
	sl := strings.ToLower(filepath.ToSlash(p))
	return strings.Contains(sl, "/windowsapps/bash.exe") || strings.HasSuffix(sl, "/system32/bash.exe")
}

func findGitBash() string {
	candidates := []string{
		`C:\Program Files\Git\bin\bash.exe`,
		`C:\Program Files\Git\usr\bin\bash.exe`,
		`C:\Program Files (x86)\Git\bin\bash.exe`,
	}
	if gitPath, err := exec.LookPath("git"); err == nil {
		gitRoot := filepath.Dir(filepath.Dir(gitPath))
		candidates = append([]string{
			filepath.Join(gitRoot, "bin", "bash.exe"),
			filepath.Join(gitRoot, "usr", "bin", "bash.exe"),
		}, candidates...)
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	if p, err := exec.LookPath("bash"); err == nil && !isWindowsAppsStub(p) {
		return p
	}
	return ""
}
