package tui

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/agent"
	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/tools"
	tea "github.com/charmbracelet/bubbletea"
)

func clipboardPNG(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func beginClipboardPaste(t *testing.T, m model, content clipboardContent, err error) (model, tea.Msg) {
	t.Helper()
	calls := 0
	m.readClipboard = func(ctx context.Context) (clipboardContent, error) {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Error("clipboard read has no timeout")
		}
		return content, err
	}
	draft := m.app.Input
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlV})
	m = next.(model)
	if cmd == nil || calls != 0 || !m.clipboardPending || m.app.Input != draft || m.app.IsRunning() {
		t.Fatalf("paste must read asynchronously without submitting: calls=%d pending=%v input=%q", calls, m.clipboardPending, m.app.Input)
	}
	if _, duplicate := m.Update(tea.KeyMsg{Type: tea.KeyCtrlV}); duplicate != nil {
		t.Fatal("duplicate clipboard read started")
	}
	return m, cmd()
}

func TestClipboardImagePasteUsesAttachmentFlow(t *testing.T) {
	for _, draft := range []string{"", "look界here"} {
		t.Run(draft, func(t *testing.T) {
			app, tmp := newTestApp(t)
			app.dataDir = filepath.Join(tmp, "data with spaces")
			m := newModel(app)
			cursor := len([]rune(draft))
			if draft != "" {
				cursor = len([]rune("look界"))
			}
			m.setInput(draft, cursor)
			data := clipboardPNG(t)
			m, msg := beginClipboardPaste(t, m, clipboardContent{Image: data}, nil)
			next, cmd := m.Update(msg)
			m = next.(model)
			if cmd != nil || m.clipboardPending || app.IsRunning() || !m.slashDismissed {
				t.Fatal("paste submitted a prompt or left a pending read/completion")
			}
			attachments, err := app.resolveAttachments(app.Input)
			if err != nil || len(attachments) != 1 || attachments[0].Mime != "image/png" {
				t.Fatalf("paste did not resolve as an image: %+v %v; draft=%q", attachments, err, app.Input)
			}
			path := attachments[0].Path
			if filepath.Dir(path) != filepath.Join(app.dataDir, "attachments") {
				t.Fatalf("image saved outside app data: %q", path)
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("saved image differs: %v", err)
			}
			token := "@\"" + filepath.ToSlash(path) + "\" "
			want := token
			if draft != "" {
				want = "look界 " + token + "here"
			}
			if app.Input != want || m.cursor != len([]rune(strings.TrimSuffix(want, "here"))) {
				t.Fatalf("draft/cursor damaged: input=%q cursor=%d want=%q", app.Input, m.cursor, want)
			}
			// Existing @path files compose with clipboard images and keep read rules.
			if err := os.WriteFile(filepath.Join(app.Root, "notes.txt"), []byte("notes"), 0o600); err != nil {
				t.Fatal(err)
			}
			attachments, err = app.resolveAttachments(app.Input + " @notes.txt")
			if err != nil || len(attachments) != 2 || attachments[1].Text != "notes" {
				t.Fatalf("existing @path attachment regressed: %+v %v", attachments, err)
			}
			app.permEngine = &permissions.Engine{Cfg: permissions.Config{Root: app.Root, Rules: permissions.Rules{Deny: []string{"Read"}}}}
			if _, err := app.resolveAttachments(app.Input); err == nil {
				t.Fatal("clipboard image bypassed read rules")
			}
		})
	}
}

func TestClipboardPasteTextEmptyAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content clipboardContent
		err     error
		want    string
		notice  string
	}{
		{name: "text", content: clipboardContent{Text: "界\r\n/exit\x00\x1b\tend"}, want: "ab界\n/exit\tendcd"},
		{name: "empty", want: "abcd"},
		{name: "read error", err: errors.New("clipboard unavailable"), want: "abcd", notice: "clipboard unavailable"},
		{name: "timeout", err: context.DeadlineExceeded, want: "abcd", notice: "deadline exceeded"},
		{name: "invalid image", content: clipboardContent{Image: []byte("not a PNG")}, want: "abcd", notice: "valid PNG"},
		{name: "oversized image", content: clipboardContent{Image: make([]byte, maxClipboardBytes+1)}, want: "abcd", notice: "exceeds 10 MiB"},
		{name: "oversized text", content: clipboardContent{Text: strings.Repeat("x", maxClipboardBytes+1)}, want: "abcd", notice: "exceeds 10 MiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, _ := newTestApp(t)
			m := newModel(app)
			m.setInput("abcd", 2)
			m, msg := beginClipboardPaste(t, m, tc.content, tc.err)
			next, cmd := m.Update(msg)
			m = next.(model)
			if app.Input != tc.want || cmd != nil || app.IsRunning() || m.clipboardPending {
				t.Fatalf("paste result input=%q cmd=%v pending=%v", app.Input, cmd != nil, m.clipboardPending)
			}
			if tc.notice != "" && !strings.Contains(app.VM.Notice, tc.notice) {
				t.Fatalf("missing error %q: %q", tc.notice, app.VM.Notice)
			}
			if files, _ := os.ReadDir(filepath.Join(app.dataDir, "attachments")); len(files) != 0 {
				t.Fatalf("non-image paste left files: %v", files)
			}
		})
	}
}

func TestClipboardPasteRejectsStaleDraftsAndDialogs(t *testing.T) {
	for _, change := range []string{"edited", "cleared and restored", "session", "modal", "permission", "history"} {
		t.Run(change, func(t *testing.T) {
			app, _ := newTestApp(t)
			m := newModel(app)
			m.setInput("draft", 5)
			m, msg := beginClipboardPaste(t, m, clipboardContent{Image: clipboardPNG(t)}, nil)
			switch change {
			case "edited":
				m.setInput("new draft", 9)
			case "cleared and restored":
				m.setInput("", 0)
				m.setInput("draft", 5)
			case "session":
				app.sessionID = "different-session"
			case "modal":
				m.modal = modalHelp
			case "permission":
				m.req = &uiRequestMsg{}
			case "history":
				m.historySearch = true
			}
			want := app.Input
			next, _ := m.Update(msg)
			m = next.(model)
			if app.Input != want || m.clipboardPending || !strings.Contains(app.VM.Notice, "paste again") {
				t.Fatalf("stale paste modified draft: %q notice=%q", app.Input, app.VM.Notice)
			}
			if files, _ := os.ReadDir(filepath.Join(app.dataDir, "attachments")); len(files) != 0 {
				t.Fatalf("stale paste left files: %v", files)
			}
		})
	}
}

func TestClipboardImagePasteRejectsNonAttachmentContexts(t *testing.T) {
	for _, draft := range []string{"!echo ", "```go\ncode ", "~~~\ncode "} {
		t.Run(draft, func(t *testing.T) {
			app, _ := newTestApp(t)
			m := newModel(app)
			m.setInput(draft, len([]rune(draft)))
			m, msg := beginClipboardPaste(t, m, clipboardContent{Image: clipboardPNG(t)}, nil)
			_, _ = m.Update(msg)
			if app.Input != draft || !strings.Contains(app.VM.Notice, "cannot be attached") {
				t.Fatalf("silently lost image: input=%q notice=%q", app.Input, app.VM.Notice)
			}
			if files, _ := os.ReadDir(filepath.Join(app.dataDir, "attachments")); len(files) != 0 {
				t.Fatalf("rejected paste left files: %v", files)
			}
		})
	}
}

func TestClipboardAltVPasteAndBracketedText(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)
	m.readClipboard = func(context.Context) (clipboardContent, error) {
		return clipboardContent{Text: "clipboard text"}, nil
	}
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}, Alt: true})
	m = next.(model)
	if cmd == nil || !m.clipboardPending {
		t.Fatal("Alt+V did not start paste")
	}
	next, _ = m.Update(cmd())
	m = next.(model)
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("\nplain terminal paste"), Paste: true})
	m = next.(model)
	if cmd != nil || app.Input != "clipboard text\nplain terminal paste" || app.IsRunning() {
		t.Fatalf("bracketed text paste regressed: %q", app.Input)
	}
	if !strings.Contains(m.View(), "plain terminal paste") {
		t.Fatal("pasted text missing from composer")
	}
}

