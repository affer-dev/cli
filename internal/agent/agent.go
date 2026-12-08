// Package agent implements the core agent loop: session lifecycle,
// streaming rounds, tool execution with parallel read-only batches,
// permission/hook integration, auto-compaction and title generation.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/compact"
	afercontext "github.com/affer-dev/affer/internal/context"
	repoindex "github.com/affer-dev/affer/internal/context/index"
	"github.com/affer-dev/affer/internal/eventbus"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/hooks"
	"github.com/affer-dev/affer/internal/local"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/sandbox"
	"github.com/affer-dev/affer/internal/schema"
	storepkg "github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/telemetry"
	"github.com/affer-dev/affer/internal/tools"
	"github.com/google/uuid"
)

// DefaultMaxRounds is the default per-turn model-call limit.
const DefaultMaxRounds = 100

// Options configure an Agent.
type Options struct {
	// Model is the primary model reference ("provider/model-id").
	Model string
	// TitleModel is the model ref used for title generation; empty disables.
	TitleModel string
	MaxRounds  int
	MaxTokens  int
	// ReasoningEffort tunes provider reasoning when explicitly configured.
	ReasoningEffort string
	// System is the explicit base system prompt override (memory is appended per round).
	System string
	// SystemAppend is appended immediately after the base prompt section.
	SystemAppend string
	// Harness provides an immutable Tier-1 prompt specification. Optional.
	Harness *harness.Spec
	// HarnessLoader resolves the live Tier-1 harness spec per turn; takes precedence over Harness.
	HarnessLoader func() *harness.Spec
	ProjectDir    string

	// Shell execution policy from configuration.
	ShellPath            string
	ShellArgs            []string
	BannedCommands       []string
	BashDefaultTimeoutMs int
	BashMaxTimeoutMs     int
	SandboxMode          string
	SandboxAllowNet      bool
	SandboxExtraDirs     []string
	Sandbox              sandbox.Sandbox

	Store           *storepkg.Store
	Bus             *eventbus.Bus
	Hooks           []hooks.Hook
	Perm            *permissions.Engine
	Registry        *tools.Registry
	ResolveProvider func(modelRef string) (ai.Provider, schema.ModelPrice, error)

	// MemoryLoader loads the root memory hierarchy.
	MemoryLoader func(root string) ([]afercontext.MemoryFile, error)
	// SubtreeLoader lazily loads memory for a touched path.
	SubtreeLoader func(root, touchedPath string) []afercontext.MemoryFile
	// CompactSummarizer summarizes transcripts for compaction.
	CompactSummarizer compact.Summarizer
	// DataDir caches per-workspace artifacts (e.g. repo-map index).
	DataDir string
	// MapBudget sets the system-prompt repo-map token budget (<= 0 omits auto-injection).
	MapBudget int
	// Offline blocks remote network tools (fetch, web_search) and remote calls.
	Offline bool
	// LocalProfile optionally overrides capability profile adaptation for local runtimes.
	LocalProfile *local.CapabilityProfile

	AutoCompact bool
	IsSubagent  bool
	// SessionAllowedTools restricts exposed tools; empty = all.
	SessionAllowedTools []string

	// Ask prompts the user for interactive decisions (ask tool).
	Ask func(questions []tools.AskQuestion) ([]tools.AskAnswer, error)
	// AskPermission is the interactive permission prompt wired into Perm.
	AskPermission func(call permissions.ToolCall, preview string) (permissions.Tier, error)
	// Diagnostics gathers LSP diagnostics.
	Diagnostics func(path string) (string, error)
	// Task spawns a subagent; nil disables the task tool.
	Task func(description, prompt, agentName string) (string, error)
	// TaskWithParent spawns a subagent with parent session and turn lineage.
	TaskWithParent  func(parentSessionID, parentTurnID, description, prompt, agentName string) (string, error)
	TaskWithContext func(context.Context, string, string, string, string, string) (string, error)
	// OnBeforeFileWrite is called before mutating tools with the active
	// session ID (checkpoint hook).
	OnBeforeFileWrite func(sessionID, path string)
	// OnFileWrite is called after mutating tools with the active session ID
	// (checkpoint/LSP hook).
	OnFileWrite func(sessionID, path string)
	// Shells shares background shells across sessions; optional.
	Shells *tools.ShellTable
	// Telemetry records sanitized turn, provider, and failure signals; optional.
	Telemetry *telemetry.Recorder
	// SessionKind labels telemetry turns ("tui", "run", "serve", "subagent").
	SessionKind string
	// Ephemeral marks ephemeral sessions in telemetry records.
	Ephemeral bool
}

// Agent runs agent sessions.
type Agent struct {
	opts        Options
	shells      *tools.ShellTable
	permMu      sync.Mutex
	roundDenied bool
	mu          sync.Mutex
	active      map[string]bool
	// sessions holds per-session state. One Agent serves many sessions (TUI,
	// server), so nothing discovered in one session may leak into another.
	sessions map[string]*sessionState
}

// sessionState is guarded by Agent.mu.
type sessionState struct {
	cwd     string // persisted bash working directory
	started bool   // SessionStart hooks have run
	// hookContext is hook output waiting for the session's next stored user
	// message.
	hookContext []string
	// subtrees is subtree memory discovered since the last tool-result
	// message, keyed by memoryKey(path).
	subtrees     map[string]afercontext.MemoryFile
	touchedPaths map[string]bool
}

// New builds an Agent from options.
func New(opts Options) *Agent {
	if opts.MaxRounds <= 0 {
		opts.MaxRounds = DefaultMaxRounds
	}
	if opts.Registry == nil {
		opts.Registry = tools.NewRegistry()
	}
	a := &Agent{
		opts:     opts,
		active:   map[string]bool{},
		sessions: map[string]*sessionState{},
	}
	// Shells is auto-initialized if nil so background shells persist across calls.
	if opts.Shells != nil {
		a.shells = opts.Shells
	} else {
		a.shells = tools.NewShellTable()
	}
	if opts.Perm != nil && opts.AskPermission != nil {
		permMu := &a.permMu
		denied := &a.roundDenied
		opts.Perm.AskFn = func(call permissions.ToolCall, preview string) (permissions.Tier, error) {
			permMu.Lock()
			defer permMu.Unlock()
			if *denied {
				return permissions.TierDeny, nil
			}
			tier, err := opts.AskPermission(call, preview)
			if err != nil || tier == permissions.TierDeny {
				*denied = true
			}
			return tier, err
		}
	}
	return a
}

// SetModel updates the primary model reference used on subsequent runs.
func (a *Agent) SetModel(model string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.opts.Model = model
}

// SetReasoningEffort updates the reasoning effort used on subsequent runs.
// An empty value restores provider-default behavior.
func (a *Agent) SetReasoningEffort(effort string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.opts.ReasoningEffort = effort
}

// NoteContext queues a context note attached to the session's next stored
// user message. Notes drain once per user turn, so callers re-arm them for
// every prompt (used for session-scoped reminders such as /goal).
func (a *Agent) NoteContext(sessionID, note string) {
	a.holdHookContext(sessionID, note)
}

// RunSession runs one user prompt through the agent loop. Returns an
// event channel; the channel is closed when the session completes.
// Concurrent runs on the same session ID are rejected.
func (a *Agent) RunSession(ctx context.Context, sessionID, prompt string, attachments []schema.AttachmentData) (<-chan schema.AgentEvent, error) {
	a.mu.Lock()
	if a.active[sessionID] {
		a.mu.Unlock()
		return nil, fmt.Errorf("agent: session %s is already running", sessionID)
	}
	a.active[sessionID] = true
	a.mu.Unlock()

	ch := make(chan schema.AgentEvent, 1024)
	go func() {
		defer close(ch)
		defer func() {
			a.mu.Lock()
			delete(a.active, sessionID)
			a.mu.Unlock()
		}()
		a.run(ctx, ch, sessionID, prompt, attachments)
	}()
	return ch, nil
}

