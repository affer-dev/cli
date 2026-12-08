package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/agent"
	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
	tea "github.com/charmbracelet/bubbletea"
)

func newTestApp(t *testing.T) (*App, string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GEMINI_API_KEY", "test-gemini-key")

	proj := filepath.Join(tmp, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	origWd, _ := os.Getwd()
	if err := os.Chdir(proj); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	cfg := config.NewDefault()
	app, err := NewApp(Options{Config: cfg, DataDir: filepath.Join(tmp, "data")})
	if err != nil {
		t.Fatal(err)
	}
	app.Root = proj
	t.Cleanup(app.Close)
	return app, tmp
}

func TestParseInputTokensAndFuzzyScoring(t *testing.T) {
	p := ParseInput(`/project:fix "first arg" second --flag`)
	if p.Kind != InputSlash || p.Name != "project:fix" {
		t.Fatalf("unexpected parse: %+v", p)
	}
	want := []string{"first arg", "second", "--flag"}
	if len(p.Tokens) != len(want) {
		t.Fatalf("tokens = %v, want %v", p.Tokens, want)
	}
	for i := range want {
		if p.Tokens[i] != want[i] {
			t.Fatalf("token[%d] = %q, want %q", i, p.Tokens[i], want[i])
		}
	}

	sPrefix, ok1 := FuzzyMatchScore("mod", "model", "", "select model")
	sSub, ok2 := FuzzyMatchScore("mdl", "model", "", "select model")
	if !ok1 || !ok2 {
		t.Fatalf("expected both prefix and subsequence fuzzy match to succeed: ok1=%v ok2=%v", ok1, ok2)
	}
	if sPrefix <= sSub {
		t.Fatalf("expected prefix match (%d) to outrank fuzzy subsequence (%d)", sPrefix, sSub)
	}
}

func TestUnifiedCatalogPopupArgsTabQueueAndBusyGuards(t *testing.T) {
	app, tmp := newTestApp(t)
	projCmdDir := filepath.Join(app.Root, ".affer", "commands")
	projSkillDir := filepath.Join(app.Root, ".affer", "skills", "auditor")
	if err := os.MkdirAll(projCmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = tmp
	if err := os.WriteFile(filepath.Join(projCmdDir, "fix.md"), []byte("---\ndescription: Fix bug fast\nargument-hint: <target>\n---\nFix $1 right now."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projSkillDir, "SKILL.md"), []byte("---\nname: security-audit\ndescription: Audit code for security\n---\nInspect auth flows carefully."), 0o644); err != nil {
		t.Fatal(err)
	}

	// /reload picks up new custom command & skill dynamically.
	Dispatch(ParseInput("/reload"), app)
	if !strings.Contains(app.VM.Notice, "reloaded 1 custom command(s), 1 skill(s)") {
		t.Fatalf("unexpected reload notice: %q", app.VM.Notice)
	}

	m := newModel(app)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m = next.(model)

	// Subsequence fuzzy match finds project:fix, and renders [project] source tag.
	m.setInput("/pfx", len([]rune("/pfx")))
	matches := m.slashMatches()
	foundProj := false
	for _, sm := range matches {
		if sm.Name == "/project:fix" {
			foundProj = true
		}
	}
	if !foundProj {
		t.Fatalf("expected fuzzy match /project:fix for /pfx, got %+v", matches)
	}
	popup := m.View()
	if !strings.Contains(popup, "[project]") || !strings.Contains(popup, "Fix bug fast") {
		t.Fatalf("expected source tag [project] and description in popup:\n%s", popup)
	}

	// Argument autocomplete opens on Tab after /permissions or /theme.
	m.setInput("/them", len([]rune("/them")))
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if app.Input != "/theme " || m.slashDismissed {
		t.Fatalf("expected /theme  with arg popup open, got input=%q dismissed=%v", app.Input, m.slashDismissed)
	}
	argMatches := m.slashMatches()
	if len(argMatches) < 4 || !argMatches[0].IsArg {
		t.Fatalf("expected theme arg candidates, got %+v", argMatches)
	}
	// Narrow arg candidate to gruvbox and Tab-complete it cleanly.
	m.setInput("/theme gru", len([]rune("/theme gru")))
	argMatches = m.slashMatches()
	if len(argMatches) == 0 || argMatches[0].Fill != "/theme gruvbox" {
		t.Fatalf("expected /theme gruvbox arg match, got %+v", argMatches)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if app.Input != "/theme gruvbox" {
		t.Fatalf("expected Tab arg completion to '/theme gruvbox', got %q", app.Input)
	}

	// Unmatched slash prefix renders helpful No matching commands card.
	m.setInput("/zzzznotreal", len([]rune("/zzzznotreal")))
	if len(m.slashMatches()) != 0 {
		t.Fatalf("expected 0 matches for bogus command")
	}
	if !strings.Contains(m.View(), "No matching commands") {
		t.Fatalf("expected No matching commands card in View:\n%s", m.View())
	}

	// Active-turn guards: BusyDisable refuses /clear, Tab queues plain prompts & Queueable commands, refuses non-queueable /clear.
	app.mu.Lock()
	app.running = true
	app.mu.Unlock()

	app.VM.Notice = ""
	Dispatch(ParseInput("/clear"), app)
	if !strings.Contains(app.VM.Notice, "cannot run /clear while response is running") {
		t.Fatalf("expected busy guard for /clear, got %q", app.VM.Notice)
	}

	// Tab queues plain draft while running.
	m.setInput("check test coverage next", len([]rune("check test coverage next")))
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if app.Input != "" {
		t.Fatalf("expected Tab queue to clear input, got %q", app.Input)
	}
	if app.QueuedCount() != 1 {
		t.Fatalf("expected QueuedCount=1, got %d", app.QueuedCount())
	}
	// The running-hint line was removed; queue feedback is the transcript
	// confirmation printed by queueCurrentInput.
	if v := m.View(); !strings.Contains(v, "queued prompt") || strings.Contains(v, "Response running") {
		t.Fatalf("expected queue confirmation and no running-hint line:\n%s", v)
	}

	// Tab queues queueable custom command while running.
	m.setInput("/project:fix auth", len([]rune("/project:fix auth")))
	m.slashDismissed = true
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if app.Input != "" || app.QueuedCount() != 2 {
		t.Fatalf("expected queueable custom command queued (input=%q, queued=%d)", app.Input, app.QueuedCount())
	}

	// Tab refuses non-queueable local command without wiping input.
	m.setInput("/clear", len([]rune("/clear")))
	m.slashDismissed = true
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if app.Input != "/clear" || !strings.Contains(app.VM.Notice, "cannot queue /clear") {
		t.Fatalf("expected non-queueable /clear guard (input=%q notice=%q)", app.Input, app.VM.Notice)
	}
}

func TestUnknownSuggestionModelValidationPlanDiffAndBugFixes(t *testing.T) {
	app, _ := newTestApp(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "fake.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st

	// Unknown command offers closest fuzzy suggestion.
	Dispatch(ParseInput("/helpp"), app)
	if !strings.Contains(app.VM.Notice, "unknown command: /helpp") || !strings.Contains(app.VM.Notice, "did you mean /help?") {
		t.Fatalf("expected typo suggestion, got %q", app.VM.Notice)
	}

	// /model validation rejects misspelled provider with hint & resolves unique model ID.
	Dispatch(ParseInput("/model anthrpic/claude"), app)
	if !strings.Contains(app.VM.Notice, "did you mean anthropic?") {
		t.Fatalf("expected provider typo hint, got %q", app.VM.Notice)
	}
	Dispatch(ParseInput("/model gemini-2.5-pro"), app)
	if app.ModelRef() != "gemini/gemini-2.5-pro" {
		t.Fatalf("expected unique bare model ID resolved to gemini/gemini-2.5-pro, got %q (notice=%q)", app.ModelRef(), app.VM.Notice)
	}

	// /models with filter returns narrowed catalog text cleanly.
	Dispatch(ParseInput("/models 2.5-pro"), app)
	if !strings.Contains(app.VM.Notice, "gemini/gemini-2.5-pro") {
		t.Fatalf("expected filtered /models output, got %q", app.VM.Notice)
	}

	// NewSession resets token & cost counters cleanly.
	app.mu.Lock()
	app.inTok, app.outTok, app.cacheTok, app.cost = 500, 200, 100, 0.42
	app.mu.Unlock()
	app.NewSession()
	cost, in, out, cache := app.CostAndTokens()
	if cost != 0 || in != 0 || out != 0 || cache != 0 {
		t.Fatalf("NewSession did not reset counters: cost=%v in=%d out=%d cache=%d", cost, in, out, cache)
	}

	// /plan switches to plan mode cleanly without losing draft or failing.
	Dispatch(ParseInput("/plan"), app)
	if app.PermMode() != "plan" {
		t.Fatalf("expected PermMode=plan after /plan, got %q", app.PermMode())
	}

	// /diff works in a git repo and reports modified files.
	if _, gerr := exec.LookPath("git"); gerr == nil {
		if err := exec.Command("git", "-C", app.Root, "init").Run(); err == nil {
			_ = os.WriteFile(filepath.Join(app.Root, "dirty.txt"), []byte("hello\n"), 0o644)
			Dispatch(ParseInput("/diff"), app)
			if !strings.Contains(app.VM.Notice, "dirty.txt") {
				t.Fatalf("expected dirty.txt in /diff notice, got %q", app.VM.Notice)
			}
		}
	}

	// ctrl+k in modalCommands navigates up cleanly (fixed exclusion bug).
	m := newModel(app)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m = next.(model)
	m.openModal(modalCommands)
	startIdx := m.modalIdx
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlJ})
	m = next.(model)
	if m.modalIdx <= startIdx {
		t.Fatalf("expected ctrl+j to move down in modalCommands")
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlK})
	m = next.(model)
	if m.modalIdx != startIdx {
		t.Fatalf("expected ctrl+k to move back up in modalCommands (got %d, want %d)", m.modalIdx, startIdx)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)

	// Vim NORMAL enter while running stays in NORMAL when blocked.
	app.ToggleVimMode()
	m.vimNormal = true
	app.mu.Lock()
	app.running = true
	app.mu.Unlock()
	m.setInput("draft prompt", 3)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if !m.vimNormal || app.Input != "draft prompt" {
		t.Fatalf("expected Vim NORMAL & draft preserved while blocked, normal=%v input=%q", m.vimNormal, app.Input)
	}
	app.mu.Lock()
	app.running = false
	app.mu.Unlock()

	// Async /compact and /diff dispatch produce background commands and handle completion messages cleanly.
	_, cCmd := m.executeSlashWithDraft("/compact", "")
	if cCmd == nil {
		t.Fatalf("expected async tea.Cmd for /compact")
	}
	next, _ = m.Update(compactDoneMsg{err: nil})
	m = next.(model)
	if !strings.Contains(app.VM.Notice, "context compacted") {
		t.Fatalf("expected compacted notice from compactDoneMsg, got %q", app.VM.Notice)
	}

	_, dCmd := m.executeSlashWithDraft("/diff", "")
	if dCmd == nil {
		t.Fatalf("expected async tea.Cmd for /diff")
	}
	next, _ = m.Update(diffDoneMsg{report: DiffReport{StatusMsg: "diff ok"}})
	m = next.(model)
	if app.VM.Notice != "diff ok" {
		t.Fatalf("expected diffDoneMsg notice updated, got %q", app.VM.Notice)
	}

	// /editor preserves explicit seed or pre-clear composer draft cleanly.
	m.setInput("", 0)
	_, edCmd := m.executeSlashWithDraft("/editor write comprehensive tests", "/editor write comprehensive tests")
	if edCmd == nil {
		t.Fatalf("expected tea.Cmd for /editor")
	}
}

func TestPipedSlashAndMCPPromptCommands(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		var res any
		switch req.Method {
		case "initialize":
			res = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"prompts": map[string]any{}}}
		case "tools/list":
			res = map[string]any{"tools": []any{map[string]any{
				"name": "ping", "description": "ping", "inputSchema": map[string]any{"type": "object"}}}}
		case "prompts/list":
			res = map[string]any{"prompts": []any{map[string]any{
				"name": "greet", "description": "Greet user",
				"arguments": []any{map[string]any{"name": "who", "required": true}},
			}}}
		case "prompts/get":
			args, _ := req.Params["arguments"].(map[string]any)
			who, _ := args["who"].(string)
			res = map[string]any{"messages": []any{
				map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "Say hi to " + who}},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
	}))
	defer srv.Close()

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sid := store.NewUUIDv7()
	if _, err := st.CreateSession(&schema.Session{
		ID: sid, Title: "MCP Test", ProjectDir: dir, TimeCreated: 1, TimeUpdated: 1,
	}); err != nil {
		t.Fatal(err)
	}

	var gotPrompts []string
	fp := &recordingProvider{onReq: func(req ai.ChatRequest) {
		for _, m := range req.Messages {
			if m.Role == schema.RoleUser {
				for _, p := range m.Parts {
					if p.Type == schema.PartText {
						gotPrompts = append(gotPrompts, p.Text)
					}
				}
			}
		}
	}}

	ag := agent.New(agent.Options{
		Model:      "test/m",
		ProjectDir: dir,
		Store:      st,
		Registry:   tools.NewRegistry(),
		Perm:       &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModeBypass}},
		Hooks: agent.Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return fp, schema.ModelPrice{ContextWindow: 100000, DefaultMaxTokens: 1024}, nil
			},
		},
	})

	cfg := config.NewDefault()
	cfg.MCPServers = map[string]*config.MCPServerConfig{
		"demo": {URL: srv.URL},
	}
	mcpClient := connectTUIMCP(cfg, tools.NewRegistry())
	defer mcpClient.Close()

	app := &App{
		Cfg:       cfg,
		Store:     st,
		Agent:     ag,
		Theme:     GetTheme("affer"),
		VM:        NewViewModel(),
		sessionID: sid,
		Root:      dir,
		dataDir:   dir,
		modelRef:  "test/m",
		mcpClient: mcpClient,
		catalog:   map[string]schema.ModelPrice{},
	}

	// ToolNames now includes connected MCP tools too.
	hasMCPTool := false
	for _, tn := range app.ToolNames() {
		if tn == "mcp__demo__ping" {
			hasMCPTool = true
		}
	}
	if !hasMCPTool {
		t.Fatalf("expected mcp__demo__ping in ToolNames(), got %v", app.ToolNames())
	}

	// MCP prompt command is runnable in piped mode cleanly!
	var out bytes.Buffer
	if err := runPiped(app, "/demo:greet Ada", strings.NewReader(""), &out); err != nil {
		t.Fatalf("runPiped MCP prompt failed: %v", err)
	}
	if len(gotPrompts) == 0 || gotPrompts[0] != "Say hi to Ada" {
		t.Fatalf("expected expanded MCP prompt sent to model, got %v", gotPrompts)
	}

	// Non-interactive inspection slash command in piped mode succeeds without calling LLM.
	out.Reset()
	if err := runPiped(app, "/status", strings.NewReader(""), &out); err != nil {
		t.Fatalf("runPiped /status failed: %v", err)
	}
	if !strings.Contains(out.String(), "test/m") {
		t.Fatalf("expected model in piped /status output, got %q", out.String())
	}

	// Interactive-only modal command without args fails cleanly in piped mode.
	err = runPiped(app, "/connect", strings.NewReader(""), &out)
	if err == nil || !strings.Contains(err.Error(), "requires interactive TUI mode") {
		t.Fatalf("expected interactive error for piped /connect, got %v", err)
	}
}