func TestClipboardDurableAndEphemeralCopiesHaveIndependentOwnership(t *testing.T) {
	dataDir := t.TempDir()
	data := clipboardPNG(t)
	durable, err := saveClipboardImage(dataDir, data, false)
	if err != nil {
		t.Fatal(err)
	}
	ephemeral, err := saveClipboardImage(dataDir, data, true)
	if err != nil {
		t.Fatal(err)
	}
	if durable == ephemeral {
		t.Fatal("ephemeral paste reused shared durable blob")
	}
	if err := os.Remove(ephemeral); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(durable); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("ephemeral cleanup damaged durable blob: err=%v", err)
	}
}

func TestClipboardImageLifetime(t *testing.T) {
	for _, mode := range []string{"ephemeral", "durable", "new session", "durable fork"} {
		t.Run(mode, func(t *testing.T) {
			app, _ := newTestApp(t)
			app.ephemeral = mode != "durable"
			m, msg := beginClipboardPaste(t, newModel(app), clipboardContent{Image: clipboardPNG(t)}, nil)
			_, _ = m.Update(msg)
			attachments, err := app.resolveAttachments(app.Input)
			if err != nil || len(attachments) != 1 {
				t.Fatalf("image not attached: %+v %v", attachments, err)
			}
			path := attachments[0].Path
			if mode == "new session" {
				app.NewSession()
			}
			if mode == "durable fork" {
				if _, err := app.ensureSessionPersisted(); err != nil {
					t.Fatal(err)
				}
				if err := app.Store.AppendMessage(&schema.Message{
					ID: newID("msg"), SessionID: app.SessionID(), Role: schema.RoleUser,
					Parts: []schema.Part{{ID: newID("part"), Type: schema.PartAttachment, Path: path, Mime: "image/png"}},
				}); err != nil {
					t.Fatal(err)
				}
				if err := app.ForkSession(); err != nil {
					t.Fatal(err)
				}
			}
			app.Close()
			_, err = os.Stat(path)
			keep := mode == "durable" || mode == "durable fork"
			if keep && err != nil || !keep && !os.IsNotExist(err) {
				t.Fatalf("wrong clipboard file lifetime: keep=%v err=%v", keep, err)
			}
		})
	}
}

func TestClipboardImageReachesAgentAndQueuedHistory(t *testing.T) {
	app, _ := newTestApp(t)
	requests := make(chan ai.ChatRequest, 4)
	provider := &recordingProvider{onReq: func(req ai.ChatRequest) { requests <- req }}
	app.Agent = agent.New(agent.Options{
		Model: "test/m", ProjectDir: app.Root, Store: app.Store, Registry: tools.NewRegistry(),
		Perm: &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModeBypass}},
		Hooks: agent.Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return provider, schema.ModelPrice{ContextWindow: 100000, DefaultMaxTokens: 1024, SupportsAttachments: true}, nil
			},
		},
	})
	m := newModel(app)
	m, msg := beginClipboardPaste(t, m, clipboardContent{Image: clipboardPNG(t)}, nil)
	next, _ := m.Update(msg)
	m = next.(model)
	prompt := app.Input
	if _, err := app.ensureSessionPersisted(); err != nil {
		t.Fatal(err)
	}
	if _, err := app.EnqueuePrompt("queued " + prompt); err != nil {
		t.Fatal(err)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if m.evCh == nil || app.Input != "" {
		t.Fatal("Enter did not submit image-only draft")
	}
	for range m.evCh {
	}
	if len(requests) != 2 {
		t.Fatalf("expected primary and queued runs, got %d", len(requests))
	}
	for i := 0; i < 2; i++ {
		req := <-requests
		last := req.Messages[len(req.Messages)-1]
		attached := false
		for _, part := range last.Parts {
			attached = attached || part.Type == schema.PartAttachment && part.Mime == "image/png"
		}
		if !attached {
			t.Fatalf("run %d did not deliver an image to the provider: %+v", i, last)
		}
	}
	history, err := app.Store.History(app.SessionID(), false)
	if err != nil {
		t.Fatal(err)
	}
	images := 0
	for _, message := range history {
		for _, part := range message.Parts {
			if part.Type == schema.PartAttachment {
				images++
				if part.Mime != "image/png" {
					t.Fatalf("wrong image MIME: %q", part.Mime)
				}
				if _, err := os.Stat(part.Path); err != nil {
					t.Fatalf("saved history image missing: %v", err)
				}
			}
		}
	}
	if images != 2 {
		t.Fatalf("expected persisted images for both runs, got %d: %+v", images, history)
	}
}

