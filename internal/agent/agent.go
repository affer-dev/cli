// Package agent implements the core agent loop: session lifecycle,
// streaming rounds, tool execution with parallel read-only batches,
// permission/hook integration, auto-compaction and title generation.
package agent

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/compact"
	afercontext "github.com/affer-dev/affer/internal/context"
	"github.com/affer-dev/affer/internal/eventbus"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/hooks"
	"github.com/affer-dev/affer/internal/local"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/sandbox"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/skills"
	storepkg "github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/telemetry"
	"github.com/affer-dev/affer/internal/tools"
	"github.com/google/uuid"
)

// DefaultMaxRounds is the default per-turn model-call limit.
const DefaultMaxRounds = 100

// DefaultStagnationThreshold is the default number of consecutive read-only
// tool rounds before the scope/stagnation guard injects a course-correction
// reminder.
const DefaultStagnationThreshold = 8

// Hooks bundles all optional runtime callbacks injected into an Agent.
// Every callback field has a documented nil-safe default so CLI, TUI, HTTP
// server, and tests can populate only what they use without nil-pointer guards
// at callers.
type Hooks struct {
	// HarnessLoader resolves the live Tier-1 harness spec per turn; nil falls
	// back to Options.Harness (or harness.DefaultSpec when both are nil).
	HarnessLoader func() *harness.Spec
	// ResolveProvider builds an AI provider for a model ref; when nil, RunSession
	// emits a clean error event instead of panicking.
	ResolveProvider func(modelRef string) (ai.Provider, schema.ModelPrice, error)
	// MemoryLoader loads root project memory files; nil skips root memory injection.
	MemoryLoader func(root string) ([]afercontext.MemoryFile, error)
	// SubtreeLoader lazily loads subtree memory when a path is touched; nil is a no-op.
	SubtreeLoader func(root, touchedPath string) []afercontext.MemoryFile
	// CompactSummarizer summarizes transcripts during compaction; nil falls back
	// to empty summary recovery on overflow and skips threshold auto-compaction.
	CompactSummarizer compact.Summarizer
	// Ask prompts the user interactively for the ask tool; nil leaves ask
	// unavailable (headless error result).
	Ask func(questions []tools.AskQuestion) ([]tools.AskAnswer, error)
	// AskPermission evaluates interactive permission prompts; nil lets Perm decide
	// solely from static rules without prompting.
	AskPermission func(call permissions.ToolCall, preview string) (permissions.Tier, error)
	// Diagnostics collects post-edit LSP diagnostics; nil disables diagnostics.
	Diagnostics func(path string) (string, error)
	// Task spawns a subagent when TaskWithContext and TaskWithParent are nil;
	// leaving all three nil disables the task tool.
	Task func(req tools.TaskRequest) (string, error)
	// TaskWithParent spawns a subagent with parent session and turn lineage;
	// falls back to Task when nil.
	TaskWithParent func(parentSessionID, parentTurnID string, req tools.TaskRequest) (string, error)
	// TaskWithContext spawns a cancellable subagent scoped to parent context,
	// session, and turn; takes precedence over TaskWithParent and Task.
	TaskWithContext func(ctx context.Context, parentSessionID, parentTurnID string, req tools.TaskRequest) (string, error)
	// OnBeforeFileWrite runs immediately before mutating tools write a file
	// (e.g. pre-edit checkpoint snapshot); nil is a no-op.
	OnBeforeFileWrite func(sessionID, path string)
	// OnFileWrite runs immediately after mutating tools write a file (e.g.
	// checkpoint snapshot / LSP notify); nil is a no-op.
	OnFileWrite func(sessionID, path string)
	// PreCompleteCheck runs before a turn with edited files completes,
	// returning any blocking issues to bounce back to the model; nil runs only
	// DefaultPreCompleteCheck.
	PreCompleteCheck func(ctx context.Context, info PreCompleteInfo) []string
}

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
	Harness    *harness.Spec
	ProjectDir string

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
	Stderr               io.Writer

	Store      *storepkg.Store
	Bus        *eventbus.Bus
	ShellHooks []hooks.Hook
	Perm       *permissions.Engine
	Registry   *tools.Registry
	Hooks      Hooks

	// DataDir caches per-workspace artifacts (e.g. repo-map index).
	DataDir string
	// MapBudget sets the system-prompt repo-map token budget (<= 0 omits auto-injection).
	MapBudget int
	// Offline blocks remote network tools (fetch, web_search) and remote calls.
	Offline bool
	// LocalProfile optionally overrides capability profile adaptation for local runtimes.
	LocalProfile *local.CapabilityProfile

	// Skills are the SKILL.md modules available to the skill tool this run.
	Skills []skills.Skill

	AutoCompact bool
	IsSubagent  bool
	// SessionAllowedTools restricts exposed tools; empty = all.
	SessionAllowedTools []string

	// Shells shares background shells across sessions; optional.
	Shells *tools.ShellTable
	// Telemetry records sanitized turn, provider, and failure signals; optional.
	Telemetry *telemetry.Recorder
	// SessionKind labels telemetry turns ("tui", "run", "serve", "subagent").
	SessionKind string
	// Ephemeral marks ephemeral sessions in telemetry records.
	Ephemeral bool

	// DisableVerifyGate disables the pre-completion review gate on edited files.
	DisableVerifyGate bool
	// MaxVerifyGateAttempts caps pre-completion review gate bounces per turn
	// (<= 0 defaults to DefaultMaxVerifyGateAttempts).
	MaxVerifyGateAttempts int

	// StagnationThreshold sets how many consecutive read-only tool rounds
	// trigger the scope/stagnation guard (0 uses DefaultStagnationThreshold;
	// negative disables).
	StagnationThreshold int
}

