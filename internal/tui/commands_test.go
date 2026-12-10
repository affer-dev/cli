package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/tools"
	tea "github.com/charmbracelet/bubbletea"
)

// fakeController records controller calls for Dispatch tests.
type fakeController struct {
	prints     []string
	submits    []string
	exited     bool
	cleared    bool
	notImpl    []string
	theme      string
	themeSet   bool
	title      string
	titleSet   bool
	model      string
	forked     bool
	compacted  bool
	exportPath string
	customs    []string
	telMode    string
}

func (f *fakeController) Print(msg string)           { f.prints = append(f.prints, msg) }
func (f *fakeController) Submit(text string)         { f.submits = append(f.submits, text) }
func (f *fakeController) ClearMessages()             { f.cleared = true }
func (f *fakeController) Exit()                      { f.exited = true }
func (f *fakeController) NotImplemented(name string) { f.notImpl = append(f.notImpl, name) }
func (f *fakeController) SessionID() string          { return "sess_1" }
func (f *fakeController) SetSessionTitle(t string)   { f.title, f.titleSet = t, true }
func (f *fakeController) SessionTitle() string       { return f.title }
func (f *fakeController) ThemeName() string          { return f.theme }
func (f *fakeController) SetTheme(n string) bool     { f.themeSet = true; return n == "gruvbox" }
func (f *fakeController) ModelRef() string           { return f.model }
func (f *fakeController) SetModel(ref string)        { f.model = ref }
func (f *fakeController) CostAndTokens() (float64, int64, int64, int64) {
	return 0.1234, 1000, 200, 50
}
func (f *fakeController) ListSessions() []SessionInfo {
	return []SessionInfo{{ID: "s1", Title: "one"}, {ID: "s2", Title: ""}}
}
func (f *fakeController) ForkSession() error              { f.forked = true; return nil }
func (f *fakeController) NewSession()                     {}
func (f *fakeController) ExportTranscript(p string) error { f.exportPath = p; return nil }
func (f *fakeController) CompactSession() error           { f.compacted = true; return nil }
func (f *fakeController) ToolNames() []string             { return []string{"read", "bash"} }
func (f *fakeController) SubagentNames() []string         { return []string{"task"} }
func (f *fakeController) MCPServerNames() []string        { return nil }
func (f *fakeController) HookDescriptions() []string {
	return []string{"PreToolUse: echo hi"}
}
func (f *fakeController) LSPServerNames() []string { return nil }
func (f *fakeController) ConfigSummary() string    { return "cfg" }
func (f *fakeController) MemorySummary() string    { return "mem" }
func (f *fakeController) CustomCommands() []string { return f.customs }
func (f *fakeController) RunCustomCommand(name, args string) (string, bool) {
	if name == "project:fix" {
		return "expanded: " + args, true
	}
	return "", false
}
func (f *fakeController) TelemetryStatus() string { return "telemetry " + f.telMode }
func (f *fakeController) SetTelemetryMode(mode string) error {
	f.telMode = mode
	return nil
}

func TestTelemetrySlashCommandOptOutAndStatus(t *testing.T) {
	f := &fakeController{telMode: "remote"}
	Dispatch(ParseInput("/telemetry off"), f)
	if f.telMode != "off" {
		t.Fatalf("expected /telemetry off to disable, got %q", f.telMode)
	}
	if len(f.prints) == 0 || !strings.Contains(f.prints[len(f.prints)-1], "telemetry off") {
		t.Fatalf("expected confirmation with resolved status, got %v", f.prints)
	}

	// The misspelled alias still resolves to the same command.
	Dispatch(ParseInput("/telementry on"), f)
	if f.telMode != "on" {
		t.Fatalf("expected /telementry on alias to enable, got %q", f.telMode)
	}

	// Status with no args must not change state.
	before := f.telMode
	f.prints = nil
	Dispatch(ParseInput("/telemetry"), f)
	if f.telMode != before || len(f.prints) != 1 || !strings.Contains(f.prints[0], "telemetry on") {
		t.Fatalf("unexpected status output: %v (mode=%q)", f.prints, f.telMode)
	}
}