func TestReadSystemClipboardAdapters(t *testing.T) {
	data := clipboardPNG(t)
	windows, _ := json.Marshal(clipboardContent{Image: data})
	for _, tc := range []struct {
		name    string
		goos    string
		wayland bool
		command string
		args    []string
		output  []byte
	}{
		{"windows", "windows", false, "powershell.exe", []string{"-NoProfile", "-NonInteractive", "-STA", "-Command", windowsClipboardScript}, windows},
		{"macOS", "darwin", false, "osascript", []string{"-e", "the clipboard as «class PNGf»"}, []byte("«data PNGf" + hex.EncodeToString(data) + "»\n")},
		{"X11", "linux", false, "xclip", []string{"-selection", "clipboard", "-out", "-target", "image/png"}, data},
		{"Wayland", "linux", true, "wl-paste", []string{"--no-newline", "--type", "image/png"}, data},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			got, err := readSystemClipboard(context.Background(), tc.goos, tc.wayland, func(_ context.Context, limit int, name string, args ...string) ([]byte, error) {
				calls++
				if name != tc.command || !reflect.DeepEqual(args, tc.args) || limit < len(tc.output) || limit > 2*maxClipboardBytes+1024 {
					t.Fatalf("wrong helper: %s %v limit=%d", name, args, limit)
				}
				return tc.output, nil
			})
			if err != nil || !bytes.Equal(got.Image, data) || calls != 1 {
				t.Fatalf("image read failed: %+v %v calls=%d", got, err, calls)
			}
		})
	}
}

func TestReadSystemClipboardTextFallbackAndFailures(t *testing.T) {
	t.Setenv("WSL_DISTRO_NAME", "")
	t.Setenv("WSL_INTEROP", "")
	for _, tc := range []struct {
		goos      string
		wayland   bool
		command   string
		args      []string
		imgChecks int
	}{
		{"darwin", false, "pbpaste", nil, 2},
		{"linux", false, "xclip", []string{"-selection", "clipboard", "-out", "-target", "UTF8_STRING"}, 1},
		{"linux", true, "wl-paste", []string{"--no-newline", "--type", "text"}, 1},
	} {
		t.Run(tc.command, func(t *testing.T) {
			calls := 0
			got, err := readSystemClipboard(context.Background(), tc.goos, tc.wayland, func(_ context.Context, _ int, name string, args ...string) ([]byte, error) {
				calls++
				if calls <= tc.imgChecks {
					return nil, errors.New("no image format")
				}
				if name != tc.command || !reflect.DeepEqual(args, tc.args) {
					t.Fatalf("wrong text fallback: %s %v", name, args)
				}
				return []byte("text\n界"), nil
			})
			if err != nil || got.Text != "text\n界" || calls != tc.imgChecks+1 {
				t.Fatalf("text fallback: %+v %v calls=%d", got, err, calls)
			}
		})
	}
	for _, failure := range []error{errClipboardTooLarge, exec.ErrNotFound, context.DeadlineExceeded} {
		calls := 0
		_, err := readSystemClipboard(context.Background(), "linux", false, func(context.Context, int, string, ...string) ([]byte, error) {
			calls++
			return nil, failure
		})
		wantMax := 1
		if failure == exec.ErrNotFound || failure == context.DeadlineExceeded {
			wantMax = 2
		}
		if err == nil || calls > wantMax {
			t.Fatalf("helper failure swallowed: %v got=%v calls=%d", failure, err, calls)
		}
	}
	for _, tc := range []struct{ output, want string }{
		{`{"text":"hello 界"}`, "hello 界"},
		{`{}`, ""},
	} {
		got, err := readSystemClipboard(context.Background(), "windows", false, func(context.Context, int, string, ...string) ([]byte, error) {
			return []byte(tc.output), nil
		})
		if err != nil || got.Text != tc.want {
			t.Fatalf("Windows text response: %+v %v", got, err)
		}
	}
	_, err := readSystemClipboard(context.Background(), "windows", false, func(context.Context, int, string, ...string) ([]byte, error) {
		return []byte("invalid JSON with private clipboard data"), nil
	})
	if err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("malformed response not handled privately: %v", err)
	}
}

func TestClipboardBufferBoundsOutput(t *testing.T) {
	b := &clipboardBuffer{limit: 4}
	if _, err := b.Write([]byte("1234")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("5")); !errors.Is(err, errClipboardTooLarge) || b.buffer.Len() != 4 {
		t.Fatalf("output bound failed: len=%d err=%v", b.buffer.Len(), err)
	}
}