// stateLocked returns the session's state, creating it on first use. The
// caller must hold a.mu.
func (a *Agent) stateLocked(sessionID string) *sessionState {
	st := a.sessions[sessionID]
	if st == nil {
		st = &sessionState{cwd: a.opts.ProjectDir}
		a.sessions[sessionID] = st
	}
	return st
}

// cwdFor returns the session's persisted bash working directory.
func (a *Agent) cwdFor(sessionID string) *string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return &a.stateLocked(sessionID).cwd
}

// markStarted reports whether this is the session's first run in this Agent.
func (a *Agent) markStarted(sessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.stateLocked(sessionID)
	first := !st.started
	st.started = true
	return first
}

func effectiveHarness(opts Options) *harness.Spec {
	if opts.HarnessLoader != nil {
		if spec := opts.HarnessLoader(); spec != nil {
			return spec
		}
	}
	return opts.Harness
}

// --- helpers ---

func (a *Agent) emit(ch chan<- schema.AgentEvent, ev schema.AgentEvent) {
	if ev.SessionID == "" {
		// filled by caller
	}
	// Fast path: the channel is buffered and the consumer keeps up, so the
	// common case never needs a timer allocation.
	select {
	case ch <- ev:
		return
	default:
	}
	select {
	case ch <- ev:
	case <-time.After(30 * time.Second):
	}
}

func (a *Agent) publish(source, msg string) {
	if a.opts.Bus != nil {
		a.opts.Bus.PublishInfo(source, msg)
	}
}

func newID(prefix string) string {
	return prefix + "_" + uuid.NewString()
}

func newUUIDv7() string {
	if u, err := uuid.NewV7(); err == nil {
		return u.String()
	}
	return uuid.NewString()
}

// maxHookContextBytes bounds the hook output one dispatch adds to the
// conversation.
const maxHookContextBytes = 8000

// hookDispatch runs the hooks configured for ev. Output a hook provides for
// the model is in the returned decision; callers store it with the message
// they are building (see hookNote) rather than as a message of its own.
func hookDispatch(ctx context.Context, a *Agent, ev hooks.Event, payload hooks.Payload) *hooks.Decision {
	if len(a.opts.Hooks) == 0 {
		return nil
	}
	return hooks.Dispatch(ctx, a.opts.Hooks, ev, payload, a.opts.ProjectDir)
}

// hookNote formats hook output for the model, bounded to
// maxHookContextBytes. kind is "output" or "feedback"; tool may be empty.
func hookNote(ev hooks.Event, tool, kind, text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if n := len(text); n > maxHookContextBytes {
		cut := maxHookContextBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + fmt.Sprintf("\n[hook %s truncated: first %d of %d bytes shown]", kind, cut, n)
	}
	label := string(ev)
	if tool != "" {
		label += " " + tool
	}
	return "[Hook " + kind + ": " + label + "]\n" + text
}

// holdHookContext keeps hook output for the session's next stored user
// message (used when no message is being built, e.g. after the final round).
func (a *Agent) holdHookContext(sessionID string, notes ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.stateLocked(sessionID)
	for _, n := range notes {
		if n != "" {
			st.hookContext = append(st.hookContext, n)
		}
	}
}

// contextParts drains held hook output, appends notes, and returns them as
// one PartContext part (nil when there is nothing to add).
func (a *Agent) contextParts(sessionID string, notes []string) []schema.Part {
	a.mu.Lock()
	st := a.stateLocked(sessionID)
	all := st.hookContext
	st.hookContext = nil
	a.mu.Unlock()
	for _, n := range notes {
		if n != "" {
			all = append(all, n)
		}
	}
	if len(all) == 0 {
		return nil
	}
	return []schema.Part{{ID: newID("part"), Type: schema.PartContext, Text: strings.Join(all, "\n\n")}}
}

// --- main loop ---