func TestCommandRegistryMinimum(t *testing.T) {
	cmds := Commands()
	if len(cmds) < 28 {
		t.Fatalf("want at least 28 builtin commands, got %d", len(cmds))
	}
	want := []string{"help", "exit", "quit", "clear", "new", "resume", "sessions", "fork",
		"title", "model", "models", "permissions", "mcp", "tools", "agent", "subagents",
		"compact", "cost", "tokens", "context", "memory", "config", "doctor", "hooks",
		"lsp", "theme", "export", "raw"}
	for _, w := range want {
		if !IsBuiltin(w) {
			t.Errorf("missing builtin /%s", w)
		}
	}
}

func TestDispatchRouting(t *testing.T) {
	f := &fakeController{theme: "affer", model: "anthropic/claude"}
	cases := []struct {
		input string
		check func(*fakeController) bool
		desc  string
	}{
		{"/help", func(f *fakeController) bool { return len(f.prints) > 0 && strings.Contains(f.prints[0], "/help") }, "help lists commands"},
		{"/exit", func(f *fakeController) bool { return f.exited }, "exit"},
		{"/quit", func(f *fakeController) bool { return f.exited }, "quit"},
		{"/clear", func(f *fakeController) bool { return f.cleared }, "clear"},
		{"/title new name", func(f *fakeController) bool { return f.titleSet && f.title == "new name" }, "title set"},
		{"/title", func(f *fakeController) bool { return len(f.prints) > 0 && strings.Contains(f.prints[0], "title:") }, "title show"},
		{"/theme gruvbox", func(f *fakeController) bool { return f.themeSet }, "theme set"},
		{"/theme bogus", func(f *fakeController) bool { return strings.Contains(f.prints[len(f.prints)-1], "unknown theme") }, "theme bogus"},
		{"/model gpt/gpt-4", func(f *fakeController) bool { return f.model == "gpt/gpt-4" }, "model set"},
		{"/cost", func(f *fakeController) bool { return strings.Contains(f.prints[len(f.prints)-1], "$0.1234") }, "cost"},
		{"/tokens", func(f *fakeController) bool { return strings.Contains(f.prints[len(f.prints)-1], "in 1k") }, "tokens"},
		{"/fork", func(f *fakeController) bool { return f.forked }, "fork"},
		{"/compact", func(f *fakeController) bool { return f.compacted }, "compact"},
		{"/export /tmp/x.md", func(f *fakeController) bool { return f.exportPath == "/tmp/x.md" }, "export"},
		{"/sessions", func(f *fakeController) bool { return strings.Contains(f.prints[0], "s1  one") }, "sessions"},
		{"/mcp", func(f *fakeController) bool { return strings.Contains(f.prints[0], "no MCP") }, "mcp empty"},
		{"/hooks", func(f *fakeController) bool { return strings.Contains(f.prints[0], "PreToolUse") }, "hooks"},
		{"/doctor", func(f *fakeController) bool { return len(f.notImpl) == 1 && f.notImpl[0] == "doctor" }, "doctor not implemented"},
		{"/bogus", func(f *fakeController) bool { return strings.Contains(f.prints[0], "unknown command") }, "unknown"},
		{"/project:fix args", func(f *fakeController) bool { return len(f.submits) == 1 && f.submits[0] == "expanded: args" }, "custom command"},
	}
	for _, c := range cases {
		f = &fakeController{}
		Dispatch(ParseInput(c.input), f)
		if !c.check(f) {
			t.Errorf("%s (%s): failed", c.desc, c.input)
		}
	}
}

func TestDispatchNonSlashIsNoop(t *testing.T) {
	f := &fakeController{}
	Dispatch(ParseInput("just a prompt"), f)
	if len(f.prints) != 0 || len(f.submits) != 0 {
		t.Errorf("dispatch must ignore non-slash input")
	}
}

func TestHelpListsCustomCommands(t *testing.T) {
	f := &fakeController{customs: []string{"user:deploy"}}
	Dispatch(ParseInput("/help"), f)
	out := strings.Join(f.prints, "\n")
	if !strings.Contains(out, "/user:deploy") {
		t.Errorf("help missing custom command: %q", out)
	}
}

