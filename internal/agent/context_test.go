package agent

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	afercontext "github.com/affer-dev/affer/internal/context"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/tools"
)

func TestSystemStaysStableAndBudgetOnlyTouchesNewestRequestMessage(t *testing.T) {
	env, dir := newEnv(t)
	p := &auditCaptureProvider{fakeProvider: fakeProvider{scripts: [][]schema.AiEvent{
		{{Type: "tool_call", CallID: "ls", Tool: "ls", Args: map[string]any{"path": "."}}, {Type: "end", StopReason: schema.StopToolUse}},
		textScript("done"), textScript("second turn"),
	}}}
	env.ag.opts.Hooks.ResolveProvider = resolver(p)
	env.ag.opts.MaxRounds = 3
	env.ag.opts.Hooks.MemoryLoader = func(string) ([]afercontext.MemoryFile, error) {
		return []afercontext.MemoryFile{{Path: filepath.Join(dir, "AFFER.md"), Content: "Stable project instructions."}}, nil
	}
	for _, prompt := range []string{"first", "second"} {
		ch, err := env.ag.RunSession(context.Background(), "s1", prompt, nil)
		if err != nil {
			t.Fatal(err)
		}
		drain(t, ch)
	}
	if len(p.requests) != 3 {
		t.Fatalf("requests=%d", len(p.requests))
	}
	for _, req := range p.requests {
		if req.System != p.requests[0].System || !strings.Contains(req.System, "Stable project instructions.") {
			t.Fatal("system changed between rounds/turns or lost root memory")
		}
		for i, msg := range req.Messages {
			for _, part := range msg.Parts {
				if strings.Contains(part.Text, "[Turn budget:") && i != len(req.Messages)-1 {
					t.Fatal("budget warning changed the cached history prefix")
				}
			}
		}
		last := req.Messages[len(req.Messages)-1]
		if !strings.Contains(last.Parts[len(last.Parts)-1].Text, "[Turn budget:") {
			t.Fatal("newest request message missing budget")
		}
	}
	history, err := env.st.History("s1", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range history {
		for _, part := range msg.Parts {
			if strings.Contains(part.Text, "[Turn budget:") {
				t.Fatal("request-only warning persisted")
			}
		}
	}
}

func TestSubtreeMemoryOrderingDedupAndRedeliveryAfterCompaction(t *testing.T) {
	root := t.TempDir()
	paths := []string{filepath.Join(root, "b", "child", "AFFER.md"), filepath.Join(root, "a", "AFFER.md"), filepath.Join(root, "b", "AFFER.md")}
	a := New(Options{ProjectDir: root, Hooks: Hooks{SubtreeLoader: func(string, string) []afercontext.MemoryFile {
		var files []afercontext.MemoryFile
		for _, path := range paths {
			files = append(files, afercontext.MemoryFile{Path: path, Content: "Instructions for " + path})
		}
		return files
	}}})
	a.touchFile("s", "file")
	text := a.subtreeContext("s", nil, nil, 10000)
	if !(strings.Index(text, paths[1]) < strings.Index(text, paths[2]) && strings.Index(text, paths[2]) < strings.Index(text, paths[0])) {
		t.Fatalf("unstable directory order: %s", text)
	}
	history := []schema.Message{{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartContext, Text: text}}}}
	a.touchFile("s", "file")
	if again := a.subtreeContext("s", history, nil, 10000); again != "" {
		t.Fatalf("duplicate memory delivered: %s", again)
	}
	a.touchFile("s", "file")
	if again := a.subtreeContext("s", nil, nil, 10000); again != text {
		t.Fatal("memory dropped by compaction was not redelivered deterministically")
	}
}

func TestEmptyReasoningReplayMetadataPersistsAcrossToolRound(t *testing.T) {
	env, _ := newEnv(t)
	metadata := map[string]any{"openai_responses": map[string]any{"output": []any{
		map[string]any{"type": "reasoning", "id": "rs_1", "encrypted_content": "opaque"},
		map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call-1"},
	}}}
	p := &auditCaptureProvider{fakeProvider: fakeProvider{scripts: [][]schema.AiEvent{
		{{Type: "reasoning_delta", ExtraContent: metadata}, {Type: "tool_call", CallID: "call-1", Tool: "ls", Args: map[string]any{"path": "."}}, {Type: "end", StopReason: schema.StopToolUse}},
		textScript("done"),
	}}}
	env.ag.opts.Hooks.ResolveProvider = resolver(p)
	ch, err := env.ag.RunSession(context.Background(), "s1", "inspect", nil)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, ch)
	if len(p.requests) != 2 {
		t.Fatalf("requests=%d", len(p.requests))
	}
	found := false
	for _, msg := range p.requests[1].Messages {
		for _, part := range msg.Parts {
			if part.Type == schema.PartReasoning && reflect.DeepEqual(part.ExtraContent, metadata) {
				found = true
				if part.Text != "" {
					t.Fatal("metadata-only reasoning acquired visible text")
				}
			}
		}
	}
	if !found {
		t.Fatal("empty reasoning event lost encrypted reasoning/tool replay metadata")
	}
}

