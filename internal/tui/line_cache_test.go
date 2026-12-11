package tui

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/schema"
)

func buildRichTestVM() *ViewModel {
	vm := NewViewModel()
	vm.Messages = []*MessageView{
		{
			Role: schema.RoleUser,
			Text: "Inspect the renderer and fix the diff display.",
		},
		{
			Role: schema.RoleAssistant,
			Thinking: &ThinkingBlock{
				Text:     "Checking render.go and frame.go.\nTracing line splitting overhead.",
				Expanded: false,
			},
			ToolRows: []*ToolRow{
				{
					CallID: "c1",
					Tool:   "read",
					Args:   "internal/tui/frame.go",
					State:  ToolDone,
					Result: "read 542 lines",
				},
				{
					CallID: "c2",
					Tool:   "edit",
					Args:   "internal/tui/frame.go",
					State:  ToolDone,
					Result: "@@ -350,6 +350,8 @@\n-old line\n+new line",
				},
				{
					CallID:  "c3",
					Tool:    "bash",
					Args:    "go test ./internal/tui/...",
					State:   ToolDone,
					Result:  "FAIL: expected match",
					IsError: true,
				},
			},
			Text: "Found the issue:\n\n```go\nfunc fast() []string {\n\treturn cachedLines\n}\n```\n\n- Avoids joining\n- Reuses slices",
		},
		{
			Role: "",
			Text: "Session compacted (42 messages summarized).",
		},
		{
			Role: schema.RoleUser,
			Text: "Now stream the final summary.",
		},
		{
			Role: schema.RoleAssistant,
			Thinking: &ThinkingBlock{
				Text:     "Preparing concise summary.",
				Expanded: true,
			},
			ToolRows: []*ToolRow{
				{
					CallID: "c4",
					Tool:   "bash",
					Args:   "go test -bench .",
					State:  ToolRunning,
				},
			},
			Text:      "Streaming token 1",
			Interrupt: true,
		},
	}
	vm.Notice = "Saved checkpoint"
	vm.Error = "transient warning: retry succeeded"
	return vm
}

func TestRenderConversationLinesCachedParity(t *testing.T) {
	theme := GetTheme("affer")
	spin := spinnerFrames[0]

	// Empty VM parity.
	emptyVM := NewViewModel()
	if got := RenderConversationLinesCached(emptyVM, theme, 100, spin, NewRenderCache(), false, false); len(got) != 0 {
		t.Fatalf("empty VM returned %d lines, want 0", len(got))
	}

	modes := []struct {
		name         string
		rawMode      bool
		hideThinking bool
	}{
		{"styled_default", false, false},
		{"styled_hide_thinking", false, true},
		{"raw_default", true, false},
		{"raw_hide_thinking", true, true},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			vm := buildRichTestVM()
			cacheLines := NewRenderCache()
			cacheStr := NewRenderCache()

			checkParity := func(step string, curSpin string) {
				t.Helper()
				gotLines := RenderConversationLinesCached(vm, theme, 100, curSpin, cacheLines, mode.rawMode, mode.hideThinking)
				wantStr := RenderConversationCached(vm, theme, 100, curSpin, cacheStr, mode.rawMode, mode.hideThinking)
				var wantLines []string
				if trimmed := strings.TrimSuffix(wantStr, "\n"); trimmed != "" {
					wantLines = strings.Split(trimmed, "\n")
				}
				if !reflect.DeepEqual(gotLines, wantLines) {
					t.Fatalf("%s: RenderConversationLinesCached diverged from strings.Split(RenderConversationCached)\ngot  (%d lines): %#v\nwant (%d lines): %#v",
						step, len(gotLines), gotLines, len(wantLines), wantLines)
				}
			}

			checkParity("initial", spinnerFrames[0])

			// Simulate streaming deltas on the last message while earlier messages stay cached.
			last := vm.Messages[len(vm.Messages)-1]
			for i := 0; i < 6; i++ {
				last.Text += fmt.Sprintf(" delta-%d\nline-%d", i, i)
				checkParity(fmt.Sprintf("stream_delta_%d", i), spinnerFrames[i%len(spinnerFrames)])
			}
		})
	}
}

