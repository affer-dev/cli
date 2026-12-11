package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

type recordingFakeProvider struct {
	mu       sync.Mutex
	scripts  [][]schema.AiEvent
	requests []ai.ChatRequest
}

func (f *recordingFakeProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	f.mu.Lock()
	i := len(f.requests)
	f.requests = append(f.requests, req)
	var evs []schema.AiEvent
	if i < len(f.scripts) {
		evs = f.scripts[i]
	}
	f.mu.Unlock()

	ch := make(chan schema.AiEvent, len(evs)+4)
	if len(evs) == 0 {
		ch <- schema.AiEvent{Type: "end", StopReason: schema.StopEndTurn}
		close(ch)
		return ch, nil
	}
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func (f *recordingFakeProvider) Close() error { return nil }

func (f *recordingFakeProvider) Requests() []ai.ChatRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ai.ChatRequest(nil), f.requests...)
}

func newVerifyTestEnv(t *testing.T, prov ai.Provider, mutateOpts func(*Options)) (*Agent, *store.Store, string, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sid := "sess_verify_gate"
	if _, err := st.CreateSession(&schema.Session{
		ID:         sid,
		Title:      "verify gate test",
		ProjectDir: dir,
		Model:      "test/model",
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	opts := Options{
		Model:      "test/model",
		ProjectDir: dir,
		Store:      st,
		Hooks: Hooks{
			ResolveProvider: resolver(prov),
		},
	}
	if mutateOpts != nil {
		mutateOpts(&opts)
	}
	ag := New(opts)
	t.Cleanup(func() { ag.Close() })
	return ag, st, dir, sid
}

func drainEvents(ch <-chan schema.AgentEvent) []schema.AgentEvent {
	var out []schema.AgentEvent
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func hasReviewGateNotice(events []schema.AgentEvent) bool {
	for _, ev := range events {
		if ev.Type == "notice" && strings.HasPrefix(ev.Message, "[Review Gate]:") {
			return true
		}
	}
	return false
}

func TestVerifyGate_BrokenGoEditBouncesAndRecovers(t *testing.T) {
	prov := &recordingFakeProvider{
		scripts: [][]schema.AiEvent{
			// Round 1: write broken Go file.
			{
				{Type: "tool_call", CallID: "c1", Tool: "write", Args: map[string]any{
					"path":    "broken.go",
					"content": "package main\nfunc main() {\n\tfmt.Println(\n",
				}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// Round 2: model attempts to finish without noticing syntax error.
			{
				{Type: "text_delta", Text: "Done writing broken.go."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
			// Round 3: after review gate bounce, model fixes Go syntax.
			{
				{Type: "tool_call", CallID: "c2", Tool: "write", Args: map[string]any{
					"path":    "broken.go",
					"content": "package main\n\nfunc main() {}\n",
				}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// Round 4: model finishes cleanly.
			{
				{Type: "text_delta", Text: "Fixed syntax in broken.go."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
		},
	}

	ag, _, dir, sid := newVerifyTestEnv(t, prov, nil)
	ch, err := ag.RunSession(context.Background(), sid, "Write broken.go", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	events := drainEvents(ch)

	if !hasReviewGateNotice(events) {
		t.Fatalf("expected [Review Gate] notice on broken .go edit")
	}
	reqs := prov.Requests()
	if len(reqs) != 4 {
		t.Fatalf("expected 4 rounds (write, finish->bounce, fix, finish), got %d", len(reqs))
	}
	// Verify bounce feedback appeared in round 3 request.
	foundFeedback := false
	for _, m := range reqs[2].Messages {
		for _, pt := range m.Parts {
			if strings.Contains(pt.Text, "[Pre-Completion Review Gate]") && strings.Contains(pt.Text, "broken.go") {
				foundFeedback = true
			}
		}
	}
	if !foundFeedback {
		t.Fatalf("expected [Pre-Completion Review Gate] feedback in bounce request")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "broken.go"))
	if err != nil {
		t.Fatalf("read broken.go: %v", err)
	}
	if !strings.Contains(string(raw), "func main() {}") {
		t.Fatalf("expected fixed broken.go, got:\n%s", string(raw))
	}
}

func TestVerifyGate_BrokenJSONEditBouncesAndRecovers(t *testing.T) {
	prov := &recordingFakeProvider{
		scripts: [][]schema.AiEvent{
			{
				{Type: "tool_call", CallID: "c1", Tool: "write", Args: map[string]any{
					"path":    "config.json",
					"content": `{"ok": true,`,
				}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "text_delta", Text: "Wrote config.json."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
			{
				{Type: "tool_call", CallID: "c2", Tool: "write", Args: map[string]any{
					"path":    "config.json",
					"content": `{"ok": true}`,
				}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "text_delta", Text: "Fixed config.json."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
		},
	}

	ag, _, dir, sid := newVerifyTestEnv(t, prov, nil)
	ch, err := ag.RunSession(context.Background(), sid, "Write config.json", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	events := drainEvents(ch)

	if !hasReviewGateNotice(events) {
		t.Fatalf("expected [Review Gate] notice on invalid .json edit")
	}
	if len(prov.Requests()) != 4 {
		t.Fatalf("expected 4 rounds, got %d", len(prov.Requests()))
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	if strings.TrimSpace(string(raw)) != `{"ok": true}` {
		t.Fatalf("unexpected config.json content: %s", string(raw))
	}
}

func TestVerifyGate_ValidEditsDoNotBounce(t *testing.T) {
	prov := &recordingFakeProvider{
		scripts: [][]schema.AiEvent{
			{
				{Type: "tool_call", CallID: "c1", Tool: "write", Args: map[string]any{
					"path":    "ok.go",
					"content": "package main\n\nfunc main() {}\n",
				}},
				{Type: "tool_call", CallID: "c2", Tool: "write", Args: map[string]any{
					"path":    "ok.json",
					"content": `{"valid":true}` + "\n",
				}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "text_delta", Text: "All files written cleanly."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
		},
	}

	ag, _, _, sid := newVerifyTestEnv(t, prov, nil)
	ch, err := ag.RunSession(context.Background(), sid, "Write valid files", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	events := drainEvents(ch)

	if hasReviewGateNotice(events) {
		t.Fatalf("did not expect review gate notice for valid .go/.json edits")
	}
	if len(prov.Requests()) != 2 {
		t.Fatalf("expected exactly 2 rounds with zero bounces, got %d", len(prov.Requests()))
	}
}

func TestVerifyGate_BoundedRetries(t *testing.T) {
	prov := &recordingFakeProvider{
		scripts: [][]schema.AiEvent{
			{
				{Type: "tool_call", CallID: "c1", Tool: "write", Args: map[string]any{
					"path":    "still_broken.go",
					"content": "package main\nfunc (\n",
				}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// Attempt 1 to finish -> triggers bounce #1.
			{
				{Type: "text_delta", Text: "Done."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
			// Model ignores feedback and finishes again -> must terminate cleanly.
			{
				{Type: "text_delta", Text: "Still done."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
		},
	}

	ag, _, _, sid := newVerifyTestEnv(t, prov, func(o *Options) {
		o.MaxVerifyGateAttempts = 1
	})
	ch, err := ag.RunSession(context.Background(), sid, "Write file", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	events := drainEvents(ch)

	if len(prov.Requests()) != 3 {
		t.Fatalf("expected 3 rounds (bounded to 1 bounce), got %d", len(prov.Requests()))
	}
	completed := false
	for _, ev := range events {
		if ev.Type == "complete" && ev.Reason == schema.CompleteDone {
			completed = true
		}
	}
	if !completed {
		t.Fatalf("expected clean CompleteDone after retry budget exhausted")
	}
}

func TestVerifyGate_CustomPreCompleteHook(t *testing.T) {
	var hookCalls int
	var seenInfo PreCompleteInfo

	prov := &recordingFakeProvider{
		scripts: [][]schema.AiEvent{
			{
				{Type: "tool_call", CallID: "c1", Tool: "write", Args: map[string]any{
					"path":    "note.txt",
					"content": "draft",
				}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "text_delta", Text: "Wrote note.txt."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
			{
				{Type: "tool_call", CallID: "c2", Tool: "write", Args: map[string]any{
					"path":    "note.txt",
					"content": "final",
				}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "text_delta", Text: "Updated note.txt to final."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
		},
	}

	ag, _, dir, sid := newVerifyTestEnv(t, prov, func(o *Options) {
		o.Hooks.PreCompleteCheck = func(_ context.Context, info PreCompleteInfo) []string {
			hookCalls++
			seenInfo = info
			raw, _ := os.ReadFile(filepath.Join(info.ProjectDir, "note.txt"))
			if strings.TrimSpace(string(raw)) != "final" {
				return []string{"note.txt must contain 'final'"}
			}
			return nil
		}
	})

	ch, err := ag.RunSession(context.Background(), sid, "Write note.txt", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	events := drainEvents(ch)

	if !hasReviewGateNotice(events) {
		t.Fatalf("expected review gate notice from custom PreCompleteCheck hook")
	}
	if hookCalls != 1 {
		// MaxVerifyGateAttempts defaults to 1, so hook ran on first finish attempt;
		// after bounce the retry budget is 1, so round 4 finishes cleanly.
		t.Fatalf("expected 1 hook call with default MaxVerifyGateAttempts=1, got %d", hookCalls)
	}
	if len(seenInfo.EditedFiles) != 1 || seenInfo.EditedFiles[0] != filepath.Join(dir, "note.txt") {
		t.Fatalf("unexpected EditedFiles in PreCompleteInfo: %+v", seenInfo.EditedFiles)
	}
	if seenInfo.VerifiedAfterEdit {
		t.Fatalf("expected VerifiedAfterEdit=false when no bash/shell tool ran")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "note.txt"))
	if strings.TrimSpace(string(raw)) != "final" {
		t.Fatalf("expected note.txt to be updated to 'final', got %q", string(raw))
	}
}

func requestHasScopeGuard(req ai.ChatRequest) bool {
	for _, m := range req.Messages {
		for _, pt := range m.Parts {
			if strings.Contains(pt.Text, "[scope guard]") {
				return true
			}
		}
	}
	return false
}

func TestScopeGuard_FiresOnceOnReadOnlyStreakWithoutMutatingStore(t *testing.T) {
	prov := &recordingFakeProvider{
		scripts: [][]schema.AiEvent{
			// 4 consecutive read-only rounds.
			{
				{Type: "tool_call", CallID: "r1", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "tool_call", CallID: "r2", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "tool_call", CallID: "r3", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "tool_call", CallID: "r4", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "text_delta", Text: "Summarized blocking state."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
		},
	}

	ag, st, dir, sid := newVerifyTestEnv(t, prov, func(o *Options) {
		o.StagnationThreshold = 3
	})
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}

	ch, err := ag.RunSession(context.Background(), sid, "Fix the bug in hello.txt", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	events := drainEvents(ch)

	reqs := prov.Requests()
	if len(reqs) != 5 {
		t.Fatalf("expected 5 rounds, got %d", len(reqs))
	}
	for i := 0; i < 3; i++ {
		if requestHasScopeGuard(reqs[i]) {
			t.Fatalf("did not expect [scope guard] in round %d", i+1)
		}
	}
	if !requestHasScopeGuard(reqs[3]) {
		t.Fatalf("expected [scope guard] injected on round 4 after 3 read-only rounds")
	}
	if requestHasScopeGuard(reqs[4]) {
		t.Fatalf("expected [scope guard] to fire only once, not repeat on round 5")
	}

	// Verify notice emitted once.
	noticeCount := 0
	for _, ev := range events {
		if ev.Type == "notice" && strings.HasPrefix(ev.Message, "[scope guard]:") {
			noticeCount++
		}
	}
	if noticeCount != 1 {
		t.Fatalf("expected exactly 1 [scope guard] notice, got %d", noticeCount)
	}

	// Verify stored transcript was NOT mutated with [scope guard].
	hist, err := st.History(sid, false)
	if err != nil {
		t.Fatalf("store.History: %v", err)
	}
	for _, m := range hist {
		for _, pt := range m.Parts {
			if strings.Contains(pt.Text, "[scope guard]") {
				t.Fatalf("stored transcript must not contain transient [scope guard] reminder")
			}
		}
	}
}

func TestScopeGuard_ResetsOnEditOrShell(t *testing.T) {
	prov := &recordingFakeProvider{
		scripts: [][]schema.AiEvent{
			// 2 read-only rounds (< threshold 3).
			{
				{Type: "tool_call", CallID: "r1", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "tool_call", CallID: "r2", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// Edit resets streak.
			{
				{Type: "tool_call", CallID: "w1", Tool: "write", Args: map[string]any{"path": "hello.txt", "content": "updated\n"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// 2 more read-only rounds (< threshold 3).
			{
				{Type: "tool_call", CallID: "r3", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "tool_call", CallID: "r4", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// Shell call resets streak.
			{
				{Type: "tool_call", CallID: "b1", Tool: "bash", Args: map[string]any{"command": "echo ok"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// 2 more read-only rounds (< threshold 3).
			{
				{Type: "tool_call", CallID: "r5", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "tool_call", CallID: "r6", Tool: "read", Args: map[string]any{"path": "hello.txt"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			{
				{Type: "text_delta", Text: "Done cleanly."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
		},
	}

	ag, _, dir, sid := newVerifyTestEnv(t, prov, func(o *Options) {
		o.StagnationThreshold = 3
	})
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("initial\n"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}

	ch, err := ag.RunSession(context.Background(), sid, "Explore and update hello.txt", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	events := drainEvents(ch)

	for i, req := range prov.Requests() {
		if requestHasScopeGuard(req) {
			t.Fatalf("did not expect [scope guard] in round %d after edit/shell resets", i+1)
		}
	}
	for _, ev := range events {
		if ev.Type == "notice" && strings.HasPrefix(ev.Message, "[scope guard]:") {
			t.Fatalf("did not expect [scope guard] notice when streak resets on edit/shell")
		}
	}
}

func TestVerifyGate_BrokenGoPatchBouncesAndRecovers(t *testing.T) {
	badPatch := "*** Begin Patch\n" +
		"*** Update File: app.go\n" +
		"@@\n" +
		"-func ok() int { return 1 }\n" +
		"+func ok() int { return ( }\n" +
		"*** End Patch\n"
	fixPatch := "*** Begin Patch\n" +
		"*** Update File: app.go\n" +
		"@@\n" +
		"-func ok() int { return ( }\n" +
		"+func ok() int { return 2 }\n" +
		"*** End Patch\n"

	prov := &recordingFakeProvider{
		scripts: [][]schema.AiEvent{
			// Round 0: read app.go so read-before-edit allows patching.
			{
				{Type: "tool_call", CallID: "r0", Tool: "read", Args: map[string]any{"path": "app.go"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// Round 1: patch introduces a Go syntax error.
			{
				{Type: "tool_call", CallID: "p1", Tool: "patch", Args: map[string]any{"patch_text": badPatch}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// Round 2: model attempts to finish without noticing syntax error.
			{
				{Type: "text_delta", Text: "Patched app.go."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
			// Round 3: after review gate bounce, model fixes app.go via patch.
			{
				{Type: "tool_call", CallID: "p2", Tool: "patch", Args: map[string]any{"patch_text": fixPatch}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// Round 4: clean finish.
			{
				{Type: "text_delta", Text: "Fixed syntax error in app.go."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
		},
	}

	ag, _, dir, sid := newVerifyTestEnv(t, prov, nil)
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\n\nfunc ok() int { return 1 }\n"), 0o644); err != nil {
		t.Fatalf("seed app.go: %v", err)
	}

	ch, err := ag.RunSession(context.Background(), sid, "Update ok() in app.go to return 2", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	events := drainEvents(ch)

	if !hasReviewGateNotice(events) {
		t.Fatalf("expected [Review Gate] bounce after broken patch_text edit, got events: %+v", events)
	}
	got, err := os.ReadFile(filepath.Join(dir, "app.go"))
	if err != nil {
		t.Fatalf("read app.go: %v", err)
	}
	if !strings.Contains(string(got), "return 2") {
		t.Fatalf("expected fixed app.go after bounce, got:\n%s", string(got))
	}
}

func TestVerifyGate_PatchDeleteAndMoveTracksDestinationNotOldPath(t *testing.T) {
	deleteAndMoveBroken := "*** Begin Patch\n" +
		"*** Delete File: gone.go\n" +
		"*** Update File: old.go\n" +
		"*** Move to: moved.go\n" +
		"@@\n" +
		"-func oldFn() {}\n" +
		"+func movedFn( {}\n" +
		"*** End Patch\n"
	fixMoved := "*** Begin Patch\n" +
		"*** Update File: moved.go\n" +
		"@@\n" +
		"-func movedFn( {}\n" +
		"+func movedFn() {}\n" +
		"*** End Patch\n"

	prov := &recordingFakeProvider{
		scripts: [][]schema.AiEvent{
			// Round 1: write both gone.go and old.go so both enter st.editedFiles.
			{
				{Type: "tool_call", CallID: "w1", Tool: "write", Args: map[string]any{"path": "gone.go", "content": "package p\nfunc gone() {}\n"}},
				{Type: "tool_call", CallID: "w2", Tool: "write", Args: map[string]any{"path": "old.go", "content": "package p\nfunc oldFn() {}\n"}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// Round 2: patch deletes gone.go and moves old.go -> moved.go with a syntax error.
			{
				{Type: "tool_call", CallID: "p1", Tool: "patch", Args: map[string]any{"patch_text": deleteAndMoveBroken}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// Round 3: model tries to finish -> review gate must flag moved.go syntax error, NOT missing gone.go/old.go.
			{
				{Type: "text_delta", Text: "Moved and deleted files."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
			// Round 4: model fixes moved.go.
			{
				{Type: "tool_call", CallID: "p2", Tool: "patch", Args: map[string]any{"patch_text": fixMoved}},
				{Type: "end", StopReason: schema.StopToolUse},
			},
			// Round 5: clean completion.
			{
				{Type: "text_delta", Text: "Fixed moved.go."},
				{Type: "end", StopReason: schema.StopEndTurn},
			},
		},
	}

	ag, _, dir, sid := newVerifyTestEnv(t, prov, nil)
	ch, err := ag.RunSession(context.Background(), sid, "Refactor files", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	events := drainEvents(ch)

	var gateNotice string
	for _, ev := range events {
		if ev.Type == "notice" && strings.HasPrefix(ev.Message, "[Review Gate]:") {
			gateNotice = ev.Message
		}
	}
	if gateNotice == "" {
		t.Fatalf("expected [Review Gate] bounce for broken moved.go, got events: %+v", events)
	}
	if !strings.Contains(gateNotice, "moved.go") || !strings.Contains(gateNotice, "Go syntax error") {
		t.Fatalf("expected moved.go Go syntax error in review gate notice, got: %q", gateNotice)
	}
	if strings.Contains(gateNotice, "file missing after edit") || strings.Contains(gateNotice, "gone.go") || strings.Contains(gateNotice, "old.go") {
		t.Fatalf("deleted/moved source paths caused false missing-file error: %q", gateNotice)
	}
	if _, err := os.Stat(filepath.Join(dir, "moved.go")); err != nil {
		t.Fatalf("expected moved.go to exist: %v", err)
	}
}

func TestDefaultPreCompleteCheck_SkipsOversizedFiles(t *testing.T) {
	origLimit := maxPreCompleteCheckBytes
	maxPreCompleteCheckBytes = 64
	t.Cleanup(func() { maxPreCompleteCheckBytes = origLimit })

	dir := t.TempDir()
	// Both files exceed the 64-byte cap and contain intentionally invalid syntax
	// so any unguarded parse would produce a syntax error.
	bigGo := filepath.Join(dir, "generated.go")
	if err := os.WriteFile(bigGo, []byte("package main\nfunc broken( "+strings.Repeat("x", 128)), 0o644); err != nil {
		t.Fatalf("write bigGo: %v", err)
	}
	bigJSON := filepath.Join(dir, "fixture.json")
	if err := os.WriteFile(bigJSON, []byte(`{"broken": "`+strings.Repeat("y", 128)), 0o644); err != nil {
		t.Fatalf("write bigJSON: %v", err)
	}

	// Also verify normal-sized invalid files are still caught.
	smallBadJSON := filepath.Join(dir, "small.json")
	if err := os.WriteFile(smallBadJSON, []byte(`{"bad":`), 0o644); err != nil {
		t.Fatalf("write smallBadJSON: %v", err)
	}

	issues := DefaultPreCompleteCheck(PreCompleteInfo{
		ProjectDir:  dir,
		EditedFiles: []string{bigGo, bigJSON, smallBadJSON},
	})
	if len(issues) != 1 || !strings.Contains(issues[0], "small.json") {
		t.Fatalf("expected only small.json syntax issue (oversized files skipped), got: %v", issues)
	}
}

func TestRunPreCompleteGate_HonorsCanceledContext(t *testing.T) {
	prov := &recordingFakeProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hookCalled := false
	ag, st, dir, sid := newVerifyTestEnv(t, prov, func(o *Options) {
		o.Hooks.PreCompleteCheck = func(hookCtx context.Context, info PreCompleteInfo) []string {
			hookCalled = true
			cancel()
			return []string{"hook reported issue during cancellation"}
		}
	})

	okFile := filepath.Join(dir, "ok.go")
	if err := os.WriteFile(okFile, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write ok.go: %v", err)
	}

	runState := &sessionRunState{
		sessionID:   sid,
		opts:        ag.opts,
		editedFiles: map[string]struct{}{okFile: {}},
		ev:          func(schema.AgentEvent) {},
	}

	// 1. Context canceled during PreCompleteCheck hook: must return false,
	// not increment verifyGateAttempts, and not append a feedback message.
	if bounced := ag.runPreCompleteGate(ctx, runState, "done", schema.StopEndTurn); bounced {
		t.Fatalf("expected runPreCompleteGate to return false when ctx canceled during hook")
	}
	if !hookCalled {
		t.Fatalf("expected PreCompleteCheck hook to be called once before cancellation")
	}
	if runState.verifyGateAttempts != 0 {
		t.Fatalf("expected verifyGateAttempts=0 on canceled ctx, got %d", runState.verifyGateAttempts)
	}
	msgs, err := st.History(sid, true)
	if err != nil {
		t.Fatalf("st.History: %v", err)
	}
	for _, m := range msgs {
		for _, pt := range m.Parts {
			if strings.Contains(pt.Text, "[Pre-Completion Review Gate]") {
				t.Fatalf("unexpected review gate message persisted after ctx cancel: %q", pt.Text)
			}
		}
	}

	// 2. Already-canceled context before calling runPreCompleteGate: must return
	// false immediately without invoking the hook.
	hookCalled = false
	if bounced := ag.runPreCompleteGate(ctx, runState, "done", schema.StopEndTurn); bounced {
		t.Fatalf("expected runPreCompleteGate to return false when ctx already canceled")
	}
	if hookCalled {
		t.Fatalf("expected PreCompleteCheck hook not to be called on already-canceled ctx")
	}
	if runState.verifyGateAttempts != 0 {
		t.Fatalf("expected verifyGateAttempts=0 on already-canceled ctx, got %d", runState.verifyGateAttempts)
	}
}