// Agent runs agent sessions.
type Agent struct {
	opts   Options
	shells *tools.ShellTable
	permMu sync.Mutex // serializes interactive AskPermission prompts
	mu     sync.Mutex
	active map[string]bool
	// sessions holds per-session state. One Agent serves many sessions (TUI,
	// server), so nothing discovered in one session may leak into another.
	sessions map[string]*sessionState

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup
	closed   bool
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
	bgCtx, bgCancel := context.WithCancel(context.Background())
	a := &Agent{
		opts:     opts,
		active:   map[string]bool{},
		sessions: map[string]*sessionState{},
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
	}
	// Shells is auto-initialized if nil so background shells persist across calls.
	if opts.Shells != nil {
		a.shells = opts.Shells
	} else {
		a.shells = tools.NewShellTable()
	}
	return a
}

// SetSkills replaces the SKILL.md modules exposed to the skill tool. Called
// after /reload so a newly installed skill is usable without restarting.
func (a *Agent) SetSkills(list []skills.Skill) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.opts.Skills = append([]skills.Skill(nil), list...)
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
	if opts.Hooks.HarnessLoader != nil {
		if spec := opts.Hooks.HarnessLoader(); spec != nil {
			return spec
		}
	}
	return opts.Harness
}

func (a *Agent) emit(ch chan<- schema.AgentEvent, ev schema.AgentEvent) {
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

// startBackground launches an asynchronous helper task (such as session title
// generation) tracked by the Agent's lifecycle WaitGroup. Returns false if the
// Agent has already been closed.
func (a *Agent) startBackground(fn func(ctx context.Context)) bool {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return false
	}
	a.bgWG.Add(1)
	bgCtx := a.bgCtx
	a.mu.Unlock()

	go func() {
		defer a.bgWG.Done()
		fn(bgCtx)
	}()
	return true
}

// WaitBackground waits until all asynchronous background tasks (such as title
// generation) finish or ctx expires.
func (a *Agent) WaitBackground(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		a.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close cancels any in-flight background tasks (such as async title
// generation) and waits for them to exit cleanly.
func (a *Agent) Close() {
	a.mu.Lock()
	if !a.closed {
		a.closed = true
		if a.bgCancel != nil {
			a.bgCancel()
		}
	}
	a.mu.Unlock()
	a.bgWG.Wait()
}