func TestClipboardCommandLimitsAndTimeout(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AFFER_TEST_CLIPBOARD_HELPER", "1")
	args := []string{"-test.run=^TestClipboardCommandHelperProcess$", "--"}
	if _, err := runClipboardCommand(context.Background(), 4, exe, append(args, "output")...); !errors.Is(err, errClipboardTooLarge) {
		t.Fatalf("helper output was not bounded: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := runClipboardCommand(ctx, 4, exe, append(args, "wait")...); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("helper was not stopped by its timeout: %v", err)
	}
}

func TestClipboardCommandHelperProcess(t *testing.T) {
	if os.Getenv("AFFER_TEST_CLIPBOARD_HELPER") != "1" {
		return
	}
	switch os.Args[len(os.Args)-1] {
	case "wait":
		time.Sleep(30 * time.Second)
	case "stderr_fail":
		_, _ = os.Stderr.WriteString("Clipboard image exceeds 10 MiB\n" + strings.Repeat("x", maxClipboardStderrBytes*2))
		os.Exit(1)
	case "overflow_exit":
		_, _ = os.Stdout.WriteString("1234567890")
		os.Exit(2)
	default:
		_, _ = os.Stdout.WriteString("12345")
	}
	os.Exit(0)
}

func TestCappedStderrBuffer(t *testing.T) {
	b := &cappedStderrBuffer{limit: maxClipboardStderrBytes}
	chunk := bytes.Repeat([]byte("e"), maxClipboardStderrBytes+512)
	n, err := b.Write(chunk)
	if err != nil || n != len(chunk) {
		t.Fatalf("Write returned (%d, %v), want (%d, nil)", n, err, len(chunk))
	}
	if b.buffer.Len() != maxClipboardStderrBytes {
		t.Fatalf("retained %d bytes, want %d", b.buffer.Len(), maxClipboardStderrBytes)
	}
	n2, err2 := b.Write([]byte("more"))
	if err2 != nil || n2 != 4 || b.buffer.Len() != maxClipboardStderrBytes {
		t.Fatalf("second Write returned (%d, %v) len=%d", n2, err2, b.buffer.Len())
	}
}

func TestRunClipboardCommandStderrOverflowAndNotFound(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AFFER_TEST_CLIPBOARD_HELPER", "1")
	args := []string{"-test.run=^TestClipboardCommandHelperProcess$", "--"}

	// Overflow + non-zero exit still deterministically returns errClipboardTooLarge.
	if _, err := runClipboardCommand(context.Background(), 4, exe, append(args, "overflow_exit")...); !errors.Is(err, errClipboardTooLarge) {
		t.Fatalf("expected errClipboardTooLarge on overflow+exit, got %v", err)
	}

	// Non-zero exit surfaces bounded stderr diagnostic.
	_, err = runClipboardCommand(context.Background(), 64, exe, append(args, "stderr_fail")...)
	if err == nil || !strings.Contains(err.Error(), "Clipboard image exceeds 10 MiB") {
		t.Fatalf("expected stderr diagnostic in error, got %v", err)
	}
	if len(err.Error()) > maxClipboardStderrBytes+256 {
		t.Fatalf("error message was not bounded: len=%d", len(err.Error()))
	}

	// Missing binary preserves exec.ErrNotFound.
	_, err = runClipboardCommand(context.Background(), 64, "affer-nonexistent-clipboard-helper-xyz")
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("expected exec.ErrNotFound, got %v", err)
	}
}

func TestWriteClipboardCommandArgs(t *testing.T) {
	cases := []struct {
		name    string
		goos    string
		wayland bool
		wantCmd string
		wantSTA bool
		wantErr bool
	}{
		{name: "windows", goos: "windows", wantCmd: "powershell.exe", wantSTA: true},
		{name: "darwin", goos: "darwin", wantCmd: "pbcopy"},
		{name: "linux_x11", goos: "linux", wayland: false, wantCmd: "xclip"},
		{name: "linux_wayland", goos: "linux", wayland: true, wantCmd: "wl-copy"},
		{name: "unsupported", goos: "plan9", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, args, err := writeClipboardCommand(tc.goos, tc.wayland)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %s", tc.goos)
				}
				return
			}
			if err != nil || cmd != tc.wantCmd {
				t.Fatalf("writeClipboardCommand(%q, %v) = (%q, %v, %v), want cmd %q", tc.goos, tc.wayland, cmd, args, err, tc.wantCmd)
			}
			if tc.wantSTA {
				hasSTA := false
				for _, a := range args {
					if a == "-STA" {
						hasSTA = true
						break
					}
				}
				if !hasSTA {
					t.Fatalf("expected -STA in Windows powershell args, got %v", args)
				}
			}
		})
	}
}