func (a *Agent) run(ctx context.Context, ch chan<- schema.AgentEvent, sessionID, prompt string, attachments []schema.AttachmentData) {
	a.mu.Lock()
	opts := a.opts
	a.mu.Unlock()
	store := opts.Store
	now := time.Now().UnixMilli()

	ev := func(e schema.AgentEvent) { e.SessionID = sessionID; a.emit(ch, e) }

	provider, price, err := opts.ResolveProvider(opts.Model)
	if err != nil {
		ev(schema.AgentEvent{Type: "error", Message: err.Error()})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: err.Error()})
		return
	}
	defer provider.Close()

	store.RepairTrailingToolCalls(sessionID, now)

	// Hook output for the model rides on the stored prompt message. SessionStart
	// runs on the session's first turn in this Agent, not on every turn.
	var promptNotes []string
	if a.markStarted(sessionID) {
		if d := hookDispatch(ctx, a, hooks.SessionStart, hooks.Payload{Event: string(hooks.SessionStart), SessionID: sessionID}); d != nil {
			promptNotes = append(promptNotes, hookNote(hooks.SessionStart, "", "output", d.Context))
		}
	}

	// UserPromptSubmit hook may block the prompt.
	if d := hookDispatch(ctx, a, hooks.UserPromptSubmit, hooks.Payload{Event: string(hooks.UserPromptSubmit), SessionID: sessionID, Prompt: prompt}); d != nil && d.Blocked {
		a.holdHookContext(sessionID, promptNotes...)
		ev(schema.AgentEvent{Type: "notice", Message: "prompt blocked by UserPromptSubmit hook: " + d.Reason})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteDone})
		return
	} else if d != nil {
		promptNotes = append(promptNotes, hookNote(hooks.UserPromptSubmit, "", "output", d.Context))
	}

	spec := effectiveHarness(opts)
	harnessVersion := ""
	if spec != nil {
		harnessVersion = spec.Version
	}

	turnStart := time.Now()
	permModeStr := ""
	if opts.Perm != nil {
		permModeStr = string(opts.Perm.Mode())
	}
	var turnInTok, turnOutTok, turnCacheTok int64
	var turnCostUSD float64
	var turnRounds, turnToolCalls, turnToolErrors int
	finalReason := string(schema.CompleteError)

	turnID := newUUIDv7()
	turnStatus := "error"
	if store != nil {
		var dynTools []string
		for _, td := range a.toolDefs() {
			dynTools = append(dynTools, td.Name)
		}
		_ = store.BeginTurnWithContext(sessionID, storepkg.TurnOptions{
			TurnID:         turnID,
			UserInput:      prompt,
			Model:          opts.Model,
			Cwd:            opts.ProjectDir,
			HarnessVersion: harnessVersion,
			DynamicTools:   dynTools,
		})
	}
	defer func() {
		if store != nil {
			if ctx.Err() != nil {
				turnStatus = "aborted"
			}
			_ = store.CompleteTurn(sessionID, turnID, turnStatus)
		}
		if opts.Telemetry != nil {
			telStatus := finalReason
			if ctx.Err() != nil {
				telStatus = string(schema.CompleteAborted)
			}
			opts.Telemetry.RecordTurnUsage(telemetry.TurnUsageInput{
				SessionKind:    opts.SessionKind,
				Ephemeral:      opts.Ephemeral,
				ModelRef:       opts.Model,
				HarnessVersion: harnessVersion,
				PermissionMode: permModeStr,
				InputTokens:    turnInTok,
				OutputTokens:   turnOutTok,
				CacheTokens:    turnCacheTok,
				CostUSD:        turnCostUSD,
				DurationMs:     time.Since(turnStart).Milliseconds(),
				Rounds:         turnRounds,
				ToolCalls:      turnToolCalls,
				ToolErrors:     turnToolErrors,
				TurnStatus:     telStatus,
			})
		}
	}()

	// Persist the user message: prompt text, this turn's runtime context, hook
	// output, then attachments.
	cwd := a.cwdFor(sessionID)
	parts := []schema.Part{{ID: newID("part"), Type: schema.PartText, Text: prompt}}
	parts = append(parts, schema.Part{ID: newID("part"), Type: schema.PartContext,
		Text: harness.RuntimeContext(ctx, opts.ProjectDir, *cwd)})
	parts = append(parts, a.contextParts(sessionID, promptNotes)...)
	for _, att := range attachments {
		parts = append(parts, schema.Part{ID: newID("part"), Type: schema.PartAttachment, Path: att.Path, Mime: att.Mime, Text: att.Text})
	}
	userMsg := &schema.Message{ID: newID("msg"), SessionID: sessionID, Role: schema.RoleUser, TimeCreated: time.Now().UnixMilli(), Parts: parts}
	if err := store.AppendMessage(userMsg); err != nil {
		ev(schema.AgentEvent{Type: "error", Message: err.Error()})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: err.Error()})
		return
	}
	ev(schema.AgentEvent{Type: "user_message", MessageID: userMsg.ID, Text: prompt})

	// Title generation (separate resolution; never reuses the primary
	// provider unless the refs are identical).
	var titleDone chan struct{}
	if opts.TitleModel != "" && opts.ResolveProvider != nil {
		if sess, err := store.GetSession(sessionID); err == nil && sess.Title == "" {
			titleDone = make(chan struct{})
			go func() {
				defer close(titleDone)
				title := GenerateTitle(context.Background(), opts.ResolveProvider, opts.TitleModel, prompt)
				if title != "" {
					_ = store.SetTitle(sessionID, title, time.Now().UnixMilli())
				}
			}()
		}
	}
	if titleDone != nil {
		defer func() {
			t := time.NewTimer(3 * time.Second)
			defer t.Stop()
			select {
			case <-titleDone:
			case <-t.C:
			case <-ctx.Done():
			}
		}()
	}

	// Memory and repo map are loaded once per session run.
	var memText string
	var repoMapText string
	var rootMemory map[string]bool
	memoryLoaded := false
	repoMapLoaded := false

	maxTokens := opts.MaxTokens
	if maxTokens <= 0 {
		maxTokens = price.DefaultMaxTokens
		if maxTokens <= 0 {
			maxTokens = 8192
		}
	}
	memBudget := afercontext.ComputeContextBudget(price.ContextWindow, maxTokens)

	modelProv, modelID := ai.ParseModelRef(opts.Model)
	if modelID == "" {
		modelID = opts.Model
	}
	effMapBudget := opts.MapBudget
	localHint := ""
	compactRatio := compact.AUTO_COMPACT_THRESHOLD
	var activeLocalProfile *local.CapabilityProfile
	if opts.LocalProfile != nil {
		cp := *opts.LocalProfile
		activeLocalProfile = &cp
	} else if local.IsLocalProvider(modelProv, "") {
		var dm *local.DiscoveredModel
		if price.ContextWindow > 0 || price.CanReason || price.SupportsAttachments {
			dm = &local.DiscoveredModel{
				Provider:         modelProv,
				ModelID:          modelID,
				ContextWindow:    price.ContextWindow,
				SupportsThinking: price.CanReason,
				SupportsVision:   price.SupportsAttachments,
			}
		}
		prof := local.ResolveProfile(modelProv, modelID, dm, opts.MapBudget)
		activeLocalProfile = &prof
	}
	if activeLocalProfile != nil {
		effMapBudget = local.AdaptMapBudget(activeLocalProfile.ContextWindow, opts.MapBudget)
		localHint = local.PromptHint(*activeLocalProfile)
		if activeLocalProfile.CompactThresholdRatio > 0 && activeLocalProfile.CompactThresholdRatio < compactRatio {
			compactRatio = activeLocalProfile.CompactThresholdRatio
		}
	}

	tctx := &tools.Context{
		SupportsImages:    price.SupportsAttachments,
		ExecutionContext:  ctx,
		OutputDir:         tools.DefaultOutputDir(),
		Root:              opts.ProjectDir,
		SessionID:         sessionID,
		Cwd:               cwd,
		Ask:               opts.Ask,
		Diagnostics:       opts.Diagnostics,
		OnBeforeFileWrite: opts.OnBeforeFileWrite,
		OnFileWrite:       opts.OnFileWrite,
		OnFileTouch:       func(p string) { a.touchFile(sessionID, p) },
		Todos: func(todosJSON string) error {
			return store.SetSessionTodos(sessionID, todosJSON)
		},
		ShellPath:            a.opts.ShellPath,
		ShellArgs:            append([]string(nil), a.opts.ShellArgs...),
		Banned:               append([]string(nil), a.opts.BannedCommands...),
		BashDefaultTimeoutMs: a.opts.BashDefaultTimeoutMs,
		BashMaxTimeoutMs:     a.opts.BashMaxTimeoutMs,
		SandboxMode:          a.opts.SandboxMode,
		SandboxAllowNet:      a.opts.SandboxAllowNet,
		SandboxExtraDirs:     append([]string(nil), a.opts.SandboxExtraDirs...),
		Sandbox:              a.opts.Sandbox,
		OnSandboxEvent: func(level, source, message string) {
			if a.opts.Bus == nil {
				return
			}
			a.opts.Bus.Publish(eventbus.Event{Level: level, Source: source, Message: message})
		},
		DataDir:   opts.DataDir,
		MapBudget: effMapBudget,
		Offline:   opts.Offline,
		RecentFilesFn: func() []string {
			return a.recentFiles(sessionID)
		},
		Shells: a.shells,
	}
	if opts.Perm != nil {
		tctx.AdditionalDirs = opts.Perm.AdditionalDirsList()
		tctx.CheckRedirect = opts.Perm.CheckFetchRedirect
		tctx.CanReadPath = opts.Perm.ReadPathAllowed
	}

	if !opts.IsSubagent {
		if opts.TaskWithContext != nil {
			tctx.Task = func(description, taskPrompt, agentName string) (string, error) {
				return opts.TaskWithContext(ctx, sessionID, turnID, description, taskPrompt, agentName)
			}
		} else if opts.TaskWithParent != nil {
			tctx.Task = func(description, taskPrompt, agentName string) (string, error) {
				return opts.TaskWithParent(sessionID, turnID, description, taskPrompt, agentName)
			}
		} else {
			tctx.Task = opts.Task
		}
	}

	recoveryLevel := 0
	invalidRounds := 0
	var contextTokens int64
	lastErrTool := ""
	errToolStreak := 0
	stopHookActive := false

	// History is loaded once and maintained incrementally: this run is the
	// only writer of new messages to the session, so each persisted message
	// is appended locally instead of re-reading and re-decoding the whole
	// transcript every round. The message count is re-checked each round so
	// out-of-band writers (compaction is handled explicitly below) still
	// trigger a reload.
	histMsgs, err := store.History(sessionID, false)
	if err != nil {
		ev(schema.AgentEvent{Type: "error", Message: err.Error()})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: err.Error()})
		return
	}
	histCount, _ := store.MessageCount(sessionID)
	reloadHistory := func() {
		if msgs, herr := store.History(sessionID, false); herr == nil {
			histMsgs = msgs
		}
		histCount, _ = store.MessageCount(sessionID)
	}

	for round := 1; round <= opts.MaxRounds; round++ {
		if ctx.Err() != nil {
			turnStatus = "aborted"
			a.finishAborted(ctx, ch, sessionID, ev)
			return
		}
		turnRounds++
		roundStart := time.Now()
		retries := 0
		a.resetRoundDenied()
		ev(schema.AgentEvent{Type: "status", Status: schema.PhaseGenerating})

		// Load memory once; budget from the price's context window.
		if !memoryLoaded && opts.MemoryLoader != nil {
			memoryLoaded = true
			files, merr := opts.MemoryLoader(opts.ProjectDir)
			if merr == nil {
				memText = afercontext.Render(files, memBudget)
				rootMemory = map[string]bool{}
				for _, f := range files {
					rootMemory[memoryKey(f.Path)] = true
				}
			}
		}
		if !repoMapLoaded && effMapBudget > 0 && strings.TrimSpace(opts.ProjectDir) != "" {
			repoMapLoaded = true
			if rm, rerr := repoindex.Build(ctx, repoindex.Options{
				Root:         opts.ProjectDir,
				DataDir:      opts.DataDir,
				BudgetTokens: effMapBudget,
				RecentFiles:  a.recentFiles(sessionID),
			}); rerr == nil {
				repoMapText = rm.Rendered
			}
		}
		// The system prompt depends only on configuration, harness files and
		// root memory, so it stays byte-identical across rounds and turns.
		// Memory discovered later (subtrees, hooks) goes into the stored
		// message stream instead.
		sysAppend := opts.SystemAppend
		if localHint != "" {
			if sysAppend != "" {
				sysAppend += "\n\n" + localHint
			} else {
				sysAppend = localHint
			}
		}
		composeOpts := harness.ComposeOptions{
			Model:        opts.Model,
			PlanMode:     a.isPlanMode(),
			BaseOverride: opts.System,
			Append:       sysAppend,
			Memory:       memText,
			RepoMap:      repoMapText,
		}
		var system string
		if spec != nil {
			composeOpts.IncludeDefault = true
			system = spec.Compose(composeOpts)
		} else {
			system = harness.DefaultSpec().Compose(composeOpts)
		}
		if idx := deferredToolIndex(a.opts.Registry.DeferredDefs()); idx != "" {
			if system != "" {
				system += "\n\n" + idx
			} else {
				system = idx
			}
		}
		if c, cerr := store.MessageCount(sessionID); cerr == nil && c != histCount {
			reloadHistory()
		}
		msgs := ai.PruneToolHistory(histMsgs, price.ContextWindow)
		// The round-budget warning rides on the newest message (request only,
		// never stored) so the cached system prompt and history prefix stay
		// byte-identical between rounds.
		if remaining := opts.MaxRounds - round + 1; remaining <= 3 {
			msgs = appendRequestContext(msgs, fmt.Sprintf("[Turn budget: %d model round(s) remain, including this one. Finish with a useful final answer; clearly identify any unfinished work.]", remaining))
		}

		req := ai.ChatRequest{
			Model:           modelID,
			Messages:        msgs,
			System:          system,
			Tools:           a.toolDefs(),
			MaxTokens:       maxTokens,
			ReasoningEffort: opts.ReasoningEffort,
			ThinkingBudget:  ai.ThinkingBudget(opts.ReasoningEffort, maxTokens),
			CacheKey:        "affer-" + sessionID,
			OnRetry: func(info ai.RetryInfo) {
				retries++
				waitStr := info.Wait.Round(100 * time.Millisecond).String()
				if info.Wait >= time.Second {
					waitStr = info.Wait.Round(time.Second).String()
				}
				msg := fmt.Sprintf("retrying (%s) in %s · attempt %d/%d", info.Reason, waitStr, info.Attempt, info.MaxAttempts)
				ev(schema.AgentEvent{Type: "status", Status: schema.PhaseGenerating, Message: msg})
			},
			OnStatus: func(msg string) {
				ev(schema.AgentEvent{Type: "status", Status: schema.PhaseGenerating, Message: msg})
			},
		}

		stream, err := provider.Chat(ctx, req)
		if err != nil {
			if ctx.Err() != nil {
				a.finishAborted(ctx, ch, sessionID, ev)
				return
			}
			opts.Telemetry.RecordProviderCall(telemetry.ProviderCallInput{
				ModelRef:   opts.Model,
				ErrorKind:  telemetry.ClassifyProviderErrorKind(0, err.Error()),
				RetryCount: retries,
				LatencyMs:  time.Since(roundStart).Milliseconds(),
			})
			ev(schema.AgentEvent{Type: "error", Message: err.Error()})
			ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: err.Error()})
			return
		}

		var text strings.Builder
		var streamedParts []schema.Part
		var calls []schema.ToolCallData
		var usage *schema.Usage
		stopReason := schema.StopEndTurn
		var errMsg string
		lastErrStatus := 0
		status413 := false
		curPhase := schema.PhaseGenerating

		for ae := range stream {
			switch ae.Type {
			case "text_delta":
				if curPhase != schema.PhaseGenerating {
					curPhase = schema.PhaseGenerating
					ev(schema.AgentEvent{Type: "status", Status: schema.PhaseGenerating})
				}
				text.WriteString(ae.Text)
				if ae.Text != "" || ae.ExtraContent != nil {
					streamedParts = append(streamedParts, schema.Part{Type: schema.PartText, Text: ae.Text, ExtraContent: ae.ExtraContent})
				}
				ev(schema.AgentEvent{Type: "text_delta", Text: ae.Text})
			case "reasoning_delta":
				if ae.Text != "" || ae.ExtraContent != nil {
					streamedParts = append(streamedParts, schema.Part{Type: schema.PartReasoning, Text: ae.Text, ExtraContent: ae.ExtraContent})
				}
				if ae.Text != "" {
					if curPhase != schema.PhaseThinking {
						curPhase = schema.PhaseThinking
						ev(schema.AgentEvent{Type: "status", Status: schema.PhaseThinking})
					}
					ev(schema.AgentEvent{Type: "reasoning_delta", Text: ae.Text})
				}
			case "tool_call":
				calls = append(calls, schema.ToolCallData{CallID: ae.CallID, Tool: ae.Tool, Args: ae.Args, InvalidArgs: ae.InvalidArgs, ExtraContent: ae.ExtraContent})
			case "usage":
				usage = ae.Usage
			case "end":
				stopReason = ae.StopReason
			case "error":
				if ae.Status != 0 {
					lastErrStatus = ae.Status
				}
				if ae.Status == 413 {
					status413 = true
				} else if errMsg == "" {
					errMsg = ae.Message
				}
			}
		}

		// The provider reported the request does not fit. That is what
		// auto-compact is for: condense autonomously instead of making the
		// user find /compact after a failed turn.
		if !status413 && errMsg != "" && ai.IsContextOverflow(errMsg) {
			status413 = true
		}

		// Context exhausted: compact and retry, escalating when the request
		// still does not fit.
		if status413 {
			opts.Telemetry.RecordProviderCall(telemetry.ProviderCallInput{
				ModelRef:   opts.Model,
				HTTPStatus: 413,
				ErrorKind:  "context_overflow",
				RetryCount: retries,
				LatencyMs:  time.Since(roundStart).Milliseconds(),
			})
			// Only the prompt itself is a dead end; an oversized thread can
			// still be summarized and retried.
			if errMsg != "" && ai.IsContextOverflow(errMsg) {
				msg := "context window exhausted: this prompt does not fit the model window"
				ev(schema.AgentEvent{Type: "error", Message: msg})
				ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: msg})
				return
			}
			if recoveryLevel == 0 {
				ev(schema.AgentEvent{Type: "notice", Message: "context exhausted; recovering context"})
			}
			if recoveryLevel >= compact.RecoveryLevels {
				msg := "context window exhausted again after recovery"
				ev(schema.AgentEvent{Type: "error", Message: msg})
				ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: msg})
				return
			}
			// The first pass keeps the active turn so the retry round still
			// sees its tool results; later passes fold everything because the
			// kept turn was itself too large.
			summ := opts.CompactSummarizer
			if summ == nil {
				summ = func(context.Context, string) (string, error) { return "", nil }
			}
			_, cerr := compact.RecoverContext(ctx, compact.Options{
				Store: store, SessionID: sessionID, ContextWindow: price.ContextWindow,
				Summarizer: summ, Price: price, NoKeepLastUserTurn: recoveryLevel > 0,
			})
			if cerr != nil {
				ev(schema.AgentEvent{Type: "error", Message: "context recovery failed: " + cerr.Error()})
				ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: cerr.Error()})
				return
			}
			recoveryLevel++
			ev(schema.AgentEvent{Type: "compact", Message: "context exhausted; older turns replaced with a summary"})
			reloadHistory() // compaction moved the summary boundary and re-appended the kept turn
			continue        // retry the round
		}
		if errMsg != "" {
			opts.Telemetry.RecordProviderCall(telemetry.ProviderCallInput{
				ModelRef:   opts.Model,
				HTTPStatus: lastErrStatus,
				ErrorKind:  telemetry.ClassifyProviderErrorKind(lastErrStatus, errMsg),
				RetryCount: retries,
				LatencyMs:  time.Since(roundStart).Milliseconds(),
			})
			opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
				FailureClass:   "finish_error",
				ModelRef:       opts.Model,
				HarnessVersion: harnessVersion,
				PermissionMode: permModeStr,
				Signature:      "finish:error",
			})
			ev(schema.AgentEvent{Type: "error", Message: errMsg})
			ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: errMsg})
			return
		}

		// Extract closed think tags outside fenced code blocks.
		cleanText, _ := extractThinking(text.String())
		text.Reset()
		text.WriteString(cleanText)
		hasReplayContent := false
		for _, part := range streamedParts {
			if part.ExtraContent != nil || (part.Type == schema.PartReasoning && part.Text != "") {
				hasReplayContent = true
				break
			}
		}

		if len(calls) == 0 && strings.TrimSpace(cleanText) == "" && !hasReplayContent && stopReason == schema.StopTruncated {
			opts.Telemetry.RecordProviderCall(telemetry.ProviderCallInput{
				ModelRef:   opts.Model,
				ErrorKind:  "stream_drop",
				RetryCount: retries,
				LatencyMs:  time.Since(roundStart).Milliseconds(),
			})
			opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
				FailureClass:   "finish_error",
				ModelRef:       opts.Model,
				HarnessVersion: harnessVersion,
				PermissionMode: permModeStr,
				Signature:      "finish:truncated",
			})
			msg := "response stream ended before producing output — try retrying or switch /model"
			ev(schema.AgentEvent{Type: "error", Message: msg})
			ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: msg})
			return
		}

		opts.Telemetry.RecordProviderCall(telemetry.ProviderCallInput{
			ModelRef:   opts.Model,
			HTTPStatus: 200,
			ErrorKind:  "ok",
			RetryCount: retries,
			LatencyMs:  time.Since(roundStart).Milliseconds(),
		})

		// Persist the assistant turn atomically.
		aparts := coalesceStreamParts(streamedParts)
		for _, c := range calls {
			aparts = append(aparts, schema.Part{ID: newID("part"), Type: schema.PartToolCall, CallID: c.CallID, Tool: c.Tool, Args: c.Args, InvalidArgs: c.InvalidArgs, ExtraContent: c.ExtraContent})
		}
		finishReason := schema.FinishEndTurn
		if len(calls) > 0 {
			finishReason = schema.FinishToolUse
		} else if stopReason == schema.StopMaxTokens {
			finishReason = schema.FinishMaxTokens
		}
		aparts = append(aparts, schema.Part{ID: newID("part"), Type: schema.PartFinish, Reason: finishReason, Time: time.Now().UnixMilli()})
		asstMsg := &schema.Message{ID: newID("msg"), SessionID: sessionID, Role: schema.RoleAssistant, TimeCreated: time.Now().UnixMilli(), Parts: aparts}
		if err := store.AppendMessage(asstMsg); err != nil {
			ev(schema.AgentEvent{Type: "error", Message: err.Error()})
			ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: err.Error()})
			return
		}
		histMsgs = append(histMsgs, *asstMsg)
		histCount++
		if usage != nil {
			u := *usage
			u.PricingUnknown = u.PricingUnknown || price.PricingUnknown
			u.Cost = u.ComputeCost(price)
			usage = &u
		}
		ev(schema.AgentEvent{Type: "round_end", MessageID: asstMsg.ID, Usage: usage})

		// Record usage for this round (updateLastInput=true).
		if usage != nil {
			roundCost := usage.ComputeCost(price)
			store.AddUsageRecord(sessionID, *usage, true)
			contextTokens = int64(usage.ContextTokens())
			turnInTok += int64(usage.Input)
			turnOutTok += int64(usage.Output)
			turnCacheTok += int64(usage.CacheRead)
			turnCostUSD += roundCost
		}

		if len(calls) == 0 {
			// Stop hook may continue the loop.
			d := hookDispatch(ctx, a, hooks.Stop, hooks.Payload{Event: string(hooks.Stop), SessionID: sessionID, Prompt: cleanText, StopHookActive: stopHookActive})
			if d != nil && d.Blocked {
				stopHookActive = true
				opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
					FailureClass:   "hook_block",
					ModelRef:       opts.Model,
					HarnessVersion: harnessVersion,
					PermissionMode: permModeStr,
					Signature:      "[Stop Hook Feedback]: " + d.Reason,
				})
				fb := &schema.Message{
					ID: newID("msg"), SessionID: sessionID, Role: schema.RoleUser,
					TimeCreated: time.Now().UnixMilli(),
					Parts: append([]schema.Part{{ID: newID("part"), Type: schema.PartText, Text: "[Stop Hook Feedback]: " + d.Reason}},
						a.contextParts(sessionID, nil)...),
				}
				if aerr := store.AppendMessage(fb); aerr == nil {
					histMsgs = append(histMsgs, *fb)
					histCount++
				}
				ev(schema.AgentEvent{Type: "notice", Message: "[Stop Hook Feedback]: " + d.Reason})
				continue
			} else if d != nil {
				a.holdHookContext(sessionID, hookNote(hooks.Stop, "", "output", d.Context))
			}

			// Auto-compact check.
			if usage != nil {
				contextTokens = int64(usage.ContextTokens())
			}
			if sess, err := store.GetSession(sessionID); err == nil && sess.LastInputTokens > contextTokens {
				contextTokens = sess.LastInputTokens
			}
			if opts.AutoCompact && !opts.IsSubagent && price.ContextWindow > 0 &&
				float64(contextTokens) >= compactRatio*float64(price.ContextWindow) && opts.CompactSummarizer != nil {
				ev(schema.AgentEvent{Type: "status", Status: schema.PhaseThinking})
				if _, cerr := compact.Compact(ctx, compact.Options{
					Store: store, SessionID: sessionID, ContextWindow: price.ContextWindow,
					Summarizer: opts.CompactSummarizer, Price: price,
				}); cerr != nil {
					ev(schema.AgentEvent{Type: "error", Message: "auto-compact failed: " + cerr.Error()})
				} else {
					ev(schema.AgentEvent{Type: "compact", Message: "session compacted"})
				}
			}

			if stopReason == schema.StopMaxTokens {
				turnStatus = "completed"
				finalReason = string(schema.CompleteMaxTokens)
				opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
					FailureClass:   "finish_error",
					ModelRef:       opts.Model,
					HarnessVersion: harnessVersion,
					PermissionMode: permModeStr,
					Signature:      "finish:max_tokens",
				})
				msg := "generation truncated: max_tokens reached"
				ev(schema.AgentEvent{Type: "error", Message: msg})
				ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteMaxTokens, Message: msg})
				return
			}
			// Mark session finished.
			turnStatus = "completed"
			finalReason = string(schema.CompleteDone)
			store.SetSessionFinishedAt(sessionID, time.Now().UnixMilli())
			if d := hookDispatch(ctx, a, hooks.SessionEnd, hooks.Payload{Event: string(hooks.SessionEnd), SessionID: sessionID}); d != nil {
				a.holdHookContext(sessionID, hookNote(hooks.SessionEnd, "", "output", d.Context))
			}
			ev(schema.AgentEvent{Type: "status", Status: schema.PhaseDone})
			ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteDone})
			return
		}

		// --- tool execution round ---
		ev(schema.AgentEvent{Type: "status", Status: schema.PhaseTool})

		allInvalid := true
		for _, c := range calls {
			if c.InvalidArgs == "" {
				allInvalid = false
				break
			}
		}

		results := a.executeCalls(ctx, ch, sessionID, calls, tctx)

		// Feed results back as a user message. Attachments (e.g. images
		// returned by read) go after every tool_result: Anthropic rejects a
		// user turn whose tool_result blocks are not all at the start.
		var rparts, attachParts []schema.Part
		var hookNotes []string
		allDenied := len(results) > 0
		for _, r := range results {
			turnToolCalls++
			if r.isError {
				turnToolErrors++
				if r.failClass != "" {
					opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
						FailureClass:   r.failClass,
						ModelRef:       opts.Model,
						Tool:           r.tool,
						HarnessVersion: harnessVersion,
						PermissionMode: permModeStr,
						Signature:      r.failSig,
					})
					if r.failClass == "tool_error" && r.tool != "" {
						if r.tool == lastErrTool {
							errToolStreak++
						} else {
							lastErrTool = r.tool
							errToolStreak = 1
						}
						if errToolStreak == 3 {
							opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
								FailureClass:   "tool_loop",
								ModelRef:       opts.Model,
								Tool:           r.tool,
								HarnessVersion: harnessVersion,
								PermissionMode: permModeStr,
								Signature:      "consecutive_tool_errors:" + strings.ToLower(r.tool),
							})
						}
					}
				}
			} else if r.tool != "" && r.tool == lastErrTool {
				lastErrTool = ""
				errToolStreak = 0
			}
			rparts = append(rparts, schema.Part{ID: newID("part"), Type: schema.PartToolResult, CallID: r.callID, Tool: r.tool, Output: r.output, IsError: r.isError})
			for _, image := range r.attachments {
				attachParts = append(attachParts, schema.Part{ID: newID("part"), Type: schema.PartAttachment, Path: image.Path, Mime: image.Mime, Text: image.Text})
			}
			hookNotes = append(hookNotes, r.hookNotes...)
			if !r.denied {
				allDenied = false
			}
		}
		// Host context follows the results in the same stored message, in a
		// fixed position: hook output in call order, then subtree memory
		// first seen this round. Nothing is added to earlier messages or to
		// the system prompt, so the cached prefix stays valid.
		rparts = append(rparts, attachParts...)
		rparts = append(rparts, a.contextParts(sessionID, hookNotes)...)
		if sub := a.subtreeContext(sessionID, msgs, rootMemory, memBudget); sub != "" {
			rparts = append(rparts, schema.Part{ID: newID("part"), Type: schema.PartContext, Text: sub})
		}
		if len(results) == 0 {
			allDenied = false
		}
		resMsg := &schema.Message{ID: newID("msg"), SessionID: sessionID, Role: schema.RoleUser, TimeCreated: time.Now().UnixMilli(), Parts: rparts}
		if err := store.AppendMessage(resMsg); err != nil {
			ev(schema.AgentEvent{Type: "error", Message: err.Error()})
			ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: err.Error()})
			return
		}
		histMsgs = append(histMsgs, *resMsg)
		histCount++

		if allInvalid {
			invalidRounds++
			if invalidRounds >= 3 {
				msg := "aborting: 3 consecutive rounds contained only invalid tool arguments"
				ev(schema.AgentEvent{Type: "error", Message: msg})
				ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: msg})
				return
			}
		} else {
			invalidRounds = 0
		}

		if allDenied {
			turnStatus = "aborted"
			finalReason = string(schema.CompletePermissionDenied)
			store.SetSessionFinishedAt(sessionID, time.Now().UnixMilli())
			ev(schema.AgentEvent{Type: "complete", Reason: schema.CompletePermissionDenied, Message: "all tool calls in the round were denied"})
			return
		}
	}

	// Max rounds exhausted.
	turnStatus = "error"
	finalReason = string(schema.CompleteMaxRounds)
	ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteMaxRounds,
		Message: fmt.Sprintf("stopped after %d model rounds; the task may be incomplete. Continue the session to resume.", opts.MaxRounds)})
}

