package tui

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/tools"
	tea "github.com/charmbracelet/bubbletea"
)

const maxClipboardBytes = 10 * 1024 * 1024

type clipboardContent struct {
	Image []byte `json:"image,omitempty"`
	Text  string `json:"text,omitempty"`
}

type clipboardMsg struct {
	content   clipboardContent
	sessionID string
	draft     string
	revision  uint64
	err       error
}

func (m *model) pasteClipboard() tea.Cmd {
	if m.clipboardPending {
		return nil
	}
	m.clipboardPending = true
	read := m.readClipboard
	if read == nil {
		read = readClipboard
	}
	sid, draft, revision := m.app.SessionID(), m.app.Input, m.inputRevision
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		content, err := read(ctx)
		return clipboardMsg{content: content, sessionID: sid, draft: draft, revision: revision, err: err}
	}
}

func (m model) applyClipboard(msg clipboardMsg) (tea.Model, tea.Cmd) {
	m.clipboardPending = false
	if msg.err != nil {
		m.app.Print("clipboard paste failed: " + msg.err.Error())
		return m, nil
	}
	// A slow clipboard helper must not insert into a different prompt or dialog.
	if msg.sessionID != m.app.SessionID() || msg.draft != m.app.Input || msg.revision != m.inputRevision || m.modal != modalNone || m.req != nil || m.historySearch {
		m.app.Print("draft changed while reading clipboard; paste again")
		return m, nil
	}
	text := msg.content.Text
	if len(msg.content.Image) > 0 {
		if ParseInput(m.app.Input).Kind == InputShell {
			m.app.Print("clipboard images cannot be attached to shell commands")
			return m, nil
		}
		// Validate insertion before writing the image, so a rejected paste does
		// not create or delete any attachment object. The placeholder is replaced
		// with the real path after validation succeeds.
		placeholder := "affer-clipboard-preview.png"
		text = "@\"" + placeholder + "\" "
		runes := []rune(m.app.Input)
		cursor := min(max(0, m.cursor), len(runes))
		if cursor > 0 && !unicode.IsSpace(runes[cursor-1]) {
			text = " " + text
		}
		candidate := string(runes[:cursor]) + text + string(runes[cursor:])
		found := false
		for _, attached := range tools.AttachmentPaths(candidate) {
			if attached == placeholder {
				found = true
				break
			}
		}
		if !found {
			m.app.Print("clipboard images cannot be attached inside fenced code")
			return m, nil
		}
		path, err := saveClipboardImage(m.app.dataDir, msg.content.Image, m.app.ephemeral)
		if err != nil {
			m.app.Print("clipboard paste failed: " + err.Error())
			return m, nil
		}
		text = strings.Replace(text, placeholder, filepath.ToSlash(path), 1)
		m.app.mu.Lock()
		if m.app.ephemeral {
			if m.app.clipboardEphemeral == nil {
				m.app.clipboardEphemeral = make(map[string][]string)
			}
			sid := m.app.sessionID
			m.app.clipboardEphemeral[sid] = append(m.app.clipboardEphemeral[sid], path)
		}
		m.app.mu.Unlock()
	} else {
		if len(text) > maxClipboardBytes {
			m.app.Print("clipboard paste failed: clipboard text exceeds 10 MiB")
			return m, nil
		}
		text = sanitizedKeyText(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(text), Paste: true}, true)
	}
	if text == "" {
		return m, nil
	}
	runes := []rune(m.app.Input)
	cursor := min(max(0, m.cursor), len(runes))
	m.setInput(string(runes[:cursor])+text+string(runes[cursor:]), cursor+len([]rune(text)))
	m.histIdx = -1
	// A completed @path is ready to send, rather than an autocomplete choice.
	m.slashDismissed = len(msg.content.Image) > 0
	return m, nil
}