func TestPasteCollapseThresholdsAndBracketedPaste(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)

	// Small paste is inserted verbatim.
	m.insertPastedText("line1\nline2\nline3")
	if app.Input != "line1\nline2\nline3" || len(m.pastedBlocks) != 0 {
		t.Fatalf("small paste collapsed unexpectedly: %q blocks=%v", app.Input, m.pastedBlocks)
	}
	m.setInput("", 0)

	// 320-line paste via insertPastedText collapses to [Pasted text #1 +320 lines].
	bigLines := strings.Repeat("code line\n", 320) + "last"
	m.insertPastedText(bigLines)
	wantToken1 := "[Pasted text #1 +320 lines]"
	if app.Input != wantToken1 {
		t.Fatalf("multi-line paste token = %q, want %q", app.Input, wantToken1)
	}
	if m.pastedBlocks[wantToken1] != bigLines {
		t.Fatalf("stored paste block mismatch")
	}

	// Single 1500-char line via bracketed paste collapses to [Pasted text #2 +1500 chars].
	longLine := strings.Repeat("a", 1500)
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(longLine), Paste: true})
	m = next.(model)
	wantToken2 := "[Pasted text #2 +1500 chars]"
	if app.Input != wantToken1+wantToken2 {
		t.Fatalf("bracketed paste draft = %q, want %q", app.Input, wantToken1+wantToken2)
	}
	if m.pastedBlocks[wantToken2] != longLine {
		t.Fatalf("stored bracketed paste block mismatch")
	}
}

func TestExpandPastedBlocksNoDoubleExpansion(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)

	// Paste #1 literally contains the token string of Paste #2.
	p1 := "header\n[Pasted text #2 +10 lines]\n" + strings.Repeat("row\n", 9) + "end1"
	p2 := strings.Repeat("second\n", 10) + "end2"

	m.insertPastedText(p1)
	m.setInput(app.Input+" ", len([]rune(app.Input))+1)
	m.insertPastedText(p2)

	expanded := m.expandPastedBlocks(app.Input)
	want := p1 + " " + p2
	if expanded != want {
		t.Fatalf("expanded mismatch (possible double expansion):\ngot:  %q\nwant: %q", expanded, want)
	}
}

func TestPasteChipAtomicBackspaceAndDelete(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)

	big := strings.Repeat("x\n", 320) + "y"
	m.setInput("prefix ", len([]rune("prefix ")))
	m.insertPastedText(big)
	token := "[Pasted text #1 +320 lines]"
	if app.Input != "prefix "+token {
		t.Fatalf("draft = %q", app.Input)
	}

	// Single Backspace right after the chip removes the entire chip atomically.
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	m = next.(model)
	if app.Input != "prefix " || m.cursor != len([]rune("prefix ")) {
		t.Fatalf("atomic backspace failed: input=%q cursor=%d", app.Input, m.cursor)
	}
	if len(m.pastedBlocks) != 0 {
		t.Fatalf("pastedBlocks not cleaned after atomic backspace: %v", m.pastedBlocks)
	}

	// Re-insert and test atomic Delete when cursor is immediately before chip.
	m.insertPastedText(big)
	m.cursor = len([]rune("prefix "))
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyDelete})
	m = next.(model)
	if app.Input != "prefix " {
		t.Fatalf("atomic delete failed: input=%q", app.Input)
	}
}

func TestClipboardPendingFooterIndicator(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)
	m.width = 80
	m.height = 24
	m.clipboardPending = true
	prefix, _ := m.renderFooterPrefix()
	joined := strings.Join(prefix, "\n")
	if !strings.Contains(joined, "Reading clipboard…") {
		t.Fatalf("expected Reading clipboard… in footer prefix, got %q", joined)
	}
}