// appendRequestContext adds host context to the newest message of an
// outgoing request without mutating the stored transcript. A trailing user
// message gains a context part; otherwise a new user message is appended.
func appendRequestContext(msgs []schema.Message, text string) []schema.Message {
	part := schema.Part{ID: newID("part"), Type: schema.PartContext, Text: text}
	out := append([]schema.Message(nil), msgs...)
	if n := len(out); n > 0 && out[n-1].Role == schema.RoleUser {
		out[n-1].Parts = append(append([]schema.Part(nil), out[n-1].Parts...), part)
		return out
	}
	return append(out, schema.Message{ID: newID("msg"), Role: schema.RoleUser, TimeCreated: time.Now().UnixMilli(), Parts: []schema.Part{part}})
}

func (a *Agent) finishAborted(ctx context.Context, ch chan<- schema.AgentEvent, sessionID string, ev func(schema.AgentEvent)) {
	a.opts.Store.RepairTrailingToolCalls(sessionID, time.Now().UnixMilli())
	ev(schema.AgentEvent{Type: "status", Status: schema.PhaseDone})
	ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteAborted, Message: "canceled"})
}

// --- tool execution ---

type execResult struct {
	attachments      []schema.AttachmentData
	hookNotes        []string
	callID           string
	tool             string
	output           string
	isError          bool
	denied           bool
	finishPermDenied bool
	failClass        string
	failSig          string
}

