package tui

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/affer-dev/affer/internal/eventbus"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/tools"
	tea "github.com/charmbracelet/bubbletea"
)

func promptHistory(app *App) []string {
	if app == nil {
		return nil
	}
	var history []string
	if !app.ephemeral && app.dataDir != "" {
		if data, err := os.ReadFile(filepath.Join(app.dataDir, "prompt-history.json")); err == nil && len(data) <= 2*1024*1024 {
			_ = json.Unmarshal(data, &history)
		}
	}
	if app.VM != nil {
		for _, message := range app.VM.Messages {
			if message.Role == schema.RoleUser && message.Text != "" && (len(history) == 0 || history[len(history)-1] != message.Text) {
				history = append(history, message.Text)
			}
		}
	}
	if len(history) > 500 {
		history = history[len(history)-500:]
	}
	return history
}

func (m *model) addHistory(text string) {
	if text == "" {
		return
	}
	if len(m.history) == 0 || m.history[len(m.history)-1] != text {
		m.history = append(m.history, text)
	}
	if len(m.history) > 500 {
		m.history = m.history[len(m.history)-500:]
	}
	if m.app.ephemeral || m.app.dataDir == "" {
		return
	}
	if data, err := json.Marshal(m.history); err == nil && len(data) <= 2*1024*1024 {
		_ = os.MkdirAll(m.app.dataDir, 0o700)
		if f, err := os.CreateTemp(m.app.dataDir, ".prompt-history-*"); err == nil {
			name := f.Name()
			defer os.Remove(name)
			_, writeErr := f.Write(data)
			closeErr := f.Close()
			if writeErr == nil && closeErr == nil {
				_ = os.Rename(name, filepath.Join(m.app.dataDir, "prompt-history.json"))
			}
		}
	}
}

func (m model) handleHistorySearchKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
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
		m.historyMatch--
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
	for m.historyMatch >= 0 && !strings.Contains(strings.ToLower(m.history[m.historyMatch]), strings.ToLower(m.historyQuery)) {
		m.historyMatch--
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
