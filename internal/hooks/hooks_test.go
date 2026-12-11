package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestPreToolUseExit2Blocks(t *testing.T) {
	dir := t.TempDir()
	hooks := []Hook{{Event: PreToolUse, ToolName: "bash", Command: "exit 2"}}
	dec := Dispatch(context.Background(), hooks, PreToolUse, Payload{Event: "PreToolUse", ToolName: "bash"}, dir)
	if dec == nil || !dec.Blocked {
		t.Fatalf("exit 2 must block: %+v", dec)
	}
}

func TestJSONBlockDecision(t *testing.T) {
	dir := t.TempDir()
	hooks := []Hook{{Event: PreToolUse, Command: `echo '{"decision":"block","reason":"no writes on friday"}'`}}
	dec := Dispatch(context.Background(), hooks, PreToolUse, Payload{ToolName: "write"}, dir)
	if dec == nil || !dec.Blocked || !strings.Contains(dec.Reason, "friday") {
		t.Fatalf("JSON block failed: %+v", dec)
	}
}

func TestPermissionDenyDecision(t *testing.T) {
	dir := t.TempDir()
	hooks := []Hook{{Event: PreToolUse, Command: `echo '{"permissionDecision":"deny","reason":"nope"}'`}}
	dec := Dispatch(context.Background(), hooks, PreToolUse, Payload{ToolName: "bash"}, dir)
	if dec == nil || !dec.Blocked {
		t.Fatalf("permissionDecision deny must block: %+v", dec)
	}
}

func TestToolNameRegexFilter(t *testing.T) {
	dir := t.TempDir()
	hooks := []Hook{{Event: PreToolUse, ToolName: "^bash$", Command: "exit 2"}}
	dec := Dispatch(context.Background(), hooks, PreToolUse, Payload{ToolName: "read"}, dir)
	if dec != nil {
		t.Fatal("read must not trigger bash-scoped hook")
	}
}

func TestNonZeroNonTwoExitDoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	hooks := []Hook{{Event: PreToolUse, Command: "exit 1"}}
	dec := Dispatch(context.Background(), hooks, PreToolUse, Payload{ToolName: "bash"}, dir)
	if dec != nil && dec.Blocked {
		t.Fatal("exit 1 must not block")
	}
}

func TestFailedHookCannotBlockThroughJSON(t *testing.T) {
	dec := Dispatch(context.Background(), []Hook{{Event: PreToolUse, Command: `echo '{"decision":"block","reason":"failed output"}'; exit 1`}}, PreToolUse, Payload{}, t.TempDir())
	if dec != nil && dec.Blocked {
		t.Fatalf("failed hook JSON blocked: %+v", dec)
	}
}

func TestPayloadAliasesResponseAndDispatchEvent(t *testing.T) {
	payload := Payload{Event: string(PostToolUse), SessionID: "session", ToolName: "read", Args: map[string]any{"path": "file"}, Output: map[string]any{"output": "result", "is_error": false}}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"event", "hook_event_name", "session_id", "sessionID", "tool_name", "toolName", "tool_input", "args", "tool_response"} {
		if _, ok := got[key]; !ok {
			t.Errorf("payload missing %s", key)
		}
	}
	dec := Dispatch(context.Background(), []Hook{{Event: SessionStart, Command: "printf 'payload: '; cat"}}, SessionStart, Payload{}, t.TempDir())
	if dec == nil || !strings.Contains(dec.Context, `"hook_event_name":"SessionStart"`) {
		t.Fatalf("dispatch event missing: %+v", dec)
	}
}

func TestNestedHookDenyHasUsefulFallbackReason(t *testing.T) {
	dec := Dispatch(context.Background(), []Hook{{Event: PreToolUse, Command: `echo '{"hookSpecificOutput":{"permissionDecision":"deny"}}'`}}, PreToolUse, Payload{}, t.TempDir())
	if dec == nil || !dec.Blocked || dec.Reason == "" {
		t.Fatalf("empty block reason: %+v", dec)
	}
}

func TestPayloadOnStdinAndEnv(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "hook.sh")
	os.WriteFile(script, []byte(`[ -n "$AFFER_PROJECT_DIR" ] && cat | grep -q SessionStart && exit 0 || exit 3`), 0o755)
	hooks := []Hook{{Event: SessionStart, Command: script}}
	dec := Dispatch(context.Background(), hooks, SessionStart, Payload{Event: "SessionStart", SessionID: "s1"}, dir)
	if dec != nil && dec.Blocked {
		t.Fatalf("payload/env test failed: %+v", dec)
	}
}

func TestCappedBufferUTF8SafeTruncation(t *testing.T) {
	// "hello" (5 bytes) + "🚀" (4 bytes) + "world" (5 bytes) = 14 bytes.
	// Limits 6, 7, 8 split "🚀" mid-rune; all must produce valid UTF-8 + suffix.
	in := []byte("hello🚀world")
	for _, limit := range []int{6, 7, 8} {
		cb := newCappedBuffer(limit)
		if _, err := cb.Write(in); err != nil {
			t.Fatalf("limit %d Write: %v", limit, err)
		}
		got := cb.String()
		if !utf8.ValidString(got) {
			t.Fatalf("limit %d produced invalid UTF-8: %q", limit, got)
		}
		want := "hello" + hookTruncatedSuffix
		if got != want {
			t.Fatalf("limit %d String() = %q, want %q", limit, got, want)
		}
	}

	// Limit 9 fits "hello🚀" cleanly before truncating "world".
	cb := newCappedBuffer(9)
	_, _ = cb.Write(in)
	if got, want := cb.String(), "hello🚀"+hookTruncatedSuffix; got != want || !utf8.ValidString(got) {
		t.Fatalf("limit 9 String() = %q, want %q", got, want)
	}
}