var parallelReadTools = map[string]bool{"read": true, "glob": true, "grep": true, "ls": true, "repomap": true}

func (a *Agent) isToolAllowed(name string) bool {
	if len(a.opts.SessionAllowedTools) == 0 {
		return true
	}
	for _, t := range a.opts.SessionAllowedTools {
		if t == name {
			return true
		}
	}
	return false
}

func (a *Agent) isPlanMode() bool {
	return a.opts.Perm != nil && a.opts.Perm.IsPlanMode()
}

func (a *Agent) toolDefs() []ai.ToolDef {
	planMode := a.isPlanMode()
	hasDeferred := len(a.opts.Registry.DeferredDefs()) > 0
	var out []ai.ToolDef
	for _, d := range a.opts.Registry.Defs() {
		if d.Name == "tool_search" && !hasDeferred {
			continue
		}
		if !a.isToolAllowed(d.Name) {
			continue
		}
		if planMode && !permissions.IsReadOnly(d.Name) {
			continue
		}
		out = append(out, ai.ToolDef{Name: d.Name, Description: d.Description, Parameters: d.Params})
	}
	return out
}

func deferredToolIndex(deferred []tools.Def) string {
	if len(deferred) == 0 {
		return ""
	}
	byServer := make(map[string][]string)
	var servers []string
	for _, d := range deferred {
		srv := d.Server
		if srv == "" {
			srv = "mcp"
		}
		if _, ok := byServer[srv]; !ok {
			servers = append(servers, srv)
		}
		byServer[srv] = append(byServer[srv], d.Name)
	}
	sort.Strings(servers)
	parts := make([]string, 0, len(servers))
	for _, srv := range servers {
		names := byServer[srv]
		sort.Strings(names)
		parts = append(parts, srv+": "+strings.Join(names, ", "))
	}
	return "Deferred tools (call tool_search to load full schemas before use): " + strings.Join(parts, "; ")
}