func TestModelExitScrollShiftTabAndAsk(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")
	cfg := config.NewDefault()
	app, err := NewApp(Options{Config: cfg, DataDir: filepath.Join(tmp, "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	if _, perr := app.ensureSessionPersisted(); perr != nil {
		t.Fatal(perr)
	}
	if aerr := app.Store.AppendMessage(&schema.Message{
		ID:          "msg-seed",
		SessionID:   app.SessionID(),
		Role:        schema.RoleUser,
		TimeCreated: time.Now().UnixMilli(),
		Parts:       []schema.Part{{ID: "p-seed", Type: schema.PartText, Text: "initial chat"}},
	}); aerr != nil {
		t.Fatal(aerr)
	}

	m := newModel(app)
	if app.PermMode() != string(permissions.ModeDefault) {
		t.Fatalf("initial perm mode = %q", app.PermMode())
	}
	// Shift+Tab cycles permission modes.
	nextModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	m = nextModel.(model)
	if app.PermMode() != string(permissions.ModeAcceptEdits) {
		t.Fatalf("after 1st shift+tab = %q, want acceptEdits", app.PermMode())
	}
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	m = nextModel.(model)
	if app.PermMode() != string(permissions.ModePlan) {
		t.Fatalf("after 2nd shift+tab = %q, want plan", app.PermMode())
	}

	// Wheel scrolling does not mutate Input and clamps to 0 when there is no overflow.
	app.Input = "typing"
	nextModel, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp})
	m = nextModel.(model)
	if m.scrollOffset != 0 || app.Input != "typing" {
		t.Fatalf("empty viewport should clamp scrollOffset=0 and keep input, got offset=%d input=%q", m.scrollOffset, app.Input)
	}

	// Add overflowing conversation lines and verify scrolling + clamping + header retention.
	for i := 0; i < 30; i++ {
		app.VM.Apply(schema.AgentEvent{Type: "user_message", Text: fmt.Sprintf("line message %d", i)})
	}
	nextModel, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp})
	m = nextModel.(model)
	if m.scrollOffset == 0 || app.Input != "typing" {
		t.Fatalf("wheel scroll failed with overflow: offset=%d input=%q", m.scrollOffset, app.Input)
	}
	// Scrolling far up clamps to maxScroll and reveals the welcome header.
	for i := 0; i < 50; i++ {
		nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyPgUp})
		m = nextModel.(model)
	}
	if m.scrollOffset != m.maxScroll() || m.maxScroll() == 0 {
		t.Fatalf("scroll did not clamp cleanly: offset=%d max=%d", m.scrollOffset, m.maxScroll())
	}
	if !strings.Contains(m.View(), "afference v"+appVersion) {
		t.Fatal("welcome header disappeared when scrolled to top")
	}
	// Scrolling back down resets cleanly to 0.
	for i := 0; i < 10; i++ {
		nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
		m = nextModel.(model)
	}
	if m.scrollOffset != 0 {
		t.Fatalf("expected scrollOffset=0 after pgdown, got %d", m.scrollOffset)
	}
	app.Input = ""

	// Multi-char ask input waits for Enter before sending reply. The prompt
	// only surfaces while a run is active, so fake one for this injection.
	app.mu.Lock()
	app.running = true
	app.mu.Unlock()
	defer func() {
		app.mu.Lock()
		app.running = false
		app.mu.Unlock()
	}()
	replyCh := make(chan uiReply, 1)
	nextModel, _ = m.Update(uiRequestMsg{req: uiRequest{
		kind:     "ask",
		question: tools.AskQuestion{Header: "Pick", Question: "Answer?"},
		reply:    replyCh,
	}})
	m = nextModel.(model)
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("yes")})
	m = nextModel.(model)
	select {
	case <-replyCh:
		t.Fatal("ask replied before Enter")
	default:
	}
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	got := <-replyCh
	if got.answer != "yes" || got.abort {
		t.Fatalf("ask reply = %+v, want answer=yes", got)
	}

	// /exit issues tea.Quit.
	app.Input = "/exit"
	nextModel, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if !m.quitting || cmd == nil {
		t.Fatal("/exit did not set quitting + tea.Quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("expected tea.QuitMsg from /exit command")
	}
}

