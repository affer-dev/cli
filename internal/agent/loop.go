package agent

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/skills"
	storepkg "github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/telemetry"
	"github.com/affer-dev/affer/internal/tools"
)

// sessionRunState carries transient state across rounds within a single
// RunSession invocation.
type sessionRunState struct {
	opts           Options
	ch             chan<- schema.AgentEvent
	ev             func(schema.AgentEvent)
	sessionID      string
	turnID         string
	provider       ai.Provider
	price          schema.ModelPrice
	spec           *harness.Spec
	harnessVersion string
	permModeStr    string
	tctx           *tools.Context
	maxTokens      int
	memBudget      int
	effMapBudget   int
	localHint      string
	compactRatio   float64
	modelID        string
	cwd            *string

	histMsgs               []schema.Message
	histCount              int64
	memText                string
	repoMapText            string
	rootMemory             map[string]bool
	memoryLoaded           bool
	repoMapLoaded          bool
	cachedSystem           string
	cachedTools            []ai.ToolDef
	cachedPromptReady      bool
	cachedPlanMode         bool
	cachedDeferredCount    int
	recoveryLevel          int
	turnLimitStreak        int
	invalidRounds          int
	contextTokens          int64
	calibrator             compact.TokenCalibrator
	summaryID              string
	lastErrTool            string
	errToolStreak          int
	lastFailKey            string
	sameFailStreak         int
	stopHookActive         bool
	maxTokensContinuations int

	turnInTok      int64
	turnOutTok     int64
	turnCacheTok   int64
	turnCostUSD    float64
	turnRounds     int
	turnToolCalls  int
	turnToolErrors int
	turnStatus     string
	finalReason    string

	roundDeniedMu sync.Mutex
	roundDenied   bool

	editMu             sync.Mutex
	editedFiles        map[string]struct{}
	editGen            uint64
	verifiedAfterEdit  bool
	verifyGateAttempts int

	initialPrompt   string
	readOnlyStreak  int
	scopeGuardFired bool

	reloadHistory func()
}

func (st *sessionRunState) recordEditedFile(path string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	clean := filepath.Clean(path)
	st.editMu.Lock()
	if st.editedFiles == nil {
		st.editedFiles = map[string]struct{}{}
	}
	st.editedFiles[clean] = struct{}{}
	st.editGen++
	st.verifiedAfterEdit = false
	st.editMu.Unlock()
}

func (st *sessionRunState) removeEditedFile(path string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	clean := filepath.Clean(path)
	st.editMu.Lock()
	delete(st.editedFiles, clean)
	st.editGen++
	st.editMu.Unlock()
}

