package tui

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/affer-dev/affer/internal/eventbus"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/tools"
	tea "github.com/charmbracelet/bubbletea"
)

const (
	maxPromptHistoryBytes   = 2 * 1024 * 1024
	maxPromptHistoryEntries = 500
)

func promptHistory(app *App) []string {
	if app == nil {
		return nil
	}
	var history []string
	if !app.ephemeral && app.dataDir != "" {
		if f, err := os.Open(filepath.Join(app.dataDir, "prompt-history.json")); err == nil {
			data, readErr := io.ReadAll(io.LimitReader(f, maxPromptHistoryBytes+1))
			_ = f.Close()
			if readErr == nil && len(data) <= maxPromptHistoryBytes {
				_ = json.Unmarshal(data, &history)
			}
		}
	}
	if app.VM != nil {
		for _, message := range app.VM.Messages {
			if message.Role == schema.RoleUser && message.Text != "" && (len(history) == 0 || history[len(history)-1] != message.Text) {
				history = append(history, message.Text)
			}
		}
	}
	if len(history) > maxPromptHistoryEntries {
		history = history[len(history)-maxPromptHistoryEntries:]
	}
	return history
}

func (m *model) addHistory(text string) {
	if text == "" {
		return
	}
	if len(text) > maxPromptHistoryBytes {
		return
	}
	prev := m.history
	if len(m.history) == 0 || m.history[len(m.history)-1] != text {
		m.history = append(m.history, text)
	}
	if len(m.history) > maxPromptHistoryEntries {
		m.history = m.history[len(m.history)-maxPromptHistoryEntries:]
	}
	if m.app == nil || m.app.ephemeral || m.app.dataDir == "" {
		return
	}
	data, err := json.Marshal(m.history)
	if err != nil {
		return
	}
	for len(m.history) > 1 && len(data) > maxPromptHistoryBytes {
		m.history = m.history[1:]
		data, err = json.Marshal(m.history)
		if err != nil {
			return
		}
	}
	if len(data) > maxPromptHistoryBytes {
		m.history = prev
		return
	}
	_ = writeHistoryFileAtomic(m.app.dataDir, data)
}

func writeHistoryFileAtomic(dir string, data []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".prompt-history-*")
	if err != nil {
		return err
	}
	name := f.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(name)
		}
	}()
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return err
		}
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	dst := filepath.Join(dir, "prompt-history.json")
	if err := os.Rename(name, dst); err != nil {
		if runtime.GOOS == "windows" {
			bak := dst + ".bak"
			_ = os.Remove(bak)
			if rerr := os.Rename(dst, bak); rerr == nil {
				if rerr2 := os.Rename(name, dst); rerr2 == nil {
					keepTmp = true
					_ = os.Remove(bak)
					return nil
				}
				_ = os.Rename(bak, dst)
			}
		}
		return err
	}
	keepTmp = true
	return nil
}

func (m model) handleHistorySearchKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	isCycle := false
	switch msg.String() {
	case "esc", "ctrl+c":
		m.historySearch = false
		return m, nil
	case "enter":
		if m.historyMatch >= 0 && m.historyMatch < len(m.history) {
			text := m.history[m.historyMatch]
			m.setInput(text, len([]rune(text)))
		}
		m.historySearch = false
		return m, nil
	case "ctrl+r":
		isCycle = true
		if len(m.history) == 0 {
			m.historyMatch = -1
		} else if m.historyMatch <= 0 {
			m.historyMatch = len(m.history) - 1
		} else {
			m.historyMatch--
		}
	case "backspace":
		runes := []rune(m.historyQuery)
		if len(runes) > 0 {
			m.historyQuery = string(runes[:len(runes)-1])
		}
		m.historyMatch = len(m.history) - 1
	default:
		if text := sanitizedKeyText(msg, false); text != "" {
			m.historyQuery += text
			m.historyMatch = len(m.history) - 1
		}
	}
	if len(m.history) == 0 {
		m.historyMatch = -1
		return m, nil
	}
	if m.historyMatch >= len(m.history) {
		m.historyMatch = len(m.history) - 1
	}
	query := strings.ToLower(m.historyQuery)
	for m.historyMatch >= 0 && !strings.Contains(strings.ToLower(m.history[m.historyMatch]), query) {
		m.historyMatch--
	}
	if isCycle && m.historyMatch < 0 {
		m.historyMatch = len(m.history) - 1
		for m.historyMatch >= 0 && !strings.Contains(strings.ToLower(m.history[m.historyMatch]), query) {
			m.historyMatch--
		}
	}
	return m, nil
}

type customExpandedMsg struct {
	text, sessionID string
	found           bool
	err             error
}

type shellDoneMsg struct {
	command string
	result  tools.Result
}

func (m *model) startShell(command string) tea.Cmd {
	if strings.TrimSpace(command) == "" || m.app.IsRunning() {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.app.mu.Lock()
	m.app.expanding = true
	m.app.cancel = cancel
	m.app.runCtx = ctx
	m.app.mu.Unlock()
	m.customBusy = true
	return func() tea.Msg {
		defer cancel()
		call := permissions.ToolCall{Tool: "bash", Args: map[string]any{"command": command}}
		if engine := m.app.permEngine; engine != nil {
			var decision permissions.Decision
			if m.app.headless {
				decision = engine.EvaluateNonInteractive(call, command)
			} else {
				decision = engine.Evaluate(call, command)
			}
			if decision.Tier < permissions.TierAllowOnce {
				return shellDoneMsg{command, tools.Result{IsErr: true, Output: "command declined"}}
			}
		}
		args, _ := json.Marshal(call.Args)
		toolCtx := &tools.Context{Root: m.app.Root, ExecutionContext: ctx, SessionID: m.app.SessionID(), Stderr: io.Discard}
		if m.app.Cfg != nil {
			toolCtx.Banned = m.app.Cfg.Bash.Banned
			toolCtx.SandboxMode = m.app.Cfg.Sandbox.Mode
			toolCtx.SandboxAllowNet = m.app.Cfg.Sandbox.AllowNetwork
			toolCtx.SandboxExtraDirs = append([]string(nil), m.app.Cfg.Sandbox.ExtraWritable...)
		}
		if m.app.bus != nil {
			bus := m.app.bus
			toolCtx.OnSandboxEvent = func(level, source, msg string) {
				bus.Publish(eventbus.Event{Level: level, Source: source, Message: msg})
			}
		}
		return shellDoneMsg{command, tools.NewRegistry().Run(toolCtx, "bash", string(args))}
	}
}
