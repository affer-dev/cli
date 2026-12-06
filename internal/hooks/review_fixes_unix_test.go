//go:build linux

package hooks

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

// A hook whose descendant escapes the process group must still honor the timeout.
func TestHookTimeoutWithEscapedDescendant(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not available")
	}
	hs := []Hook{{Event: PreToolUse, Command: "setsid sleep 20 & sleep 20", Timeout: 200}}
	start := time.Now()
	dec := Dispatch(context.Background(), hs, PreToolUse, Payload{ToolName: "bash"}, t.TempDir())
	if el := time.Since(start); el > 8*time.Second {
		t.Fatalf("hook timeout took %s", el)
	}
	if dec == nil || !dec.Blocked {
		t.Fatalf("timed-out hook should block: %+v", dec)
	}
}