func TestBuildFrameMutBodyLinesParityWithBanner(t *testing.T) {
	m := newDeterministicGoldenModel(t)
	m.width = 100
	m.height = 36
	m.app.VM = buildRichTestVM()

	// Build frame via cached line assembly.
	_ = m.buildFrameMut()
	gotBody := m.renderCache.bodyLines

	// Reference: legacy banner + "\n\n" + RenderConversationCached join + TrimSuffix + Split.
	tTheme := m.app.Theme
	spin := ""
	if m.app.AnimationsEnabled() {
		spin = spinnerFrames[m.spinner]
	}
	var topBuf strings.Builder
	topBuf.WriteString(m.renderBanner(tTheme))
	conv := RenderConversationCached(m.app.VM, tTheme, m.width, spin, nil, m.app.IsRawMode(), m.app.IsThinkingHidden())
	if conv != "" {
		topBuf.WriteString("\n\n")
		topBuf.WriteString(conv)
	}
	var wantBody []string
	if raw := strings.TrimSuffix(topBuf.String(), "\n"); raw != "" {
		wantBody = strings.Split(raw, "\n")
	}

	if !reflect.DeepEqual(gotBody, wantBody) {
		t.Fatalf("buildFrameMut bodyLines diverged from reference\ngot  (%d lines)\nwant (%d lines)", len(gotBody), len(wantBody))
	}
}

func BenchmarkBuildFrameStreaming120FPS(b *testing.B) {
	cfg := config.NewDefault()
	cfg.Model = config.ModelRef{Provider: "openai", ID: "gpt-4o"}
	app := &App{
		Cfg:      cfg,
		Theme:    GetTheme("affer"),
		VM:       NewViewModel(),
		Root:     "/tmp/bench-proj",
		modelRef: "openai/gpt-4o",
		headless: true,
	}

	// Populate a 120-message transcript (60 user + 60 assistant turns).
	for i := 0; i < 60; i++ {
		app.VM.Messages = append(app.VM.Messages,
			&MessageView{
				Role: schema.RoleUser,
				Text: fmt.Sprintf("Turn %d: inspect module_%02d.go and summarize the changes.", i, i),
			},
			&MessageView{
				Role: schema.RoleAssistant,
				ToolRows: []*ToolRow{
					{
						CallID: fmt.Sprintf("call-%d", i),
						Tool:   "read",
						Args:   fmt.Sprintf("internal/pkg/module_%02d.go", i),
						State:  ToolDone,
						Result: "read 140 lines",
					},
				},
				Text: fmt.Sprintf("Reviewed `module_%02d.go`:\n\n- Verified invariants\n- No regressions found in turn %d.", i, i),
			},
		)
	}
	// Final streaming assistant message updated every frame.
	streamingMsg := &MessageView{
		Role: schema.RoleAssistant,
		Text: "Streaming response:\n\n",
	}
	app.VM.Messages = append(app.VM.Messages, streamingMsg)

	m := newModel(app)
	m.width = 120
	m.height = 40
	m.introActive = false
	m.app.VM.Status = schema.PhaseGenerating

	// Warm the per-message render cache and banner cache.
	_ = m.buildFrameMut()

	const baseText = "Streaming response:\n\nWorking through the final verification steps. "
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Rotate a short suffix so the last message changes every frame without unbounded growth.
		streamingMsg.Text = baseText + fmt.Sprintf("chunk=%d token=%04d", i, i%1000)
		app.VM.rev++
		m.spinner = (m.spinner + 1) % len(spinnerFrames)
		snap := m.buildFrameMut()
		if snap == nil || snap.Rendered == "" {
			b.Fatal("empty frame snapshot")
		}
	}
}