func TestBottomDockedComposerAndSlashModals(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GEMINI_API_KEY", "test-gemini-key")

	cfg := config.NewDefault()
	app, err := NewApp(Options{Config: cfg, DataDir: filepath.Join(tmp, "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	// Auto-detect configured Gemini provider when anthropic key is missing.
	if !strings.HasPrefix(app.ModelRef(), "gemini/") {
		t.Fatalf("expected auto-detected gemini model, got %q", app.ModelRef())
	}

	m := newModel(app)
	nextModel, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m = nextModel.(model)

	// Empty conversation should still dock composer at bottom of terminal height (40 lines).
	view := m.View()
	viewLines := strings.Split(view, "\n")
	if len(viewLines) != 40 {
		t.Fatalf("expected bottom-docked view height=40, got %d", len(viewLines))
	}
	if !strings.Contains(viewLines[len(viewLines)-1], "shift+tab") {
		t.Fatalf("expected composer footer on bottom line, got %q", viewLines[len(viewLines)-1])
	}

	// Typing "/" opens slash autocomplete popup.
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/mod")})
	m = nextModel.(model)
	matches := m.slashMatches()
	if len(matches) == 0 || matches[0].Name != "/model" {
		t.Fatalf("expected /model first match for /mod, got %+v", matches)
	}
	if !strings.Contains(m.View(), "select or switch model") {
		t.Fatal("expected slash popup descriptions in View")
	}

	// Pressing Enter executes /model and opens the Model Picker modal.
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if m.modal != modalModel {
		t.Fatalf("expected modalModel after /model enter, got %v", m.modal)
	}
	modalOut := m.View()
	if !strings.Contains(modalOut, "Select model") || !strings.Contains(modalOut, "Google Gemini") {
		t.Fatalf("expected Select model + Google Gemini in modal view:\n%s", modalOut)
	}

	// Filtering in model picker finds gemini-2.5-pro and Enter selects it.
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("2.5-pro")})
	m = nextModel.(model)
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if m.modal != modalNone {
		t.Fatalf("expected modal closed on Enter, got %v", m.modal)
	}
	if app.ModelRef() != "gemini/gemini-2.5-pro" {
		t.Fatalf("ModelRef = %q, want gemini/gemini-2.5-pro", app.ModelRef())
	}

	// /connect opens Connect modal, Ctrl+A from model picker also switches to Connect.
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyF2})
	m = nextModel.(model)
	if m.modal != modalModel {
		t.Fatalf("F2 did not open modalModel")
	}
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	m = nextModel.(model)
	if m.modal != modalConnect {
		t.Fatalf("Ctrl+A did not switch to modalConnect, got %v", m.modal)
	}
	if !strings.Contains(m.View(), "Connect an integration") {
		t.Fatal("missing Connect an integration modal title")
	}
}

func TestRunningBlocksSendingAndShowsInterruptHint(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	cfg := config.NewDefault()
	app, err := NewApp(Options{Config: cfg, DataDir: filepath.Join(tmp, "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	if _, perr := app.ensureSessionPersisted(); perr != nil {
		t.Fatal(perr)
	}
	if aerr := app.Store.AppendMessage(&schema.Message{
		ID:          "msg-seed",
		SessionID:   app.SessionID(),
		Role:        schema.RoleUser,
		TimeCreated: time.Now().UnixMilli(),
		Parts:       []schema.Part{{ID: "p-seed", Type: schema.PartText, Text: "initial chat"}},
	}); aerr != nil {
		t.Fatal(aerr)
	}

	m := newModel(app)
	nextModel, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m = nextModel.(model)

	// Simulate an active generation.
	app.mu.Lock()
	app.running = true
	app.mu.Unlock()

	// View must show the interrupt shortcut hint above the composer.
	view := m.View()
	if !strings.Contains(view, "Ctrl+C") || !strings.Contains(view, "Esc") {
		t.Fatalf("expected Esc and Ctrl+C interrupt hint above composer while running:\n%s", view)
	}

	// Typing a message and pressing Enter while running queues it (like Tab)
	// instead of silently dropping the draft or starting a second run.
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("second message")})
	m = nextModel.(model)
	beforeMsgs := len(app.VM.Messages)
	nextModel, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if cmd != nil {
		t.Fatalf("expected nil cmd when queueing while running")
	}
	if app.Input != "" {
		t.Fatalf("expected draft consumed by queue, got %q", app.Input)
	}
	if len(app.VM.Messages) != beforeMsgs+1 {
		t.Fatalf("expected only the queue notice appended while running, got %d -> %d", beforeMsgs, len(app.VM.Messages))
	}
	if !strings.Contains(app.VM.Notice, "queued prompt") {
		t.Fatalf("expected queued prompt notice, got %q", app.VM.Notice)
	}
}