func TestReadSystemClipboardLinuxFallbacksEmptyAndWSL(t *testing.T) {
	// 1. Wayland wl-paste missing -> xclip missing -> xsel succeeds.
	t.Setenv("WSL_DISTRO_NAME", "")
	t.Setenv("WSL_INTEROP", "")
	var called []string
	got, err := readSystemClipboard(context.Background(), "linux", true, func(_ context.Context, _ int, name string, args ...string) ([]byte, error) {
		called = append(called, name)
		switch name {
		case "wl-paste", "xclip":
			return nil, exec.ErrNotFound
		case "xsel":
			return []byte("from xsel"), nil
		default:
			t.Fatalf("unexpected helper %s", name)
			return nil, nil
		}
	})
	if err != nil || got.Text != "from xsel" {
		t.Fatalf("xsel fallback failed: %+v %v", got, err)
	}
	if !reflect.DeepEqual(called, []string{"wl-paste", "xclip", "xsel"}) {
		t.Fatalf("unexpected fallback order: %v", called)
	}

	// 2. Linux empty clipboard returns (clipboardContent{}, nil) without error.
	got, err = readSystemClipboard(context.Background(), "linux", true, func(_ context.Context, _ int, name string, args ...string) ([]byte, error) {
		return nil, errors.New("wl-paste: exit status 1: Nothing is copied")
	})
	if err != nil || got.Text != "" || len(got.Image) != 0 {
		t.Fatalf("empty clipboard should not error: %+v %v", got, err)
	}

	// 3. WSL falls back to powershell.exe when Linux helpers are missing.
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	called = nil
	got, err = readSystemClipboard(context.Background(), "linux", false, func(_ context.Context, _ int, name string, args ...string) ([]byte, error) {
		called = append(called, name)
		if name == "powershell.exe" {
			return []byte(`{"text":"from wsl"}`), nil
		}
		return nil, exec.ErrNotFound
	})
	if err != nil || got.Text != "from wsl" {
		t.Fatalf("WSL fallback failed: %+v %v (called=%v)", got, err, called)
	}
	if !reflect.DeepEqual(called, []string{"xclip", "xsel", "powershell.exe"}) {
		t.Fatalf("unexpected WSL fallback order: %v", called)
	}
}

func TestReadSystemClipboardMacOSJPEGFallbackAndWindowsFiles(t *testing.T) {
	// 1. macOS JPEG fallback re-encodes to valid PNG.
	var jbuf bytes.Buffer
	if err := jpeg.Encode(&jbuf, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	calls := 0
	got, err := readSystemClipboard(context.Background(), "darwin", false, func(_ context.Context, _ int, name string, args ...string) ([]byte, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("no PNGf")
		}
		if name == "osascript" && len(args) == 2 && strings.Contains(args[1], "«class JPEG»") {
			return []byte("«data JPEG" + hex.EncodeToString(jbuf.Bytes()) + "»\n"), nil
		}
		t.Fatalf("unexpected darwin call %d: %s %v", calls, name, args)
		return nil, nil
	})
	if err != nil || len(got.Image) == 0 {
		t.Fatalf("macOS JPEG fallback failed: %+v %v", got, err)
	}
	if _, err := png.DecodeConfig(bytes.NewReader(got.Image)); err != nil {
		t.Fatalf("re-encoded macOS JPEG is not valid PNG: %v", err)
	}

	// 2. Windows file drop list JSON decoding + applyClipboard attachment.
	got, err = readSystemClipboard(context.Background(), "windows", false, func(_ context.Context, _ int, name string, args ...string) ([]byte, error) {
		return []byte(`{"files":["C:\\Users\\dev\\diagram.png","C:\\Users\\dev\\spec.md"]}`), nil
	})
	if err != nil || len(got.Files) != 2 {
		t.Fatalf("Windows files decode failed: %+v %v", got, err)
	}

	app, _ := newTestApp(t)
	m := newModel(app)
	m.setInput("review", len([]rune("review")))
	m, msg := beginClipboardPaste(t, m, clipboardContent{Files: []string{"docs/spec.md"}}, nil)
	next, _ := m.Update(msg)
	m = next.(model)
	if app.Input != `review @"docs/spec.md" ` || !m.slashDismissed {
		t.Fatalf("file drop paste failed: input=%q slashDismissed=%v", app.Input, m.slashDismissed)
	}
}