// executeCalls runs one round of tool calls, parallelizing read-only
// batches (cap 4) and task batches (cap 3), running everything else
// sequentially.
func (a *Agent) executeCalls(ctx context.Context, ch chan<- schema.AgentEvent, sessionID string, calls []schema.ToolCallData, tctx *tools.Context) []execResult {
	ev := func(e schema.AgentEvent) { e.SessionID = sessionID; a.emit(ch, e) }
	if a.opts.Perm != nil {
		tctx.SetAdditionalDirs(a.opts.Perm.AdditionalDirsList())
	}

	allRead := len(calls) > 0
	allTask := len(calls) > 0
	for _, c := range calls {
		if !parallelReadTools[c.Tool] {
			allRead = false
		}
		if c.Tool != "task" {
			allTask = false
		}
	}

	results := make([]execResult, len(calls))
	if allRead && len(calls) > 1 {
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for i := range calls {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int) {
				defer wg.Done()
				defer func() { <-sem }()
				results[i] = a.executeOne(ctx, ch, sessionID, calls[i], tctx, ev)
			}(i)
		}
		wg.Wait()
	} else if allTask && len(calls) > 1 {
		sem := make(chan struct{}, 3)
		var wg sync.WaitGroup
		for i := range calls {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int) {
				defer wg.Done()
				defer func() { <-sem }()
				results[i] = a.executeOne(ctx, ch, sessionID, calls[i], tctx, ev)
			}(i)
		}
		wg.Wait()
	} else {
		for i := range calls {
			results[i] = a.executeOne(ctx, ch, sessionID, calls[i], tctx, ev)
		}
	}
	return results
}

