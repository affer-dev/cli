package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/agent"
	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
)

type blockingTestProvider struct{}

func (blockingTestProvider) Chat(ctx context.Context, _ ai.ChatRequest) (chan schema.AiEvent, error) {
	ch := make(chan schema.AiEvent)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}
func (blockingTestProvider) Close() error { return nil }

func TestStartPromptSetsImmediateSpinnerAndRunningFallback(t *testing.T) {
	cfg := config.NewDefault()
	app, err := NewApp(Options{
		Config:        cfg,
		DataDir:       t.TempDir(),
		ModelOverride: "test/model",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	app.Agent.Close()
	app.Agent = agent.New(agent.Options{
		Store:      app.Store,
		Model:      "test/model",
		ProjectDir: app.Root,
		Hooks: agent.Hooks{
			ResolveProvider: func(string) (ai.Provider, schema.ModelPrice, error) {
				return blockingTestProvider{}, schema.ModelPrice{ContextWindow: 128000}, nil
			},
		},
	})

	m := newModel(app)
	m.width = 100
	m.height = 30
	cmd := m.startPrompt("hello world", false)
	if cmd == nil {
		t.Fatal("expected non-nil cmd from startPrompt")
	}
	if app.VM.Status != schema.PhaseThinking {
		t.Fatalf("VM.Status immediately after startPrompt = %q, want %q", app.VM.Status, schema.PhaseThinking)
	}
	_, statusLine := m.renderFooterPrefix()
	if !strings.Contains(statusLine, "Thinking") {
		t.Fatalf("expected immediate Thinking status line after startPrompt, got %q", statusLine)
	}

	// Fallback: even if VM.Status is temporarily empty while app.IsRunning() is true,
	// renderFooterPrefix still displays the Thinking spinner line.
	app.VM.Status = ""
	_, fallbackLine := m.renderFooterPrefix()
	if !strings.Contains(fallbackLine, "Thinking") {
		t.Fatalf("expected Thinking fallback status line when running with empty VM.Status, got %q", fallbackLine)
	}
}

func TestPumpEventsCoalescesDeltaBurstsAndFlushesNonDeltasImmediately(t *testing.T) {
	ch := make(chan schema.AgentEvent, 32)
	go func() {
		for i := 0; i < 6; i++ {
			ch <- schema.AgentEvent{Type: "text_delta", Text: fmt.Sprintf("t%d ", i)}
			time.Sleep(1 * time.Millisecond)
		}
	}()

	msg := pumpEvents(ch)()
	batch, ok := msg.(agentEventBatchMsg)
	if !ok {
		t.Fatalf("expected coalesced agentEventBatchMsg, got %T (%+v)", msg, msg)
	}
	if len(batch) < 2 {
		t.Fatalf("expected >= 2 coalesced deltas, got %d", len(batch))
	}

	// Non-delta event arriving during window must flush immediately without waiting full window.
	ch2 := make(chan schema.AgentEvent, 8)
	ch2 <- schema.AgentEvent{Type: "text_delta", Text: "a"}
	ch2 <- schema.AgentEvent{Type: "tool_start", CallID: "c1", Tool: "read"}
	start := time.Now()
	msg2 := pumpEvents(ch2)()
	elapsed := time.Since(start)
	if elapsed > 12*time.Millisecond {
		t.Fatalf("non-delta event waited %v instead of flushing immediately", elapsed)
	}
	batch2, ok := msg2.(agentEventBatchMsg)
	if !ok || len(batch2) != 2 {
		t.Fatalf("expected 2-event batch containing text_delta + tool_start, got %T (%+v)", msg2, msg2)
	}
}

func TestSpinnerTickDoesNotBustBodyCacheWithoutRunningTool(t *testing.T) {
	cfg := config.NewDefault()
	app, err := NewApp(Options{Config: cfg, DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	app.VM.Apply(schema.AgentEvent{Type: "user_message", Text: "hi"})
	app.VM.Apply(schema.AgentEvent{Type: "text_delta", Text: "hello there"})
	app.VM.Apply(schema.AgentEvent{Type: "status", Status: schema.PhaseGenerating})

	m := newModel(app)
	m.width = 100
	m.height = 30
	m.introActive = false
	m.rebuildFrame()
	if !m.renderCache.bodyValid || len(m.renderCache.bodyLines) == 0 {
		t.Fatal("expected populated body cache")
	}
	firstPtr := &m.renderCache.bodyLines[0]
	firstKey := m.renderCache.bodyKey

	// Advance spinner/animFrame with no running tool -> bodyKey must stay identical and reuse bodyLines.
	m.spinner = (m.spinner + 1) % len(spinnerFrames)
	m.animFrame++
	m.rebuildFrame()
	if m.renderCache.bodyKey != firstKey {
		t.Fatalf("spinner tick without running tool changed bodyKey: %+v vs %+v", m.renderCache.bodyKey, firstKey)
	}
	if &m.renderCache.bodyLines[0] != firstPtr {
		t.Fatal("spinner tick without running tool unnecessarily rebuilt bodyLines slice")
	}

	// Once a tool is running, advancing spinner updates bodyKey.spin.
	app.VM.Apply(schema.AgentEvent{Type: "tool_start", CallID: "t1", Tool: "bash", Args: map[string]any{"command": "echo hi"}})
	m.rebuildFrame()
	runningKey1 := m.renderCache.bodyKey
	m.spinner = (m.spinner + 1) % len(spinnerFrames)
	m.rebuildFrame()
	if m.renderCache.bodyKey.spin == runningKey1.spin {
		t.Fatal("expected bodyKey.spin to update while a tool row is running")
	}
}

func TestCollapsedThinkingFingerprintIgnoresSameLineDeltas(t *testing.T) {
	msg := &MessageView{
		Role:     schema.RoleAssistant,
		Thinking: &ThinkingBlock{Text: "first line", Expanded: false},
	}
	fp1 := messageFingerprint(msg, "", false)

	// Appending tokens on the same line does not change collapsed rendering ("▸ thinking · 1 line · ctrl+o").
	msg.Thinking.Text = "first line with more words streaming in"
	fp2 := messageFingerprint(msg, "", false)
	if !fp1.equal(fp2) {
		t.Fatalf("collapsed thinking fingerprint changed on same-line delta: %+v vs %+v", fp1.thinking, fp2.thinking)
	}

	// Adding a newline changes line count -> fingerprint must change.
	msg.Thinking.Text += "\nsecond line"
	fp3 := messageFingerprint(msg, "", false)
	if fp2.equal(fp3) {
		t.Fatal("collapsed thinking fingerprint did not change when line count increased")
	}

	// When expanded, same-line deltas MUST change the fingerprint.
	msg.Thinking.Expanded = true
	fpExp1 := messageFingerprint(msg, "", false)
	msg.Thinking.Text += " more"
	fpExp2 := messageFingerprint(msg, "", false)
	if fpExp1.equal(fpExp2) {
		t.Fatal("expanded thinking fingerprint must change on every text delta")
	}
}

func TestStickyCtrlOAppliesToExistingAndFutureBlocks(t *testing.T) {
	cfg := config.NewDefault()
	app, err := NewApp(Options{Config: cfg, DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	app.VM.Apply(schema.AgentEvent{Type: "reasoning_delta", Text: "thinking 1"})
	app.VM.Apply(schema.AgentEvent{Type: "tool_start", CallID: "c1", Tool: "bash", Args: map[string]any{"command": "ls"}})
	app.VM.Apply(schema.AgentEvent{Type: "tool_result", CallID: "c1", Tool: "bash", Output: "a.go\nb.go"})

	m := newModel(app)
	m.width = 100
	m.height = 30

	// Toggle Ctrl+O ON: existing blocks expand and VM.ExpandedAll becomes true.
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlO})
	m = updated.(model)
	if !app.VM.ExpandedAll {
		t.Fatal("expected VM.ExpandedAll == true after first Ctrl+O")
	}
	for _, mm := range app.VM.Messages {
		if mm.Thinking != nil && !mm.Thinking.Expanded {
			t.Fatal("expected existing ThinkingBlock to be expanded")
		}
		for _, r := range mm.ToolRows {
			if !r.Expanded {
				t.Fatalf("expected existing ToolRow %s to be expanded", r.CallID)
			}
		}
	}

	// Newly arriving thinking block, tool_start, and synthesized tool_result inherit ExpandedAll == true.
	app.VM.Apply(schema.AgentEvent{Type: "reasoning_delta", Text: "thinking 2"})
	app.VM.Apply(schema.AgentEvent{Type: "tool_start", CallID: "c2", Tool: "read", Args: map[string]any{"path": "a.go"}})
	app.VM.Apply(schema.AgentEvent{Type: "tool_result", CallID: "c3", Tool: "bash", Output: "synthesized"})
	for _, mm := range app.VM.Messages {
		if mm.Thinking != nil && !mm.Thinking.Expanded {
			t.Fatal("expected newly created ThinkingBlock to inherit ExpandedAll=true")
		}
		for _, r := range mm.ToolRows {
			if !r.Expanded {
				t.Fatalf("expected newly created ToolRow %s to inherit ExpandedAll=true", r.CallID)
			}
		}
	}

	// Toggle Ctrl+O OFF: all blocks collapse and future blocks start collapsed.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlO})
	m = updated.(model)
	if app.VM.ExpandedAll {
		t.Fatal("expected VM.ExpandedAll == false after second Ctrl+O")
	}
	app.VM.Apply(schema.AgentEvent{Type: "tool_start", CallID: "c4", Tool: "bash", Args: map[string]any{"command": "pwd"}})
	for _, mm := range app.VM.Messages {
		if mm.Thinking != nil && mm.Thinking.Expanded {
			t.Fatal("expected ThinkingBlock to be collapsed after second Ctrl+O")
		}
		for _, r := range mm.ToolRows {
			if r.Expanded {
				t.Fatalf("expected ToolRow %s to be collapsed", r.CallID)
			}
		}
	}
}

func TestExpandedWriteShowsAllLinesAndExpandedResultAllows2000Lines(t *testing.T) {
	vm := NewViewModel()
	var lines []string
	for i := 1; i <= 500; i++ {
		lines = append(lines, fmt.Sprintf("const line%d = %d;", i, i))
	}
	content := strings.Join(lines, "\n")

	vm.Apply(schema.AgentEvent{
		Type:   "tool_start",
		CallID: "w1",
		Tool:   "write",
		Args:   map[string]any{"path": "big.ts", "content": content},
	})
	vm.Apply(schema.AgentEvent{
		Type:   "tool_result",
		CallID: "w1",
		Tool:   "write",
		Output: "wrote 12345 bytes to big.ts",
	})

	row := vm.rows["w1"]
	if len(row.Preview) != 500 {
		t.Fatalf("write row.Preview len = %d, want 500", len(row.Preview))
	}

	theme := NewTheme(builtinPalettes["affer"], true)
	folded := renderToolRow(row, theme, "", 100)
	if !strings.Contains(folded, "476 more lines") {
		t.Fatalf("expected folded write preview to fold past 24 lines, got:\n%s", folded)
	}

	row.Expanded = true
	expanded := renderToolRow(row, theme, "", 100)
	if !strings.Contains(expanded, "500 + const line500 = 500;") {
		t.Fatalf("expected expanded write row to show line 500, got tail:\n%s", expanded[max(0, len(expanded)-300):])
	}
	if !strings.Contains(expanded, "wrote 12345 bytes to big.ts") {
		t.Fatalf("expected expanded write row to include write summary line")
	}

	// Expanded renderResultBody must show >60 lines (e.g. 150 lines without truncation)
	// and cap cleanly at 2000 lines for huge outputs.
	var out150 []string
	for i := 1; i <= 150; i++ {
		out150 = append(out150, fmt.Sprintf("row-%d", i))
	}
	bashRow := &ToolRow{Tool: "bash", State: ToolDone, Expanded: true, FullResult: strings.Join(out150, "\n")}
	body150 := renderResultBody(bashRow, theme)
	if !strings.Contains(body150, "row-150") || strings.Contains(body150, "more lines") {
		t.Fatalf("expected 150-line expanded output without truncation")
	}

	var out2050 []string
	for i := 1; i <= 2050; i++ {
		out2050 = append(out2050, fmt.Sprintf("line-%d", i))
	}
	hugeRow := &ToolRow{Tool: "bash", State: ToolDone, Expanded: true, FullResult: strings.Join(out2050, "\n")}
	bodyHuge := renderResultBody(hugeRow, theme)
	if !strings.Contains(bodyHuge, "line-2000") || !strings.Contains(bodyHuge, "… (50 more lines)") {
		t.Fatalf("expected 2050-line expanded output to cap at 2000 with 50 more lines")
	}
}