func fileContentHash(projectDir, p string) ([32]byte, bool) {
	full := p
	if !filepath.IsAbs(full) && strings.TrimSpace(projectDir) != "" {
		full = filepath.Join(projectDir, full)
	}
	info, err := os.Stat(full)
	if err != nil || !info.Mode().IsRegular() {
		return [32]byte{}, false
	}
	f, err := os.Open(full)
	if err != nil {
		return [32]byte{}, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return [32]byte{}, false
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [32]byte{}, false
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, true
}

func (st *sessionRunState) verificationSnapshot(projectDir string) (uint64, map[string][32]byte) {
	st.editMu.Lock()
	gen := st.editGen
	paths := make([]string, 0, len(st.editedFiles))
	for p := range st.editedFiles {
		paths = append(paths, p)
	}
	st.editMu.Unlock()
	if len(paths) == 0 {
		return gen, nil
	}
	hashes := make(map[string][32]byte, len(paths))
	for _, p := range paths {
		if sum, ok := fileContentHash(projectDir, p); ok {
			hashes[p] = sum
		}
	}
	return gen, hashes
}

func (st *sessionRunState) markVerifiedIfFresh(projectDir string, startGen uint64, startHashes map[string][32]byte) bool {
	st.editMu.Lock()
	if len(st.editedFiles) == 0 {
		st.editMu.Unlock()
		return true
	}
	if st.editGen != startGen {
		st.editMu.Unlock()
		return false
	}
	paths := make([]string, 0, len(st.editedFiles))
	for p := range st.editedFiles {
		paths = append(paths, p)
	}
	st.editMu.Unlock()

	for _, p := range paths {
		before, hadBefore := startHashes[p]
		now, hasNow := fileContentHash(projectDir, p)
		if !hadBefore || !hasNow || now != before {
			return false
		}
	}

	st.editMu.Lock()
	if st.editGen != startGen {
		st.editMu.Unlock()
		return false
	}
	st.verifiedAfterEdit = true
	st.editMu.Unlock()
	return true
}

func (st *sessionRunState) editedFilesSnapshot() ([]string, bool) {
	st.editMu.Lock()
	defer st.editMu.Unlock()
	if len(st.editedFiles) == 0 {
		return nil, st.verifiedAfterEdit
	}
	out := make([]string, 0, len(st.editedFiles))
	for p := range st.editedFiles {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, st.verifiedAfterEdit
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

func (a *Agent) run(ctx context.Context, ch chan<- schema.AgentEvent, sessionID, prompt string, attachments []schema.AttachmentData) {
	a.mu.Lock()
	opts := a.opts
	a.mu.Unlock()
	store := opts.Store
	now := time.Now().UnixMilli()

	ev := func(e schema.AgentEvent) { e.SessionID = sessionID; a.emit(ch, e) }

	if opts.Hooks.ResolveProvider == nil {
		msg := "agent: no ResolveProvider hook configured"
		ev(schema.AgentEvent{Type: "error", Message: msg})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: msg})
		return
	}
	provider, price, err := opts.Hooks.ResolveProvider(opts.Model)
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

	st := &sessionRunState{
		opts:           opts,
		ch:             ch,
		ev:             ev,
		sessionID:      sessionID,
		turnID:         newUUIDv7(),
		provider:       provider,
		price:          price,
		spec:           spec,
		harnessVersion: harnessVersion,
		permModeStr:    permModeStr,
		initialPrompt:  truncatePromptPreview(prompt, 240),
		turnStatus:     "error",
		finalReason:    string(schema.CompleteError),
	}

	var dynTools []string
	for _, td := range a.toolDefs() {
		dynTools = append(dynTools, td.Name)
	}
	_ = store.BeginTurnWithContext(sessionID, storepkg.TurnOptions{
		TurnID:         st.turnID,
		UserInput:      prompt,
		Model:          opts.Model,
		Cwd:            opts.ProjectDir,
		HarnessVersion: harnessVersion,
		DynamicTools:   dynTools,
	})
	defer func() {
		if ctx.Err() != nil {
			st.turnStatus = "aborted"
		}
		_ = store.CompleteTurn(sessionID, st.turnID, st.turnStatus)
		if opts.Telemetry != nil {
			telStatus := st.finalReason
			if ctx.Err() != nil {
				telStatus = string(schema.CompleteAborted)
			}
			opts.Telemetry.RecordTurnUsage(telemetry.TurnUsageInput{
				SessionKind:    opts.SessionKind,
				Ephemeral:      opts.Ephemeral,
				ModelRef:       opts.Model,
				HarnessVersion: harnessVersion,
				PermissionMode: permModeStr,
				InputTokens:    st.turnInTok,
				OutputTokens:   st.turnOutTok,
				CacheTokens:    st.turnCacheTok,
				CostUSD:        st.turnCostUSD,
				DurationMs:     time.Since(turnStart).Milliseconds(),
				Rounds:         st.turnRounds,
				ToolCalls:      st.turnToolCalls,
				ToolErrors:     st.turnToolErrors,
				TurnStatus:     telStatus,
			})
		}
	}()

	st.maxTokens = opts.MaxTokens
	if st.maxTokens <= 0 {
		st.maxTokens = price.DefaultMaxTokens
		if st.maxTokens <= 0 {
			st.maxTokens = 131072
		}
	}
	st.memBudget = afercontext.ComputeContextBudget(price.ContextWindow, st.maxTokens)

	modelProv, modelID := ai.ParseModelRef(opts.Model)
	if modelID == "" {
		modelID = opts.Model
	}
	st.modelID = modelID
	st.effMapBudget = opts.MapBudget
	st.compactRatio = compact.AUTO_COMPACT_THRESHOLD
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
		st.effMapBudget = local.AdaptMapBudget(activeLocalProfile.ContextWindow, opts.MapBudget)
		st.localHint = local.PromptHint(*activeLocalProfile)
		if activeLocalProfile.CompactThresholdRatio > 0 && activeLocalProfile.CompactThresholdRatio < st.compactRatio {
			st.compactRatio = activeLocalProfile.CompactThresholdRatio
		}
	}

	// Overlap turn-1 runtime context (git status) with root memory loading and
	// initial repo-map indexing so cold startup hides subprocess latency.
	cwd := a.cwdFor(sessionID)
	st.cwd = cwd
	cwdVal := *cwd
	needMem := opts.Hooks.MemoryLoader != nil
	needMap := st.effMapBudget > 0 && strings.TrimSpace(opts.ProjectDir) != ""
	var (
		startupWG      sync.WaitGroup
		runtimeCtxText string
		memText        string
		rootMemory     map[string]bool
		repoMapText    string
	)
	if needMem {
		startupWG.Add(1)
		go func() {
			defer startupWG.Done()
			if files, merr := opts.Hooks.MemoryLoader(opts.ProjectDir); merr == nil {
				memText = afercontext.Render(files, st.memBudget)
				rootMemory = make(map[string]bool, len(files))
				for _, f := range files {
					rootMemory[memoryKey(f.Path)] = true
				}
			}
		}()
	}
	if needMap {
		recent := a.recentFiles(sessionID)
		startupWG.Add(1)
		go func() {
			defer startupWG.Done()
			if rm, rerr := repoindex.Build(ctx, repoindex.Options{
				Root:         opts.ProjectDir,
				DataDir:      opts.DataDir,
				BudgetTokens: st.effMapBudget,
				RecentFiles:  recent,
			}); rerr == nil {
				repoMapText = rm.Rendered
			}
		}()
	}
	runtimeCtxText = harness.RuntimeContext(ctx, opts.ProjectDir, cwdVal)
	startupWG.Wait()
	if needMem {
		st.memText = memText
		st.rootMemory = rootMemory
		st.memoryLoaded = true
	}
	if needMap {
		st.repoMapText = repoMapText
		st.repoMapLoaded = true
	}

	// Persist the user message: prompt text, this turn's runtime context, hook
	// output, then attachments.
	parts := []schema.Part{{ID: newID("part"), Type: schema.PartText, Text: prompt}}
	parts = append(parts, schema.Part{ID: newID("part"), Type: schema.PartContext,
		Text: runtimeCtxText})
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

	// Title generation runs asynchronously (separate resolution; never reuses
	// the primary provider unless the refs are identical) and never blocks
	// turn completion. Agent.Close cancels and drains any in-flight task.
	if opts.TitleModel != "" && opts.Hooks.ResolveProvider != nil {
		if sess, err := store.GetSession(sessionID); err == nil && sess.Title == "" {
			resolveProvider := opts.Hooks.ResolveProvider
			titleModel := opts.TitleModel
			a.startBackground(func(bgCtx context.Context) {
				titleCtx, cancel := context.WithTimeout(bgCtx, 15*time.Second)
				defer cancel()
				title := GenerateTitle(titleCtx, resolveProvider, titleModel, prompt)
				if title != "" && bgCtx.Err() == nil {
					_ = store.SetTitle(sessionID, title, time.Now().UnixMilli())
				}
			})
		}
	}

	st.tctx = a.buildToolContext(ctx, st)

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
	st.histMsgs = histMsgs
	st.histCount, _ = store.MessageCount(sessionID)
	if sess, serr := store.GetSession(sessionID); serr == nil {
		st.summaryID = sess.SummaryMessageID
	}
	st.reloadHistory = func() {
		if msgs, herr := store.History(sessionID, false); herr == nil {
			st.histMsgs = msgs
		}
		st.histCount, _ = store.MessageCount(sessionID)
		if sess, serr := store.GetSession(sessionID); serr == nil {
			st.summaryID = sess.SummaryMessageID
		}
	}

	for round := 1; round <= opts.MaxRounds; round++ {
		if !a.runTurn(ctx, st, round) {
			return
		}
		// Recovery retries the rejected round and has its own bounded budget.
		// Keep that retry available even when rejection hit the final round.
		if st.recoveryLevel > 0 || st.turnLimitStreak > 0 {
			round--
		}
	}

	// Max rounds exhausted.
	st.turnStatus = "error"
	st.finalReason = string(schema.CompleteMaxRounds)
	ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteMaxRounds,
		Message: fmt.Sprintf("stopped after %d model rounds; the task may be incomplete. Continue the session to resume.", opts.MaxRounds)})
}