func TestHelpOpensModalInsteadOfPastingIntoChat(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	cfg := config.NewDefault()
	app, err := NewApp(Options{Config: cfg, DataDir: filepath.Join(tmp, "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	if _, perr := app.ensureSessionPersisted(); perr != nil {
		t.Fatal(perr)
	}
	if aerr := app.Store.AppendMessage(&schema.Message{
		ID:          "msg-seed",
		SessionID:   app.SessionID(),
		Role:        schema.RoleUser,
		TimeCreated: time.Now().UnixMilli(),
		Parts:       []schema.Part{{ID: "p-seed", Type: schema.PartText, Text: "initial chat"}},
	}); aerr != nil {
		t.Fatal(aerr)
	}

	m := newModel(app)
	nextModel, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m = nextModel.(model)

	app.Input = "/help"
	m.slashDismissed = true
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if m.modal != modalHelp {
		t.Fatalf("expected modalHelp after /help enter, got %v", m.modal)
	}
	if len(app.VM.Messages) != 0 {
		t.Fatalf("expected /help not to paste commands into chat messages, got %d messages", len(app.VM.Messages))
	}
	modalOut := m.View()
	if !strings.Contains(modalOut, "Help & Commands") || !strings.Contains(modalOut, "/help") {
		t.Fatalf("expected Help & Commands modal view:\n%s", modalOut)
	}
	// Filtering by "interrupt" reveals the Keyboard Shortcuts section.
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("interrupt")})
	m = nextModel.(model)
	filteredOut := m.View()
	if !strings.Contains(filteredOut, "Keyboard Shortcuts") || !strings.Contains(filteredOut, "Esc / Ctrl+C") {
		t.Fatalf("expected filtered Help modal to show Keyboard Shortcuts:\n%s", filteredOut)
	}
}

func TestSessionModalDateGroupsRenameDeleteAndAllProjects(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	cfg := config.NewDefault()
	app, err := NewApp(Options{Config: cfg, DataDir: filepath.Join(tmp, "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	if _, perr := app.ensureSessionPersisted(); perr != nil {
		t.Fatal(perr)
	}
	if aerr := app.Store.AppendMessage(&schema.Message{
		ID:          "msg-seed",
		SessionID:   app.SessionID(),
		Role:        schema.RoleUser,
		TimeCreated: time.Now().UnixMilli(),
		Parts:       []schema.Part{{ID: "p-seed", Type: schema.PartText, Text: "initial chat"}},
	}); aerr != nil {
		t.Fatal(aerr)
	}

	m := newModel(app)
	nextModel, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m = nextModel.(model)

	// /session opens the Sessions modal with Today header and footer shortcuts.
	app.Input = "/session"
	m.slashDismissed = true
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if m.modal != modalSession {
		t.Fatalf("expected modalSession after /session, got %v", m.modal)
	}
	out := m.View()
	if !strings.Contains(out, "Sessions") || !strings.Contains(out, "Today") || !strings.Contains(out, "ctrl+d") || !strings.Contains(out, "ctrl+r") || !strings.Contains(out, "ctrl+a") {
		t.Fatalf("expected affer-styled Sessions modal with Today + shortcuts:\n%s", out)
	}

	// Ctrl+R opens rename modal and saves the new title.
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	m = nextModel.(model)
	if m.modal != modalSessionRename {
		t.Fatalf("expected modalSessionRename on ctrl+r, got %v", m.modal)
	}
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("Greeting")})
	m = nextModel.(model)
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if m.modal != modalSession {
		t.Fatalf("expected return to modalSession after rename, got %v", m.modal)
	}
	if !strings.Contains(m.View(), "Greeting") {
		t.Fatalf("expected renamed session title in modal:\n%s", m.View())
	}

	// Ctrl+A toggles all projects scope.
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	m = nextModel.(model)
	if !m.sessionAllProjects {
		t.Fatal("expected sessionAllProjects=true after ctrl+a")
	}
	if !strings.Contains(m.View(), "all projects") {
		t.Fatalf("expected all projects indicator in modal:\n%s", m.View())
	}
}

