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
		prep, prepErr := procenv.DefaultRunner().Prepare(hctx, procenv.Spec{
			UseLoginShell: true,
			Command:       command,
			Dir:           projectDir,
			Env:           map[string]string{"AFFER_PROJECT_DIR": projectDir},
		})
		if prepErr != nil {
			prep.Cleanup()
			cancel()
			return &Decision{Blocked: true, ExitCode: 1, Reason: fmt.Sprintf("hook error: %v", prepErr)}
		}
		cmd := prep.Cmd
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
				procenv.KillTree(cmd)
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