func (a *Agent) buildToolContext(ctx context.Context, st *sessionRunState) *tools.Context {
	opts := st.opts
	tctx := &tools.Context{
		SupportsImages:    st.price.SupportsAttachments,
		ExecutionContext:  ctx,
		OutputDir:         tools.DefaultOutputDir(),
		Root:              opts.ProjectDir,
		SessionID:         st.sessionID,
		Cwd:               st.cwd,
		Ask:               opts.Hooks.Ask,
		Diagnostics:       opts.Hooks.Diagnostics,
		OnBeforeFileWrite: opts.Hooks.OnBeforeFileWrite,
		OnFileWrite: func(sessionID, path string) {
			st.recordEditedFile(path)
			if opts.Hooks.OnFileWrite != nil {
				opts.Hooks.OnFileWrite(sessionID, path)
			}
		},
		OnFileTouch: func(p string) { a.touchFile(st.sessionID, p) },
		Todos: func(todosJSON string) error {
			return opts.Store.SetSessionTodos(st.sessionID, todosJSON)
		},
		CheckRedirect: func(targetURL string) error {
			if opts.Perm == nil {
				return nil
			}
			return opts.Perm.CheckFetchRedirect(targetURL)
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
		Stderr:               a.opts.Stderr,
		OnSandboxEvent: func(level, source, message string) {
			if a.opts.Bus == nil {
				return
			}
			a.opts.Bus.Publish(eventbus.Event{Level: level, Source: source, Message: message})
		},
		DataDir:   opts.DataDir,
		MapBudget: st.effMapBudget,
		Offline:   opts.Offline,
		RecentFilesFn: func() []string {
			return a.recentFiles(st.sessionID)
		},
		Skills: func() []skills.Skill {
			return append([]skills.Skill(nil), opts.Skills...)
		},
		Shells: a.shells,
	}
	if opts.Perm != nil {
		tctx.AdditionalDirs = opts.Perm.AdditionalDirsList()
		tctx.CheckRedirect = opts.Perm.CheckFetchRedirect
		tctx.CanReadPath = opts.Perm.ReadPathAllowed
		tctx.ReadPolicy = opts.Perm.CompileReadPolicy()
	}
	if !opts.IsSubagent {
		if opts.Hooks.TaskWithContext != nil {
			tctx.Task = func(req tools.TaskRequest) (string, error) {
				return opts.Hooks.TaskWithContext(ctx, st.sessionID, st.turnID, req)
			}
		} else if opts.Hooks.TaskWithParent != nil {
			tctx.Task = func(req tools.TaskRequest) (string, error) {
				return opts.Hooks.TaskWithParent(st.sessionID, st.turnID, req)
			}
		} else {
			tctx.Task = opts.Hooks.Task
		}
	}
	return tctx
}

func truncatePromptPreview(prompt string, maxBytes int) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(prompt)), " ")
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + "..."
}

func effectiveStagnationThreshold(configured int) int {
	if configured < 0 {
		return 0
	}
	if configured == 0 {
		return DefaultStagnationThreshold
	}
	return configured
}
