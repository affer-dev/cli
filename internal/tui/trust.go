package tui

import (
	"fmt"
	"os"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// trustChoice is the result of the pre-TUI folder trust prompt.
type trustChoice int

const (
	trustYes trustChoice = iota
	trustNo
)

// trustPromptModel is the first-run "do you trust this folder?" screen.
// It runs before the TUI program so a brand-new workspace is never read or
// executed before the user approves it.
type trustPromptModel struct {
	root     string
	choice   trustChoice
	done     bool
	approved bool
}

func newTrustPromptModel(root string) trustPromptModel {
	return trustPromptModel{root: root}
}

func (m trustPromptModel) Init() tea.Cmd { return nil }

func (m trustPromptModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "up", "k":
		m.choice = trustYes
	case "down", "j":
		m.choice = trustNo
	case "1":
		m.choice = trustYes
	case "2":
		m.choice = trustNo
	case "enter":
		m.done = true
		m.approved = m.choice == trustYes
		return m, tea.Quit
	case "esc", "ctrl+c", "q":
		m.done = true
		m.approved = false
		return m, tea.Quit
	}
	return m, nil
}

func (m trustPromptModel) View() string {
	noColor := os.Getenv("NO_COLOR") != ""
	accent := lipgloss.Color("99")
	titleStyle := lipgloss.NewStyle().Bold(true)
	pathStyle := lipgloss.NewStyle().Bold(true)
	selectedStyle := lipgloss.NewStyle().Bold(true)
	dimStyle := lipgloss.NewStyle().Faint(true)
	boxStyle := lipgloss.NewStyle().Border(SharpBorder()).Padding(1, 2)
	if !noColor {
		titleStyle = titleStyle.Foreground(accent)
		selectedStyle = selectedStyle.Foreground(accent)
		boxStyle = boxStyle.BorderForeground(accent)
	}

	body := "affer may read files in this folder. Reading untrusted files can " +
		"expose secrets or make the agent behave in unexpected ways.\n\n" +
		"With your permission, affer can also run hooks, MCP servers, LSPs, and " +
		"shell commands configured by this folder. Credential-shaped environment " +
		"variables are filtered from child processes, but variables explicitly " +
		"configured in this folder are passed through. Executing untrusted code is unsafe."

	yes := "  1. Yes, proceed"
	no := "  2. No, exit"
	if m.choice == trustYes {
		yes = selectedStyle.Render("❯ 1. Yes, proceed")
	} else {
		no = selectedStyle.Render("❯ 2. No, exit")
	}

	content := strings.Join([]string{
		titleStyle.Render("Do you trust the files in this folder?"),
		"",
		pathStyle.Render(m.root),
		"",
		strings.Join(wrapPlainText(body, 62), "\n"),
		"",
		dimStyle.Render("https://github.com/affer-dev/affer-cli"),
		"",
		yes,
		no,
		"",
		dimStyle.Render("Enter to confirm · Esc to exit"),
	}, "\n")
	return "\n" + boxStyle.Render(content) + "\n\n"
}

// ConfirmFolderTrust shows the first-run trust prompt for root. It returns
// true only when the user explicitly chooses "Yes, proceed".
func ConfirmFolderTrust(root string) (bool, error) {
	return runTrustPrompt(root)
}

func runTrustPrompt(root string, opts ...tea.ProgramOption) (bool, error) {
	p := tea.NewProgram(newTrustPromptModel(root), opts...)
	res, err := p.Run()
	if err != nil {
		return false, fmt.Errorf("trust prompt: %w", err)
	}
	m, ok := res.(trustPromptModel)
	if !ok {
		return false, fmt.Errorf("trust prompt: unexpected state")
	}
	return m.done && m.approved, nil
}