type recordingProvider struct {
	onReq func(ai.ChatRequest)
}

func (r *recordingProvider) Chat(_ context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	if r.onReq != nil {
		r.onReq(req)
	}
	ch := make(chan schema.AiEvent, 3)
	ch <- schema.AiEvent{Type: "text_delta", Text: "ok"}
	ch <- schema.AiEvent{Type: "end", StopReason: schema.StopEndTurn}
	close(ch)
	return ch, nil
}

func (r *recordingProvider) Close() error { return nil }

func TestModalAndComposerIgnoreModifierNULKeyEvents(t *testing.T) {
	app, _ := newTestApp(t)
	app.NewSession()
	if _, perr := app.ensureSessionPersisted(); perr != nil {
		t.Fatal(perr)
	}
	if aerr := app.Store.AppendMessage(&schema.Message{
		ID:          "msg-nul-test",
		SessionID:   app.SessionID(),
		Role:        schema.RoleUser,
		TimeCreated: time.Now().UnixMilli(),
		Parts:       []schema.Part{{ID: "p-nul-test", Type: schema.PartText, Text: "hello"}},
	}); aerr != nil {
		t.Fatal(aerr)
	}
	m := newModel(app)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m = next.(model)

	// Open /sessions modal and verify pressing Windows bare Ctrl (KeyRunes{'\x00'}),
	// Alt, or control runes never pollutes modalQuery or hides sessions.
	m.openModal(modalSession)
	if len(m.app.ListSessions()) == 0 {
		t.Fatalf("expected active session present in /sessions")
	}
	for _, k := range []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune{0}},
		{Type: tea.KeyRunes, Runes: []rune{0}, Alt: true},
		{Type: tea.KeyRunes, Runes: []rune{0x1b}},
		{Type: tea.KeyRunes, Runes: []rune{'a'}, Alt: true},
	} {
		next, _ = m.Update(k)
		m = next.(model)
	}
	if m.modalQuery != "" {
		t.Fatalf("expected modifier/control keys not to mutate modalQuery, got %q", m.modalQuery)
	}
	if items := m.buildModalItems(); len(items) == 0 || strings.Contains(m.View(), "no matches") {
		t.Fatalf("sessions unexpectedly hidden after modifier key: items=%d\n%s", len(items), m.View())
	}

	// Same NUL protection in composer input.
	m.closeModal(false)
	m.setInput("abc", 3)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{0}})
	m = next.(model)
	if app.Input != "abc" {
		t.Fatalf("expected composer input unchanged on NUL rune, got %q", app.Input)
	}
}