func (a *Agent) executeOne(ctx context.Context, ch chan<- schema.AgentEvent, sessionID string, call schema.ToolCallData, tctx *tools.Context, ev func(schema.AgentEvent)) execResult {
	argsMap, _ := call.Args.(map[string]any)
	ev(schema.AgentEvent{Type: "tool_start", Tool: call.Tool, CallID: call.CallID, Args: call.Args})

	if !a.isToolAllowed(call.Tool) {
		out := fmt.Sprintf("[permission denied]: tool %q not in session allowed tools", call.Tool)
		ev(schema.AgentEvent{Type: "tool_result", Tool: call.Tool, CallID: call.CallID, Output: out, IsError: true})
		return execResult{callID: call.CallID, tool: call.Tool, output: out, isError: true, denied: true, finishPermDenied: true, failClass: "permission_denial", failSig: out}
	}

	// PreToolUse hook may block.
	pre := hookDispatch(ctx, a, hooks.PreToolUse, hooks.Payload{Event: string(hooks.PreToolUse), ToolName: call.Tool, SessionID: sessionID, Args: argsMap})
	if pre != nil && pre.Blocked {
		out := "[PreToolUse Hook Blocked]: " + pre.Reason
		ev(schema.AgentEvent{Type: "tool_result", Tool: call.Tool, CallID: call.CallID, Output: out, IsError: true})
		return execResult{callID: call.CallID, tool: call.Tool, output: out, isError: true, failClass: "hook_block", failSig: out}
	}
	var notes []string
	if pre != nil {
		notes = appendNote(notes, hookNote(hooks.PreToolUse, call.Tool, "output", pre.Context))
	}

	// Permission evaluation (AskFn inside the engine is serialized via
	// the wrapped AskFn; an interactive denial cancels the rest of the round,
	// whereas plan mode blocks mutating tools without canceling allowed read-only calls).
	var allowedPaths []string
	if a.opts.Perm != nil {
		if a.roundDeniedLocked() {
			out := "[permission denied]: another call in this round was denied"
			ev(schema.AgentEvent{Type: "tool_result", Tool: call.Tool, CallID: call.CallID, Output: out, IsError: true})
			return execResult{callID: call.CallID, tool: call.Tool, output: out, isError: true, denied: true, failClass: "plan_mode_denial", failSig: out, hookNotes: notes}
		}
		d := a.opts.Perm.Evaluate(permissions.ToolCall{Tool: call.Tool, Args: argsMap}, previewFor(call))
		if d.Tier == permissions.TierDeny || d.Tier == permissions.TierAsk {
			cls := "permission_denial"
			if a.isPlanMode() {
				cls = "plan_mode_denial"
			} else {
				a.setRoundDenied()
			}
			out := "[permission denied]: " + d.Reason
			ev(schema.AgentEvent{Type: "tool_result", Tool: call.Tool, CallID: call.CallID, Output: out, IsError: true})
			return execResult{callID: call.CallID, tool: call.Tool, output: out, isError: true, denied: true, finishPermDenied: true, failClass: cls, failSig: out, hookNotes: notes}
		}
		allowedPaths = d.AllowedPaths
	}

	res := a.runTool(ctx, tctx, call, allowedPaths)

	// PostToolUse hook cannot undo the call. Its output, or a blocking hook's
	// reason (exit 2 / "decision":"block"), is passed to the model with the
	// result, as Claude Code does.
	if post := hookDispatch(ctx, a, hooks.PostToolUse, hooks.Payload{Event: string(hooks.PostToolUse), ToolName: call.Tool, SessionID: sessionID, Args: argsMap,
		Output: map[string]any{"output": res.Output, "is_error": res.IsErr}}); post != nil {
		if post.Blocked {
			notes = appendNote(notes, hookNote(hooks.PostToolUse, call.Tool, "feedback", post.Reason))
		} else {
			notes = appendNote(notes, hookNote(hooks.PostToolUse, call.Tool, "output", post.Context))
		}
	}

	ev(schema.AgentEvent{Type: "tool_result", Tool: call.Tool, CallID: call.CallID, Output: res.Output, IsError: res.IsErr})
	var failClass, failSig string
	if res.IsErr {
		if call.InvalidArgs != "" {
			failClass = "invalid_tool_args"
			failSig = "invalid_json_args:" + strings.ToLower(call.Tool)
		} else {
			failClass = "tool_error"
			failSig = res.Output
		}
	}
	return execResult{callID: call.CallID, tool: call.Tool, output: res.Output, isError: res.IsErr, failClass: failClass, failSig: failSig, attachments: res.Attachments, hookNotes: notes}
}

func appendNote(notes []string, note string) []string {
	if note == "" {
		return notes
	}
	return append(notes, note)
}

func previewFor(call schema.ToolCallData) string {
	if m, ok := call.Args.(map[string]any); ok {
		return tools.Preview(call.Tool, m)
	}
	return ""
}

func (a *Agent) runTool(ctx context.Context, tctx *tools.Context, call schema.ToolCallData, allowedPaths []string) tools.Result {
	raw := ""
	if call.InvalidArgs != "" {
		raw = call.InvalidArgs
	} else if call.Args != nil {
		if b, err := json.Marshal(call.Args); err == nil {
			raw = string(b)
		}
	}

	if call.InvalidArgs != "" {
		return tools.Result{
			IsErr:  true,
			Output: "invalid JSON arguments for " + call.Tool + " (emit one valid JSON object per tool call): " + call.InvalidArgs,
		}
	}

	// Lazy-load subtree memory for path-like args.
	if m, ok := call.Args.(map[string]any); ok {
		if p, ok := m["path"].(string); ok && p != "" {
			a.touchFile(tctx.SessionID, p)
		}
	}
	return a.opts.Registry.RunWithAllowedPaths(tctx, call.Tool, raw, allowedPaths)
}

// subtreeMarker opens each memory file section rendered by afercontext.Render
// for Source "subtree"; deliveredSubtrees uses it to find files already sent.
const subtreeMarker = "<!-- subtree: "

