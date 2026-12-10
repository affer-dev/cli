package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

// TestConsumeEventsNDJSON verifies stream-json envelopes are one JSON
// object per line from a fake agent event channel.
func TestConsumeEventsNDJSON(t *testing.T) {
	ch := make(chan schema.AgentEvent, 8)
	ch <- schema.AgentEvent{Type: "session", SessionID: "s1"}
	ch <- schema.AgentEvent{Type: "text_delta", Text: "he"}
	ch <- schema.AgentEvent{Type: "text_delta", Text: "llo"}
	ch <- schema.AgentEvent{Type: "tool_start", Tool: "read"}
	ch <- schema.AgentEvent{Type: "tool_result", Tool: "read", Output: "ok"}
	ch <- schema.AgentEvent{Type: "complete", Reason: schema.CompleteDone}
	close(ch)

	var out strings.Builder
	c := New(IO{Stdout: &out, Stderr: &out}, nil)
	res := c.consumeEvents(&out, &out, ch, &RunFlags{OutputFormat: "stream-json"})
	if res.Text != "hello" {
		t.Fatalf("text = %q", res.Text)
	}
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	n := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("line %d is not a JSON object: %q", n+1, line)
		}
		if _, ok := obj["type"]; !ok {
			t.Fatalf("envelope %d missing type: %v", n+1, obj)
		}
		n++
	}
	if n != 6 {
		t.Fatalf("emitted %d envelopes, want 6", n)
	}
}

// TestConsumeEventsTextMode verifies deltas are stitched in text mode.
func TestConsumeEventsTextMode(t *testing.T) {
	ch := make(chan schema.AgentEvent, 4)
	ch <- schema.AgentEvent{Type: "text_delta", Text: "a"}
	ch <- schema.AgentEvent{Type: "text_delta", Text: "b"}
	ch <- schema.AgentEvent{Type: "complete", Reason: schema.CompleteDone}
	close(ch)
	var out strings.Builder
	c := New(IO{Stdout: &out, Stderr: &out}, nil)
	res := c.consumeEvents(&out, &out, ch, &RunFlags{OutputFormat: "text"})
	if res.Text != "ab" || !strings.Contains(out.String(), "ab") {
		t.Fatalf("text=%q out=%q", res.Text, out.String())
	}
	if res.Reason != string(schema.CompleteDone) {
		t.Fatalf("reason = %q", res.Reason)
	}
}

// TestPipedStdinRequiresPrompt ensures an empty piped stdin is a usage
// error rather than an empty agent call.
func TestPipedStdinRequiresPrompt(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp+"/cfg")
	t.Setenv("AFFER_DATA_DIR", tmp+"/data")
	t.Setenv("HOME", tmp)
	var out strings.Builder
	c := New(IO{Stdout: &out, Stderr: &out, Stdin: strings.NewReader("")}, []string{"run"})
	if code := c.Run(); code != ExitUsage {
		t.Fatalf("exit = %d, want 2 (out=%q)", code, out.String())
	}
}

// TestExpandRunPrompt covers slash-command semantics for `afference run`:
// builtins reject, custom .md commands expand, unknown "/..." passes through.
func TestExpandRunPrompt(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp+"/cfg")
	root := tmp + "/proj"
	cmdDir := root + "/.affer/commands"
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\ndescription: greet\n---\nSay hello to $1.\n"
	if err := os.WriteFile(cmdDir+"/hello.md", []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	// Non-slash input passes through untouched.
	if p, rej, err := expandRunPrompt(root, "fix the bug"); err != nil || rej != "" || p != "fix the bug" {
		t.Fatalf("plain prompt: %q %q %v", p, rej, err)
	}
	// Builtin interactive command is rejected by name.
	if p, rej, err := expandRunPrompt(root, "/recap"); err != nil || rej != "recap" || p != "" {
		t.Fatalf("builtin: %q %q %v", p, rej, err)
	}
	// Custom project command expands ($1 -> first arg).
	p, rej, err := expandRunPrompt(root, "/project:hello world")
	if err != nil || rej != "" {
		t.Fatalf("custom: rej=%q err=%v", rej, err)
	}
	if !strings.Contains(p, "Say hello") || !strings.Contains(p, "world") {
		t.Fatalf("expanded prompt = %q", p)
	}
	// Unknown slash input passes through unchanged (model sees literal text).
	if p, rej, err := expandRunPrompt(root, "/notacommand hi"); err != nil || rej != "" || p != "/notacommand hi" {
		t.Fatalf("unknown: %q %q %v", p, rej, err)
	}
}

func TestParseRunFlagsPermissionModeValidation(t *testing.T) {
	var out, errOut bytes.Buffer
	valid := map[string]string{
		"default":            "default",
		"plan":               "plan",
		"acceptEdits":        "acceptEdits",
		"accept-edits":       "acceptEdits",
		"bypassPermissions":  "bypassPermissions",
		"bypass-permissions": "bypassPermissions",
	}
	for raw, want := range valid {
		out.Reset()
		errOut.Reset()
		flags, code := parseRunFlags([]string{"--permission-mode", raw, "hello"}, &out, &errOut)
		if code != -1 || flags == nil {
			t.Fatalf("parseRunFlags(--permission-mode %q) failed: code=%d err=%s", raw, code, errOut.String())
		}
		if flags.PermMode != want {
			t.Fatalf("PermMode(%q) = %q, want %q", raw, flags.PermMode, want)
		}
	}

	for _, invalid := range []string{"bogus", "", "   "} {
		out.Reset()
		errOut.Reset()
		if _, code := parseRunFlags([]string{"--permission-mode", invalid, "hello"}, &out, &errOut); code != ExitUsage {
			t.Fatalf("parseRunFlags(--permission-mode %q) code = %d, want ExitUsage (%d)", invalid, code, ExitUsage)
		}
	}
}

func TestRunOnceNilFlagsNoPanic(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Chdir(tmp)

	var out, errOut bytes.Buffer
	c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, nil)
	_, code := c.RunOnce(context.Background(), &config.Config{}, nil)
	if code == ExitOK {
		t.Fatalf("RunOnce(nil flags, no model) unexpectedly returned ExitOK")
	}
}

func TestRunOnceEphemeralForkDeletesForkedSessionKeepsSource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"forked ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cfgPath := filepath.Join(tmp, "extra-config.json")
	cfgJSON := `{"model":"mock/m1","providers":{"mock":{"type":"openai-compatible","baseURL":"` + srv.URL + `","apiKey":"k","models":["m1"]}}}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(tmp)

	// Seed a source session in the dataDir SQLite store.
	st, err := store.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	const srcID = "src-session-1"
	const forkID = "ephemeral-fork-1"
	if _, err := st.CreateSession(&schema.Session{
		ID:         srcID,
		SessionID:  srcID,
		Title:      "source",
		ProjectDir: tmp,
		Model:      "mock/m1",
	}); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
		"--data-dir", dataDir,
		"--config", cfgPath,
		"run",
		"--model", "mock/m1",
		"--fork", srcID,
		"--session-id", forkID,
		"--ephemeral",
		"hello fork",
	})
	if code := c.Run(); code != ExitOK {
		t.Fatalf("ephemeral fork run failed: code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}

	// Verify forked session was deleted while source session remains intact.
	st2, err := store.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if _, err := st2.GetSession(srcID); err != nil {
		t.Fatalf("source session %q should remain intact, got err: %v", srcID, err)
	}
	if _, err := st2.GetSession(forkID); err == nil {
		t.Fatalf("ephemeral forked session %q was leaked in SQLite", forkID)
	}
}