func TestSignedEmptyTextAndReasoningSurviveAgentStoreHistoryRoundtrip(t *testing.T) {
	env, _ := newEnv(t)
	sig := func(value string) any { return map[string]any{"google": map[string]any{"thought_signature": value}} }
	want := []schema.Part{
		{Type: schema.PartText, ExtraContent: sig("empty-text")},
		{Type: schema.PartReasoning, ExtraContent: sig("empty-reasoning-middle")},
		{Type: schema.PartText, Text: "signed text", ExtraContent: sig("text")},
		{Type: schema.PartText, Text: "unsigned continuation"},
		{Type: schema.PartReasoning, Text: "signed thought", ExtraContent: sig("thought")},
		{Type: schema.PartReasoning, ExtraContent: sig("empty-reasoning-final")},
	}
	var script []schema.AiEvent
	for _, part := range want {
		typ := "text_delta"
		if part.Type == schema.PartReasoning {
			typ = "reasoning_delta"
		}
		script = append(script, schema.AiEvent{Type: typ, Text: part.Text, ExtraContent: part.ExtraContent})
	}
	script = append(script, schema.AiEvent{Type: "tool_call", CallID: "call", Tool: "ls", Args: map[string]any{"path": "."}, ExtraContent: sig("call")}, schema.AiEvent{Type: "end", StopReason: schema.StopToolUse})
	p := &auditCaptureProvider{fakeProvider: fakeProvider{scripts: [][]schema.AiEvent{script, textScript("done")}}}
	env.ag.opts.Hooks.ResolveProvider = resolver(p)
	ch, err := env.ag.RunSession(context.Background(), "s1", "inspect", nil)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, ch)
	history, err := env.st.History("s1", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.requests) != 2 {
		t.Fatalf("requests=%d", len(p.requests))
	}
	for _, messages := range [][]schema.Message{history, p.requests[1].Messages} {
		var actual []schema.Part
		for _, message := range messages {
			if message.Role == schema.RoleAssistant && len(message.Parts) > 0 && message.Parts[0].ExtraContent != nil {
				actual = message.Parts
				break
			}
		}
		if len(actual) < len(want)+1 {
			t.Fatalf("signed parts lost through SQLite history: %+v", actual)
		}
		for i, expected := range want {
			got := actual[i]
			if got.Type != expected.Type || got.Text != expected.Text || !reflect.DeepEqual(got.ExtraContent, expected.ExtraContent) {
				t.Fatalf("part %d lost phase/text/signature association: got %+v want %+v", i, got, expected)
			}
		}
		if !reflect.DeepEqual(actual[len(want)].ExtraContent, sig("call")) {
			t.Fatal("function-call signature lost")
		}
	}
}

func TestAgentPreservesSeparateThinkingBlocksAndSignatureDeltas(t *testing.T) {
	env, _ := newEnv(t)
	sig := func(value string) any { return map[string]any{"anthropic": map[string]any{"signature": value}} }
	p := &auditCaptureProvider{fakeProvider: fakeProvider{scripts: [][]schema.AiEvent{
		{{Type: "reasoning_delta", Text: "first thought"}, {Type: "reasoning_delta", ExtraContent: sig("first-")},
			{Type: "reasoning_delta", ExtraContent: sig("signature")}, {Type: "reasoning_delta", Text: "second thought"},
			{Type: "reasoning_delta", ExtraContent: sig("second-signature")},
			{Type: "tool_call", CallID: "call", Tool: "ls", Args: map[string]any{"path": "."}}, {Type: "end", StopReason: schema.StopToolUse}},
		textScript("done"),
	}}}
	env.ag.opts.Hooks.ResolveProvider = resolver(p)
	ch, err := env.ag.RunSession(context.Background(), "s1", "inspect", nil)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, ch)
	var thoughts []schema.Part
	for _, message := range p.requests[1].Messages {
		for _, part := range message.Parts {
			if part.Type == schema.PartReasoning {
				thoughts = append(thoughts, part)
			}
		}
	}
	if len(thoughts) != 2 || thoughts[0].Text != "first thought" || thinkingSignature(thoughts[0].ExtraContent) != "first-signature" || thoughts[1].Text != "second thought" || thinkingSignature(thoughts[1].ExtraContent) != "second-signature" {
		t.Fatalf("thinking block/signature association lost: %+v", thoughts)
	}
}