func saveClipboardImage(dataDir string, data []byte, ephemeral bool) (string, error) {
	if len(data) > maxClipboardBytes {
		return "", fmt.Errorf("clipboard image exceeds 10 MiB")
	}
	if _, err := png.DecodeConfig(bytes.NewReader(data)); err != nil {
		return "", fmt.Errorf("clipboard did not contain a valid PNG image: %w", err)
	}
	if dataDir == "" {
		dataDir = paths.DataDir()
	}
	dir, err := filepath.Abs(filepath.Join(dataDir, "attachments"))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if ephemeral {
		// Ephemeral copies are session-owned so deleting them cannot remove a
		// durable session's identical content-addressed blob.
		return tools.StoreAttachmentCopy(data, "image/png", dir)
	}
	// Keep the content-addressed file across runs: persisted conversation
	// attachments reference it, while identical durable pastes converge safely.
	return tools.StoreAttachmentBlob(data, "image/png", dir)
}

type clipboardRunner func(context.Context, int, string, ...string) ([]byte, error)

func readClipboard(ctx context.Context) (clipboardContent, error) {
	return readSystemClipboard(ctx, runtime.GOOS, os.Getenv("WAYLAND_DISPLAY") != "", runClipboardCommand)
}

// Helpers use argument arrays, never a shell or interpolated clipboard text.
func readSystemClipboard(ctx context.Context, goos string, wayland bool, run clipboardRunner) (clipboardContent, error) {
	switch goos {
	case "windows":
		out, err := run(ctx, 2*maxClipboardBytes+1024, "powershell.exe", "-NoProfile", "-NonInteractive", "-STA", "-Command", windowsClipboardScript)
		if err != nil {
			return clipboardContent{}, err
		}
		var content clipboardContent
		if err := json.Unmarshal(bytes.TrimPrefix(out, []byte{0xef, 0xbb, 0xbf}), &content); err != nil {
			return clipboardContent{}, fmt.Errorf("could not decode clipboard response")
		}
		return content, nil
	case "darwin":
		out, err := run(ctx, 2*maxClipboardBytes+64, "osascript", "-e", "the clipboard as «class PNGf»")
		if err == nil {
			value := strings.TrimSpace(string(out))
			if strings.HasPrefix(value, "«data PNGf") && strings.HasSuffix(value, "»") {
				data, err := hex.DecodeString(strings.TrimSuffix(strings.TrimPrefix(value, "«data PNGf"), "»"))
				if err != nil {
					return clipboardContent{}, fmt.Errorf("could not decode clipboard image")
				}
				return clipboardContent{Image: data}, nil
			}
		}
		if ctx.Err() != nil {
			return clipboardContent{}, ctx.Err()
		}
		if errors.Is(err, errClipboardTooLarge) {
			return clipboardContent{}, err
		}
		out, err = run(ctx, maxClipboardBytes, "pbpaste")
		return clipboardContent{Text: string(out)}, err
	case "linux":
		name, imageArgs, textArgs := "xclip", []string{"-selection", "clipboard", "-out", "-target", "image/png"}, []string{"-selection", "clipboard", "-out", "-target", "UTF8_STRING"}
		if wayland {
			name, imageArgs, textArgs = "wl-paste", []string{"--no-newline", "--type", "image/png"}, []string{"--no-newline", "--type", "text"}
		}
		out, err := run(ctx, maxClipboardBytes, name, imageArgs...)
		if err == nil && len(out) > 0 {
			return clipboardContent{Image: out}, nil
		}
		if errors.Is(err, exec.ErrNotFound) {
			return clipboardContent{}, fmt.Errorf("install %s to paste from the clipboard", name)
		}
		if ctx.Err() != nil {
			return clipboardContent{}, ctx.Err()
		}
		if errors.Is(err, errClipboardTooLarge) {
			return clipboardContent{}, err
		}
		out, err = run(ctx, maxClipboardBytes, name, textArgs...)
		return clipboardContent{Text: string(out)}, err
	default:
		return clipboardContent{}, fmt.Errorf("clipboard paste is not supported on %s; attach files with @path or Ctrl+F", goos)
	}
}