func TestDispatchShortCircuitsCanceledContext(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "ran.txt")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	hooks := []Hook{
		{Event: PreToolUse, Command: "echo ran > " + filepath.ToSlash(sentinel)},
	}
	dec := Dispatch(ctx, hooks, PreToolUse, Payload{ToolName: "bash"}, dir)
	if dec != nil {
		t.Fatalf("canceled Dispatch returned %+v, want nil", dec)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("canceled Dispatch executed hook subprocess (sentinel err=%v)", err)
	}
}

func TestRunSingleHookErrorFormattingAndTruncatedJSONGuard(t *testing.T) {
	dir := t.TempDir()

	// 1. Failing (timed out) hook with empty stderr must not have trailing ": ".
	dec := Dispatch(context.Background(), []Hook{
		{Event: PreToolUse, Command: "sleep 2", Timeout: 50},
	}, PreToolUse, Payload{ToolName: "bash"}, dir)
	if dec == nil || !dec.Blocked {
		t.Fatalf("timed-out hook did not block: %+v", dec)
	}
	if strings.HasSuffix(dec.Reason, ": ") || strings.HasSuffix(dec.Reason, ":") {
		t.Fatalf("empty stderr produced dangling colon in Reason: %q", dec.Reason)
	}

	// 2. Failing (timed out) hook with stderr must include ": <stderr>".
	decErr := Dispatch(context.Background(), []Hook{
		{Event: PreToolUse, Command: "echo boom >&2; sleep 2", Timeout: 100},
	}, PreToolUse, Payload{ToolName: "bash"}, dir)
	if decErr == nil || !decErr.Blocked || !strings.Contains(decErr.Reason, ": boom") {
		t.Fatalf("stderr not formatted into Reason: %+v", decErr)
	}

	// 3. Truncated JSON stdout on UserPromptSubmit must NOT inject broken JSON into Context.
	truncCmd := `printf '{"hookSpecificOutput":{"additionalContext":"'; head -c 300000 /dev/zero | tr '\0' 'a'; printf '"}} '`
	decTrunc := Dispatch(context.Background(), []Hook{
		{Event: UserPromptSubmit, Command: truncCmd},
	}, UserPromptSubmit, Payload{Prompt: "hi"}, dir)
	if decTrunc != nil && decTrunc.Context != "" {
		t.Fatalf("truncated JSON was injected as Context (len=%d)", len(decTrunc.Context))
	}

	// 4. Normal plain-text stdout on UserPromptSubmit still populates Context.
	decPlain := Dispatch(context.Background(), []Hook{
		{Event: UserPromptSubmit, Command: "echo plain context line"},
	}, UserPromptSubmit, Payload{Prompt: "hi"}, dir)
	if decPlain == nil || decPlain.Context != "plain context line" {
		t.Fatalf("plain-text UserPromptSubmit Context = %+v, want 'plain context line'", decPlain)
	}
}

func TestDispatchNilContextExecutesMatchingHookWithoutPanic(t *testing.T) {
	dir := t.TempDir()
	hooks := []Hook{{Event: PreToolUse, ToolName: "^bash$", Command: "exit 2"}}
	dec := Dispatch(nil, hooks, PreToolUse, Payload{ToolName: "bash"}, dir)
	if dec == nil || !dec.Blocked {
		t.Fatalf("Dispatch(nil, ...) expected block decision, got: %+v", dec)
	}
}

func TestCompileToolRegexBoundedCacheConcurrent(t *testing.T) {
	regexCacheMu.Lock()
	clear(regexCache)
	regexCacheMu.Unlock()

	const workers = 8
	const perWorker = 80
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				pat := fmt.Sprintf("^tool_%d_%d$", id, i)
				re, err := compileToolRegex(pat)
				if err != nil || re == nil || !re.MatchString(fmt.Sprintf("tool_%d_%d", id, i)) {
					t.Errorf("compileToolRegex(%q) failed: re=%v err=%v", pat, re, err)
					return
				}
			}
			// Also exercise invalid regex caching under concurrency.
			if _, err := compileToolRegex(fmt.Sprintf("[invalid_%d", id)); err == nil {
				t.Errorf("expected error for invalid regex")
			}
		}(w)
	}
	wg.Wait()

	regexCacheMu.RLock()
	size := len(regexCache)
	regexCacheMu.RUnlock()
	if size == 0 || size > maxRegexCacheEntries {
		t.Fatalf("regexCache size = %d, want 1..%d", size, maxRegexCacheEntries)
	}
}

func TestDispatchCanceledContextShortCircuitsAndTimeoutKillsTree(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran.txt")

	// 1. Pre-canceled context must not execute the hook.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	dec := Dispatch(canceledCtx, []Hook{{
		Event:   PreToolUse,
		Command: fmt.Sprintf("echo ran > %q && exit 2", marker),
	}}, PreToolUse, Payload{ToolName: "bash"}, dir)
	if dec != nil {
		t.Fatalf("expected nil decision on pre-canceled ctx, got %+v", dec)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("hook should not have executed on pre-canceled ctx")
	}

	// 2. Timeout must kill descendant process tree promptly via ProcessGroup.
	start := time.Now()
	dec = Dispatch(context.Background(), []Hook{{
		Event:   PreToolUse,
		Command: "sleep 15 & wait",
		Timeout: 150,
	}}, PreToolUse, Payload{ToolName: "bash"}, dir)
	elapsed := time.Since(start)
	if dec == nil || !dec.Blocked {
		t.Fatalf("timed-out hook must block, got %+v", dec)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("timed-out hook took too long (%v), descendant tree may not have been killed", elapsed)
	}
}