// touchFile records the subtree memory (AFFER.md/CLAUDE.md between the
// project root and path) for delivery with the session's next tool results.
func (a *Agent) touchFile(sessionID, path string) {
	if path == "" {
		return
	}
	a.mu.Lock()
	st := a.stateLocked(sessionID)
	if st.touchedPaths == nil {
		st.touchedPaths = map[string]bool{}
	}
	st.touchedPaths[path] = true
	a.mu.Unlock()

	if a.opts.SubtreeLoader == nil {
		return
	}
	files := a.opts.SubtreeLoader(a.opts.ProjectDir, path)
	if len(files) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st = a.stateLocked(sessionID)
	if st.subtrees == nil {
		st.subtrees = map[string]afercontext.MemoryFile{}
	}
	for _, f := range files {
		if key := memoryKey(f.Path); key != "" {
			if _, ok := st.subtrees[key]; !ok {
				st.subtrees[key] = f
			}
		}
	}
}

func (a *Agent) recentFiles(sessionID string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.sessions[sessionID]
	if st == nil || len(st.touchedPaths) == 0 {
		return nil
	}
	out := make([]string, 0, len(st.touchedPaths))
	for p := range st.touchedPaths {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// subtreeContext renders the subtree memory discovered since the last call
// that is not already in history or root memory, then clears the pending
// set. history is the request history (messages since the last compaction),
// so memory a compaction dropped is delivered again on the next touch.
func (a *Agent) subtreeContext(sessionID string, history []schema.Message, rootMemory map[string]bool, budget int) string {
	a.mu.Lock()
	st := a.stateLocked(sessionID)
	pending := st.subtrees
	st.subtrees = nil
	a.mu.Unlock()
	if len(pending) == 0 {
		return ""
	}
	delivered := deliveredSubtrees(history)
	var files []afercontext.MemoryFile
	for key, f := range pending {
		if !delivered[key] && !rootMemory[key] && strings.TrimSpace(f.Content) != "" {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return ""
	}
	// Root-most first, then by path: parallel tool calls touch files in any
	// order, but the stored text must not depend on it.
	sort.Slice(files, func(i, j int) bool {
		di, dj := pathDepth(files[i].Path), pathDepth(files[j].Path)
		if di != dj {
			return di < dj
		}
		return files[i].Path < files[j].Path
	})
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Path
		files[i].Source = "subtree"
	}
	a.publish("agent", "loaded subtree memory: "+strings.Join(names, ", "))
	return "[Directory instructions: memory files for directories the tools above touched. Follow them for work in those directories.]\n\n" +
		afercontext.Render(files, budget)
}

// deliveredSubtrees returns the memory keys of subtree files already present
// in history's context parts.
func deliveredSubtrees(history []schema.Message) map[string]bool {
	out := map[string]bool{}
	for _, m := range history {
		if m.Role != schema.RoleUser {
			continue
		}
		for _, p := range m.Parts {
			if p.Type != schema.PartContext || !strings.Contains(p.Text, subtreeMarker) {
				continue
			}
			for _, line := range strings.Split(p.Text, "\n") {
				if rest, ok := strings.CutPrefix(line, subtreeMarker); ok {
					if path, ok := strings.CutSuffix(strings.TrimRight(rest, "\r"), " -->"); ok {
						out[memoryKey(path)] = true
					}
				}
			}
		}
	}
	return out
}

// memoryKey normalizes a memory file path for de-duplication; Windows paths
// are case-insensitive.
func memoryKey(p string) string {
	if p == "" {
		return ""
	}
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

func pathDepth(p string) int {
	return strings.Count(filepath.ToSlash(p), "/")
}

// --- round-denied coordination (serialized with AskFn) ---

func (a *Agent) setRoundDenied() {
	a.permMu.Lock()
	a.roundDenied = true
	a.permMu.Unlock()
}

func (a *Agent) roundDeniedLocked() bool {
	a.permMu.Lock()
	defer a.permMu.Unlock()
	return a.roundDenied
}

func (a *Agent) resetRoundDenied() {
	a.permMu.Lock()
	a.roundDenied = false
	a.permMu.Unlock()
}

// --- think-tag extraction ---

var thinkTagNames = []string{"think", "thinking", "thought"}

// thinkTagRes are precompiled per tag name. Go RE2 has no backreferences,
// so each pattern matches one literal tag name for both open and close.
var thinkTagRes = func() []*regexp.Regexp {
	res := make([]*regexp.Regexp, len(thinkTagNames))
	for i, name := range thinkTagNames {
		res[i] = regexp.MustCompile(`(?s)<` + name + `>(.*?)</` + name + `>`)
	}
	return res
}()

// extractThinking pulls closed <think>/<thinking>/<thought> blocks out
// of text into reasoning parts, but only outside fenced code blocks.
// Unclosed tags are left in the text.
func extractThinking(text string) (string, []string) {
	fences := fenceIntervals(text)
	type span struct {
		start, end int
		body       string
	}
	var spans []span
	for _, re := range thinkTagRes {
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			if inAny(fences, m[0]) {
				continue // inside a code fence: keep verbatim
			}
			spans = append(spans, span{m[0], m[1], strings.TrimSpace(text[m[2]:m[3]])})
		}
	}
	if len(spans) == 0 {
		return text, nil
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	var reasoning []string
	var b strings.Builder
	last := 0
	for _, s := range spans {
		if s.start < last {
			continue
		}
		reasoning = append(reasoning, s.body)
		b.WriteString(text[last:s.start])
		last = s.end
	}
	b.WriteString(text[last:])
	return strings.TrimSpace(b.String()), reasoning
}

// fenceIntervals returns byte ranges of ``` fenced code blocks.
func fenceIntervals(text string) [][2]int {
	var out [][2]int
	var start = -1
	offset := 0
	for _, line := range strings.SplitAfter(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if start < 0 {
				start = offset
			} else {
				out = append(out, [2]int{start, offset + len(line)})
				start = -1
			}
		}
		offset += len(line)
	}
	if start >= 0 {
		out = append(out, [2]int{start, len(text)})
	}
	return out
}

func inAny(ranges [][2]int, pos int) bool {
	for _, r := range ranges {
		if pos >= r[0] && pos < r[1] {
			return true
		}
	}
	return false
}

// --- title generation ---

// GenerateTitle produces a short conversation title from the first user
// prompt using the title model's own provider (resolved separately via
// factory), with a 3-second deadline. Returns "" on any failure.
func GenerateTitle(ctx context.Context, factory func(modelRef string) (ai.Provider, schema.ModelPrice, error), model, firstPrompt string) string {
	if factory == nil || model == "" || strings.TrimSpace(firstPrompt) == "" {
		return ""
	}
	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	provider, _, err := factory(model)
	if err != nil {
		return ""
	}
	defer provider.Close()
	providerName, modelID := ai.ParseModelRef(model)
	if modelID == "" {
		return ""
	}
	_ = providerName
	stream, err := provider.Chat(tctx, ai.ChatRequest{
		Model:  modelID,
		System: "You generate concise chat session titles. Reply with the title only: max 6 words, no quotes, no punctuation at the end.",
		Messages: []schema.Message{{
			ID: newID("msg"), Role: schema.RoleUser, TimeCreated: time.Now().UnixMilli(),
			Parts: []schema.Part{{ID: newID("part"), Type: schema.PartText, Text: firstPrompt}},
		}},
		MaxTokens: 32,
	})
	if err != nil {
		return ""
	}
	var b strings.Builder
	for ae := range stream {
		if ae.Type == "text_delta" {
			b.WriteString(ae.Text)
		}
	}
	title := strings.TrimSpace(b.String())
	title = strings.Trim(title, "\"'` \t\n.")
	title = strings.ReplaceAll(title, "\n", " ")
	if len(title) > 80 {
		title = title[:80]
	}
	return title
}