const windowsClipboardScript = `
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false)
Add-Type -AssemblyName System.Windows.Forms
if ([System.Windows.Forms.Clipboard]::ContainsImage()) {
    $image = [System.Windows.Forms.Clipboard]::GetImage()
    $stream = New-Object System.IO.MemoryStream
    try {
        $image.Save($stream, [System.Drawing.Imaging.ImageFormat]::Png)
        if ($stream.Length -gt 10485760) { throw 'Clipboard image exceeds 10 MiB' }
        @{image = [Convert]::ToBase64String($stream.ToArray())} | ConvertTo-Json -Compress
    } finally { $stream.Dispose(); $image.Dispose() }
} elseif ([System.Windows.Forms.Clipboard]::ContainsText()) {
    @{text = [System.Windows.Forms.Clipboard]::GetText()} | ConvertTo-Json -Compress
} else { '{}' }
`

var errClipboardTooLarge = errors.New("clipboard content exceeds 10 MiB")

// writeClipboard puts text on the system clipboard using native helpers.
// Clipboard text is piped over stdin — never interpolated into a shell.
// Declared as a var so tests can stub the OS helper.
var writeClipboard = func(text string) error {
	if len(text) > maxClipboardBytes {
		return fmt.Errorf("clipboard text exceeds 10 MiB")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return writeSystemClipboard(ctx, runtime.GOOS, text)
}

const maxClipboardStderrBytes = 4 * 1024

func writeClipboardCommand(goos string, wayland bool) (string, []string, error) {
	switch goos {
	case "windows":
		return "powershell.exe", []string{"-NoProfile", "-NonInteractive", "-STA", "-Command",
			"[Console]::InputEncoding=[System.Text.UTF8Encoding]::new($false); Set-Clipboard -Value ([Console]::In.ReadToEnd())"}, nil
	case "darwin":
		return "pbcopy", nil, nil
	case "linux":
		if wayland {
			return "wl-copy", nil, nil
		}
		return "xclip", []string{"-selection", "clipboard"}, nil
	default:
		return "", nil, fmt.Errorf("clipboard copy is not supported on %s", goos)
	}
}

func writeSystemClipboard(ctx context.Context, goos, text string) error {
	name, args, err := writeClipboardCommand(goos, os.Getenv("WAYLAND_DISPLAY") != "")
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(text)
	stderr := &cappedStderrBuffer{limit: maxClipboardStderrBytes}
	cmd.Stderr = stderr
	cmd.WaitDelay = 250 * time.Millisecond
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("install %s to copy to the clipboard", name)
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			return fmt.Errorf("%s: %w", name, err)
		}
		return fmt.Errorf("%s: %w: %s", name, err, detail)
	}
	return nil
}

type cappedStderrBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (b *cappedStderrBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return len(p), nil
	}
	if rem := b.limit - b.buffer.Len(); rem > 0 {
		if len(p) <= rem {
			_, _ = b.buffer.Write(p)
		} else {
			_, _ = b.buffer.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (b *cappedStderrBuffer) String() string {
	return b.buffer.String()
}

type clipboardBuffer struct {
	buffer     bytes.Buffer
	limit      int
	overflowed bool
}

func (b *clipboardBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buffer.Len() {
		b.overflowed = true
		return 0, errClipboardTooLarge
	}
	return b.buffer.Write(p)
}

func runClipboardCommand(ctx context.Context, limit int, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out := &clipboardBuffer{limit: limit}
	stderr := &cappedStderrBuffer{limit: maxClipboardStderrBytes}
	cmd.Stdout = out
	cmd.Stderr = stderr
	cmd.WaitDelay = 250 * time.Millisecond
	if err := cmd.Run(); err != nil {
		if out.overflowed {
			return nil, errClipboardTooLarge
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return nil, fmt.Errorf("%s: %w: %s", name, err, detail)
	}
	return out.buffer.Bytes(), nil
}