func TestAgentPutsAllToolResultsBeforeToolAttachments(t *testing.T) {
	env, _ := newEnv(t)
	env.ag.opts.Registry.Add(tools.Def{Name: "picture"}, func(_ *tools.Context, args map[string]any) tools.Result {
		return tools.Result{Output: "picture", Attachments: []schema.AttachmentData{{Path: "picture.png", Mime: "image/png"}}}
	})
	p := &auditCaptureProvider{fakeProvider: fakeProvider{scripts: [][]schema.AiEvent{
		{{Type: "tool_call", CallID: "one", Tool: "picture", Args: map[string]any{}}, {Type: "tool_call", CallID: "two", Tool: "picture", Args: map[string]any{}}, {Type: "end", StopReason: schema.StopToolUse}},
		textScript("done"),
	}}}
	env.ag.opts.Hooks.ResolveProvider = resolver(p)
	ch, err := env.ag.RunSession(context.Background(), "s1", "show pictures", nil)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, ch)
	parts := p.requests[1].Messages[len(p.requests[1].Messages)-1].Parts
	if len(parts) != 4 || parts[0].Type != schema.PartToolResult || parts[1].Type != schema.PartToolResult || parts[2].Type != schema.PartAttachment || parts[3].Type != schema.PartAttachment {
		t.Fatalf("interleaved tool results and images: %+v", parts)
	}
}

func TestCachedContextTriggersCompactionWithoutDoubleCountingMainUsage(t *testing.T) {
	env, _ := newEnv(t)
	compacted := false
	env.ag.opts.AutoCompact = true
	env.ag.opts.Hooks.CompactSummarizer = func(context.Context, string) (string, error) { compacted = true; return "summary", nil }
	env.fp.scripts = [][]schema.AiEvent{{
		{Type: "text_delta", Text: "done"}, {Type: "usage", Usage: &schema.Usage{Input: 10, Output: 5, CacheRead: 800, CacheCreation: 20}},
		{Type: "end", StopReason: schema.StopEndTurn},
	}}
	env.ag.opts.Hooks.ResolveProvider = func(string) (ai.Provider, schema.ModelPrice, error) {
		return env.fp, schema.ModelPrice{ContextWindow: 1000, PricingUnknown: true}, nil
	}
	ch, err := env.ag.RunSession(context.Background(), "s1", "work", nil)
	if err != nil {
		t.Fatal(err)
	}
	events := drain(t, ch)
	round := findEvent(events, "round_end")
	if !compacted || round == nil || round.Usage == nil || !round.Usage.PricingUnknown || round.Usage.Cost != 0 {
		t.Fatalf("cache/pricing accounting failed: compacted=%v round=%+v", compacted, round)
	}
	sess, err := env.st.GetSession("s1")
	if err != nil {
		t.Fatal(err)
	}
	if !sess.PricingUnknown {
		t.Fatal("unknown pricing flag was not persisted")
	}
	if sess.PromptTokens != 10 || sess.CompletionTokens != 5 || sess.CacheReadTokens != 800 {
		t.Fatalf("main usage counted more than once: %+v", sess)
	}
}

func TestScopedProjectMemoryInjectedOnlyForMatchingTouchedPath(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	pm := afercontext.NewProjectMemoryStore(dataDir, root)
	if _, err := pm.Add("Always keep zero external dependencies"); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.Add("[path:internal/tui] Use sharp straight-line borders only"); err != nil {
		t.Fatal(err)
	}

	a := New(Options{
		ProjectDir: root,
		DataDir:    dataDir,
		Hooks: Hooks{
			SubtreeLoader: func(r, touched string) []afercontext.MemoryFile {
				return afercontext.LoadSubtreeWithProjectMemory(r, dataDir, touched)
			},
		},
	})

	// Touching an unrelated path must not inject the TUI scoped rule.
	a.touchFile("s-scoped", filepath.Join(root, "cmd", "afference", "main.go"))
	if got := a.subtreeContext("s-scoped", nil, nil, 10000); got != "" {
		t.Fatalf("expected empty subtree context for unrelated path, got %q", got)
	}

	// Touching a file under internal/tui injects the scoped project memory.
	a.touchFile("s-scoped", filepath.Join(root, "internal", "tui", "orb.go"))
	got := a.subtreeContext("s-scoped", nil, nil, 10000)
	if !strings.Contains(got, "Use sharp straight-line borders only") {
		t.Fatalf("expected scoped TUI memory to be injected, got %q", got)
	}
	if strings.Contains(got, "Always keep zero external dependencies") {
		t.Fatalf("core unscoped memory should not be duplicated in subtree context: %q", got)
	}

	// Once present in history, touching another file in the same scope deduplicates cleanly.
	history := []schema.Message{{Role: schema.RoleUser, Parts: []schema.Part{{Type: schema.PartContext, Text: got}}}}
	a.touchFile("s-scoped", filepath.Join(root, "internal", "tui", "render.go"))
	if dup := a.subtreeContext("s-scoped", history, nil, 10000); dup != "" {
		t.Fatalf("expected deduplicated subtree context for same scope, got %q", dup)
	}
}