func TestUpgradedSlashCommandsDoctorPermissionsInitVimRewindAndInfo(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	cfg := config.NewDefault()
	app, err := NewApp(Options{Config: cfg, DataDir: filepath.Join(tmp, "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	app.Root = tmp

	m := newModel(app)
	nextModel, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m = nextModel.(model)

	// /doctor opens modalDoctor with real diagnostic rows.
	app.Input = "/doctor"
	m.slashDismissed = true
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if m.modal != modalDoctor {
		t.Fatalf("expected modalDoctor after /doctor, got %v", m.modal)
	}
	if !strings.Contains(m.View(), "Doctor Diagnostics") || !strings.Contains(m.View(), "config") {
		t.Fatalf("unexpected /doctor view:\n%s", m.View())
	}
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = nextModel.(model)

	// /permissions opens modalPermissions and switches mode on Enter.
	app.Input = "/permissions"
	m.slashDismissed = true
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if m.modal != modalPermissions {
		t.Fatalf("expected modalPermissions after /permissions, got %v", m.modal)
	}
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("plan")})
	m = nextModel.(model)
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if app.PermMode() != "plan" {
		t.Fatalf("expected plan permission mode, got %q", app.PermMode())
	}

	// /init creates AFFER.md in project root.
	app.Input = "/init"
	m.slashDismissed = true
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if _, err := os.Stat(filepath.Join(tmp, "AFFER.md")); err != nil {
		t.Fatalf("expected /init to create AFFER.md: %v", err)
	}

	// /vim enables real Vim NORMAL/INSERT mode in composer.
	app.Input = "/vim"
	m.slashDismissed = true
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if !app.VimMode() {
		t.Fatal("expected VimMode()=true after /vim")
	}
	m.setInput("hello world", 5)
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = nextModel.(model)
	if !m.vimNormal || !strings.Contains(m.View(), "[NORMAL]") {
		t.Fatalf("expected vim NORMAL mode after Esc")
	}
	// 0 moves to start, x deletes 'h', dd clears line.
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("0")})
	m = nextModel.(model)
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	m = nextModel.(model)
	if app.Input != "ello world" {
		t.Fatalf("expected vim 0+x to yield 'ello world', got %q", app.Input)
	}
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")})
	m = nextModel.(model)
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")})
	m = nextModel.(model)
	if app.Input != "" {
		t.Fatalf("expected vim dd to clear input, got %q", app.Input)
	}
	// Turn vim off for remaining checks.
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("i")})
	m = nextModel.(model)
	app.Input = "/vim"
	m.slashDismissed = true
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)

	// /rewind opens modalRewind and tab cycles rewind mode.
	app.Input = "/rewind"
	m.slashDismissed = true
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if m.modal != modalRewind {
		t.Fatalf("expected modalRewind after /rewind, got %v", m.modal)
	}
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = nextModel.(model)
	if !strings.Contains(m.View(), "conversation") {
		t.Fatalf("expected rewind mode cycled to conversation:\n%s", m.View())
	}
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = nextModel.(model)

	// /status opens structured Session Status inspector modal.
	app.Input = "/status"
	m.slashDismissed = true
	nextModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nextModel.(model)
	if m.modal != modalInfo || !strings.Contains(m.View(), "Session Status") {
		t.Fatalf("expected Session Status modal after /status:\n%s", m.View())
	}
}
