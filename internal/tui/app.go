package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/agent"
	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/checkpoint"
	"github.com/affer-dev/affer/internal/commands"
	"github.com/affer-dev/affer/internal/compact"
	"github.com/affer-dev/affer/internal/config"
	afercontext "github.com/affer-dev/affer/internal/context"
	"github.com/affer-dev/affer/internal/eventbus"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/hooks"
	"github.com/affer-dev/affer/internal/local"
	"github.com/affer-dev/affer/internal/lsp"
	"github.com/affer-dev/affer/internal/mcp"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/skills"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/subagents"
	"github.com/affer-dev/affer/internal/telemetry"
	"github.com/affer-dev/affer/internal/tools"
	"github.com/google/uuid"
)

// Options carries everything the CLI wiring passes to RunInteractive.
type Options struct {
	ShowSessionPicker bool
	ModelOverride     string
	// Config is a loaded configuration; nil loads the default layered
	// config from the current directory.
	Config *config.Config
	// DataDir overrides the data directory (state.db parent).
	DataDir string
	// SessionID resumes this session; empty creates a new one.
	SessionID string
	// InitialPrompt is submitted automatically after startup.
	InitialPrompt string
	// PipedMode runs headless (stdin not a TTY): run the initial prompt
	// or piped stdin and print the stream instead of starting Bubble Tea.
	PipedMode bool
	// Ephemeral skips disk rollout persistence and cleans up session state on exit.
	Ephemeral bool
}

// App is the live TUI application state; it implements Controller.
type App struct {
	compacting       bool
	expanding        bool
	contextTok       int
	costUnknownNoted bool // "cost unavailable" already shown once in the footer
	Cfg              *config.Config
	Store            *store.Store
	Agent            *agent.Agent
	Theme            Theme
	VM               *ViewModel
	sessionID        string
	Root             string
	Custom           []commands.Command
	Skills           []skills.Skill
	Harness          *harness.Spec

	permEngine *permissions.Engine
	dataDir    string
	bus        *eventbus.Bus
	telemetry  *telemetry.Recorder
	mcpClient  *mcp.Client
	lspMgr     *lsp.Manager
	catalogMu  sync.RWMutex
	catalog    map[string]schema.ModelPrice

	// Input is the current input buffer (TUI).
	Input string

	mu              sync.Mutex
	cancel          context.CancelFunc
	runCtx          context.Context // ctx of the in-flight cancellable work; nil when idle
	running         bool
	exitReq         bool
	ephemeral       bool
	sessionDeferred bool
	rawMode         bool
	hideThinking    bool
	vimMode         bool
	headless        bool
	queuedCount     int
	pendingSubmit   string
	pendingModal    string
	pendingEditor   bool
	pendingBtw      string
	effort          string
	effortDefault   string
	goalText        string
	goalPaused      bool
	loopOn          bool
	loopEvery       time.Duration
	loopNext        time.Time
	loopPrompt      string
	themeName       string
	sessionTitle    string
	modelRef        string
	cost            float64
	pricingUnknown  bool
	inTok           int64
	outTok          int64
	cacheTok        int64
	mcpNames        []string
	resolveProv     func(modelRef string) (ai.Provider, schema.ModelPrice, error)

	// submitAsync, when set (by the Bubble Tea model), routes prompt
	// submission through the event loop; nil runs synchronously.
	submitAsync func(text string)

	// UI request channel: permission prompts and ask-tool questions.
	reqCh     chan uiRequest
	closedCh  chan struct{}
	closeOnce sync.Once
	// Clipboard files from ephemeral sessions are removed on shutdown.
	clipboardEphemeral map[string][]string
}

// uiRequest is a blocking question from the agent/tools to the UI.
type uiRequest struct {
	kind     string // "permission" | "ask"
	call     permissions.ToolCall
	preview  string
	question tools.AskQuestion
	reply    chan uiReply
}

type uiReply struct {
	tier   permissions.Tier
	answer string
	abort  bool
}

// newID generates a prefixed unique id.
func newID(prefix string) string {
	return prefix + "_" + uuid.NewString()
}

// NewApp builds the full runtime stack (store, agent, permissions,
// tools registry, hooks, memory, compact summarizer).
func NewApp(opts Options) (*App, error) {
	cfg := opts.Config
	if cfg == nil {
		loaded, err := config.Load(config.Options{Dir: "."})
		if err != nil {
			return nil, err
		}
		cfg = loaded
	}
	root, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if pr := paths.FindProjectRoot(root); pr != "" {
		root = pr
	}
	dataDir := opts.DataDir
	if dataDir == "" {
		dataDir = cfg.Data.Directory
	}
	if dataDir == "" {
		dataDir = paths.DataDir()
	}
	st, err := store.Open(paths.DefaultDBPath(dataDir))
	if err != nil {
		return nil, err
	}

	app := &App{
		Cfg:       cfg,
		Store:     st,
		VM:        NewViewModel(),
		sessionID: opts.SessionID,
		Root:      root,
		dataDir:   dataDir,
		catalog:   ai.EffectiveCatalog(dataDir),
		bus:       eventbus.NewBus(),
		telemetry: func() *telemetry.Recorder {
			if cfg.Offline {
				return nil
			}
			return telemetry.NewRecorder(&cfg.Telemetry, dataDir, appVersion)
		}(),
		themeName:     cfg.TUI.Theme,
		modelRef:      pickInitialModel(cfg, dataDir, st),
		effort:        cfg.AgentTuning("main").ReasoningEffort,
		effortDefault: cfg.AgentTuning("main").ReasoningEffort,
		ephemeral:     opts.Ephemeral,
		reqCh:         make(chan uiRequest, 8),
		closedCh:      make(chan struct{}),
	}
	if len(app.catalog) == 0 {
		app.catalog = ai.AllBuiltinCatalog()
	}
	if app.telemetry != nil && app.telemetry.NoticePending() {
		app.telemetry.MarkNoticeShown()
		app.VM.AddNotice("telemetry: " + telemetry.DefaultNotice)
	}
	app.Theme = GetTheme(app.themeName)
	if app.themeName == "" {
		app.themeName = config.DefaultTheme
	}
	app.resolveProv = app.providerResolver(dataDir)

	if app.sessionID == "" {
		app.sessionID = store.NewUUIDv7()
	} else if resolved, rerr := st.ResolveSession(app.sessionID, root, true); rerr == nil {
		app.sessionID = resolved.ID
		if resolved.Archived {
			_, _ = st.UnarchiveSession(resolved.ID)
		}
	}
	var loadedSess *schema.Session
	if sess, err := st.GetSession(app.sessionID); err == nil {
		loadedSess = sess
		if sess.Model != "" {
			app.modelRef = sess.Model
		}
		app.inTok, app.outTok, app.cacheTok = sess.PromptTokens, sess.CompletionTokens, sess.CacheReadTokens
		app.contextTok = int(sess.LastInputTokens)
		app.cost = sess.Cost
		app.pricingUnknown = sess.PricingUnknown
		app.sessionTitle = sess.Title
		if msgs, herr := st.History(app.sessionID, false); herr == nil && len(msgs) > 0 {
			app.VM = buildViewModelFromHistory(msgs)
			app.VM.Root = app.Root
			app.VM.InputTokens = sess.PromptTokens
			app.VM.OutputTokens = sess.CompletionTokens
			app.VM.CacheTokens = sess.CacheReadTokens
			app.VM.PricingUnknown = sess.PricingUnknown
		}
	} else {
		// Defer creating the session row until the user actually starts a
		// conversation with a model (prevents saving empty unused sessions).
		app.sessionDeferred = true
	}

	if opts.ModelOverride != "" {
		app.modelRef = opts.ModelOverride
	}
	app.setupPermissions()
	if loadedSess != nil {
		app.restoreSessionPermissions(loadedSess)
	}

	summarizerModel := cfg.SmallModel.String()
	if a, ok := cfg.Agents["summarizer"]; ok && !a.Model.IsZero() {
		summarizerModel = a.Model.String()
	} else if sp, _ := ai.ParseModelRef(summarizerModel); !app.HasProviderAuth(sp) {
		summarizerModel = app.modelRef
	}
	titleModel := cfg.SmallModel.String()
	if a, ok := cfg.Agents["title"]; ok && !a.Model.IsZero() {
		titleModel = a.Model.String()
	} else if tp, _ := ai.ParseModelRef(titleModel); !app.HasProviderAuth(tp) {
		titleModel = ""
	}

	registry := tools.NewRegistry()
	profiles := map[string]string{}
	for _, def := range subagents.LoadAll(filepath.Join(paths.GlobalConfigDir(), "agents"), filepath.Join(root, ".affer", "agents")) {
		profiles[def.Name] = def.Description
	}
	registry.SetTaskProfiles(profiles)
	if len(cfg.MCPServers) > 0 {
		app.mcpClient = connectTUIMCP(cfg, registry)
	}
	if len(cfg.LSP) > 0 {
		app.lspMgr = startTUILSP(root, cfg)
	}

	var diagFn func(string) (string, error)
	var lspWriteFn func(string)
	if app.lspMgr != nil {
		mgr := app.lspMgr
		diagFn = func(p string) (string, error) {
			return mgr.GetDiagnostics(p), nil
		}
		lspWriteFn = func(p string) {
			uri := lsp.PathToURI(p)
			if b, err := os.ReadFile(p); err == nil {
				text, decodeErr := tools.DecodeText(b)
				if decodeErr != nil {
					return
				}
				mgr.DidOpenAll(uri, "", text)
				mgr.DidChangeAll(uri, text)
				mgr.DidSaveAll(uri)
			}
		}
	}
	onWriteFn := func(p string) {
		_, _ = checkpoint.SnapshotAfter(st, app.sessionID, "", p)
		if lspWriteFn != nil {
			lspWriteFn(p)
		}
	}

	app.Harness = harness.LoadForProject(root)
	loadedSkills := skills.Load(filepath.Join(paths.GlobalConfigDir(), "skills"), filepath.Join(root, ".affer", "skills"))
	aopts := agent.Options{
		Model:                app.modelRef,
		TitleModel:           titleModel,
		MaxTokens:            cfg.AgentTuning("main").MaxTokens,
		ReasoningEffort:      cfg.AgentTuning("main").ReasoningEffort,
		ProjectDir:           root,
		ShellPath:            cfg.Shell.Path,
		ShellArgs:            append([]string(nil), cfg.Shell.Args...),
		BannedCommands:       append([]string(nil), cfg.Bash.Banned...),
		BashDefaultTimeoutMs: cfg.Bash.DefaultTimeoutMs,
		BashMaxTimeoutMs:     cfg.Bash.MaxTimeoutMs,
		SandboxMode:          cfg.Sandbox.Mode,
		SandboxAllowNet:      cfg.Sandbox.AllowNetwork,
		SandboxExtraDirs:     append([]string(nil), cfg.Sandbox.ExtraWritable...),
		Stderr:               io.Discard,
		Store:                st,
		Bus:                  app.bus,
		Perm:                 app.permEngine,
		Registry:             registry,
		ShellHooks:           parseConfigHooks(cfg.Hooks),
		DataDir:              dataDir,
		MapBudget:            cfg.MapBudget,
		Offline:              cfg.Offline,
		AutoCompact:          cfg.AutoCompact,
		Skills:               loadedSkills,
		Telemetry:            app.telemetry,
		SessionKind:          "tui",
		Ephemeral:            app.ephemeral,
		Hooks: agent.Hooks{
			HarnessLoader:     app.loadHarness,
			ResolveProvider:   app.resolveProv,
			MemoryLoader:      app.memoryLoader(),
			SubtreeLoader:     afercontext.LoadSubtree,
			CompactSummarizer: app.makeSummarizer(summarizerModel),
			Ask:               app.askFn(),
			AskPermission:     app.askPermissionFn(),
			Diagnostics:       diagFn,
			OnBeforeFileWrite: func(sessionID, p string) {
				_, _ = checkpoint.SnapshotBefore(st, sessionID, "", p)
			},
			OnFileWrite: func(_, p string) {
				onWriteFn(p)
			},
			Task:            app.taskFn(registry),
			TaskWithParent:  app.taskFnWithParent(registry),
			TaskWithContext: app.taskFnWithContext(registry),
		},
	}
	app.Agent = agent.New(aopts)
	app.Custom = commands.Load(filepath.Join(paths.GlobalConfigDir(), "commands"), filepath.Join(root, ".affer", "commands"))
	app.Skills = loadedSkills
	app.mcpNames = listMCPServers(cfg)
	app.refreshQueuedCount()
	return app, nil
}

// Close releases the store, MCP clients, LSP servers, and bus.
func (a *App) Close() {
	a.closeOnce.Do(func() {
		if a.closedCh != nil {
			close(a.closedCh)
		}
		a.Interrupt()
		if a.mcpClient != nil {
			a.mcpClient.Close()
		}
		if a.lspMgr != nil {
			a.lspMgr.Close()
		}
		if a.telemetry != nil {
			a.telemetry.Close()
		}
		if a.bus != nil {
			a.bus.Close()
		}
		if a.Store != nil {
			if a.ephemeral && a.sessionID != "" {
				_ = a.Store.DeleteEphemeralSession(a.sessionID)
			}
			a.Store.Close()
		}
		a.mu.Lock()
		clipboardFiles := a.clipboardEphemeral
		a.clipboardEphemeral = nil
		a.mu.Unlock()
		for _, files := range clipboardFiles {
			for _, path := range files {
				_ = os.Remove(path)
			}
		}
	})
}

func connectTUIMCP(cfg *config.Config, registry *tools.Registry) *mcp.Client {
	cfgs := make([]mcp.ServerConfig, 0, len(cfg.MCPServers))
	for _, name := range listMCPServers(cfg) {
		sc := cfg.MCPServers[name]
		if sc == nil {
			continue
		}
		mc := mcp.ServerConfig{
			Name:      name,
			Transport: sc.Transport,
			Command:   sc.Command,
			Args:      sc.Args,
			Env:       sc.Env,
			URL:       sc.URL,
			Headers:   sc.Headers,
			Disabled:  sc.Disabled,
		}
		if mc.Transport == "" {
			if sc.Command != "" {
				mc.Transport = "stdio"
			} else if sc.URL != "" {
				mc.Transport = "http"
			}
		}
		cfgs = append(cfgs, mc)
	}
	if len(cfgs) == 0 {
		return nil
	}
	c := mcp.NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.ConnectAll(ctx, cfgs, 0)
	mcpTools := c.Tools()
	deferTools := tools.ShouldDeferMCPTools(len(mcpTools))
	for _, t := range mcpTools {
		mt := t
		def := tools.Def{Name: mt.Name, Server: mt.Server, Description: mt.Description, Params: mt.Schema}
		impl := func(tc *tools.Context, args map[string]any) tools.Result {
			cctx, cc := context.WithTimeout(tc.GoContext(), 300*time.Second)
			defer cc()
			callResult, callErr := c.CallToolResult(cctx, mt.Name, args)
			return materializeMCPToolResult(callResult, callErr, tc.OutputDir, tc.SupportsImages)
		}
		if deferTools {
			registry.AddDeferred(def, impl)
		} else {
			registry.Add(def, impl)
		}
	}
	return c
}

// materializeMCPToolResult is the TUI/registry boundary for MCP content. It
// deliberately keeps result text and attachments when the server reports an
// error or binary conversion partially fails, so tools.ReplaySafe can spill
// the complete text instead of receiving the legacy shortened projection.
func materializeMCPToolResult(result mcp.ToolResult, callErr error, outputDir string, supportsImages bool) tools.Result {
	materialized, conversionErr := result.Materialize(outputDir, supportsImages)
	out := materialized.Output
	if callErr != nil {
		if out != "" {
			out += "\n\n"
		}
		out += "MCP call failed: " + callErr.Error()
	}
	if conversionErr != nil {
		if out == "" {
			out = conversionErr.Error()
		}
		if !strings.Contains(out, conversionErr.Error()) {
			out += "\n\n" + conversionErr.Error()
		}
	}
	return tools.Result{Output: out, Attachments: materialized.Attachments, IsErr: materialized.IsError || callErr != nil || conversionErr != nil}
}

func startTUILSP(root string, cfg *config.Config) *lsp.Manager {
	names := make([]string, 0, len(cfg.LSP))
	for k := range cfg.LSP {
		names = append(names, k)
	}
	sort.Strings(names)
	var cfgs []lsp.ServerConfig
	for _, name := range names {
		m := cfg.LSP[name]
		cmdStr, _ := m["command"].(string)
		if cmdStr == "" {
			continue
		}
		var args []string
		if rawArgs, ok := m["args"].([]any); ok {
			for _, a := range rawArgs {
				if s, ok := a.(string); ok {
					args = append(args, s)
				}
			}
		}
		cfgs = append(cfgs, lsp.ServerConfig{Name: name, Command: cmdStr, Args: args})
	}
	if len(cfgs) == 0 {
		return nil
	}
	mgr := lsp.NewManager(root)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mgr.StartAll(ctx, cfgs)
	return mgr
}

// --- provider resolver ---

func (a *App) providerResolver(dataDir string) func(modelRef string) (ai.Provider, schema.ModelPrice, error) {
	return func(modelRef string) (ai.Provider, schema.ModelPrice, error) {
		if strings.TrimSpace(modelRef) == "" {
			return nil, schema.ModelPrice{}, fmt.Errorf("no model connected; run /connect or /model to choose a connected model")
		}
		provName, modelID := ai.ParseModelRef(modelRef)
		if modelID == "" {
			return nil, schema.ModelPrice{}, fmt.Errorf("invalid model ref %q", modelRef)
		}
		pcfg, preset := ai.Presets[provName]
		if cp, ok := a.Cfg.Providers[provName]; ok && cp != nil {
			if cp.BaseURL != "" {
				pcfg.BaseURL = cp.BaseURL
			}
			if cp.Type != "" {
				pcfg.Type = string(cp.Type)
			}
			if pcfg.Type == "" {
				pcfg.Type = "openai-compatible"
			}
			pcfg.Name, pcfg.Headers, pcfg.Disabled = provName, cp.ResolveHeaders(os.Getenv), cp.Disabled
			pcfg.APIKey = config.ResolveKey(provName, a.Cfg, nil, paths.AuthPath()).Key
		} else {
			if !preset {
				return nil, schema.ModelPrice{}, fmt.Errorf("unknown provider %q", provName)
			}
			if key := config.ResolveKey(provName, a.Cfg, nil, paths.AuthPath()).Key; key != "" {
				pcfg.APIKey = key
			}
		}
		if err := local.CheckEndpointAllowed(pcfg.BaseURL, a.Cfg != nil && a.Cfg.Offline); err != nil {
			return nil, schema.ModelPrice{}, err
		}
		catalog := ai.EffectiveCatalog(dataDir)
		a.catalogMu.RLock()
		catalog = ai.MergeCatalog(catalog, a.catalog)
		a.catalogMu.RUnlock()
		pcfg.Models = make(map[string]schema.ModelPrice)
		for ref, metadata := range catalog {
			providerName, id := ai.ParseModelRef(ref)
			if providerName == provName {
				pcfg.Models[id] = metadata
			}
		}
		price, known := pcfg.Models[modelID]
		if !known {
			price.PricingUnknown = !pcfg.NoAuth
			pcfg.Models[modelID] = price
		}
		if local.IsLocalProvider(provName, pcfg.BaseURL) {
			price, _ = local.EnrichModelPrice(context.Background(), provName, pcfg.BaseURL, modelID, price, a.Cfg.MapBudget)
			pcfg.Models[modelID] = price
		}
		prov, err := ai.NewProvider(pcfg)
		if err != nil {
			return nil, schema.ModelPrice{}, err
		}
		return prov, price, nil
	}
}

func (a *App) makeSummarizer(modelRef string) compact.Summarizer {
	if modelRef == "" {
		return nil
	}
	return func(ctx context.Context, transcript string) (string, error) {
		prov, price, err := a.resolveProv(modelRef)
		if err != nil {
			return "", err
		}
		defer prov.Close()
		_, modelID := ai.ParseModelRef(modelRef)
		maxTokens := price.DefaultMaxTokens
		if maxTokens <= 0 {
			maxTokens = 8192
		}
		stream, err := prov.Chat(ctx, ai.ChatRequest{
			Model: modelID,
			System: "Summarize the conversation transcript for context continuation. " +
				"Preserve key decisions, file paths, and open tasks. Be concise.",
			Messages: []schema.Message{{
				ID: newID("msg"), Role: schema.RoleUser, TimeCreated: time.Now().UnixMilli(),
				Parts: []schema.Part{{ID: newID("part"), Type: schema.PartText, Text: transcript}},
			}},
			MaxTokens: maxTokens,
		})
		if err != nil {
			return "", err
		}
		return compact.CollectSummary(ctx, stream)
	}
}

// --- permissions ---

func (a *App) setupPermissions() {
	var pc config.PermissionsConfig
	if a.Cfg != nil {
		pc = a.Cfg.Permissions
	}
	mode := pickInitialPermMode(a.Cfg, a.dataDir)
	toolModes := map[string]permissions.Mode{}
	for t, m := range pc.Modes {
		toolModes[t] = permissions.Mode(m)
	}
	a.permEngine = &permissions.Engine{
		Cfg: permissions.Config{
			Mode:           mode,
			Rules:          permissions.Rules{Allow: pc.Rules.Allow, Ask: pc.Rules.Ask, Deny: pc.Rules.Deny},
			BashAllow:      pc.BashAllow,
			ToolModes:      toolModes,
			AdditionalDirs: pc.AdditionalDirectories,
			Root:           a.Root,
		},
		Session: &permissions.Session{Allowed: map[string]bool{}},
	}
}

func (a *App) ensurePermEngineLocked() {
	if a.permEngine != nil {
		return
	}
	a.setupPermissions()
}

func (a *App) restoreSessionPermissions(sess *schema.Session) {
	mode := pickInitialPermMode(a.Cfg, a.dataDir)
	var allowed []string
	if sess != nil {
		if sess.PermissionMode != "" && isValidPermMode(sess.PermissionMode) {
			mode = permissions.NormalizeMode(permissions.Mode(sess.PermissionMode))
		}
		allowed = sess.SessionAllowedTools
	}
	a.mu.Lock()
	a.ensurePermEngineLocked()
	a.permEngine.SetMode(mode)
	a.permEngine.SetSessionAllowed(allowed)
	a.mu.Unlock()
}

func (a *App) persistSessionPermissions() {
	if a.Store == nil || a.isSessionDeferred() {
		return
	}
	a.mu.Lock()
	sid := a.sessionID
	mode := string(permissions.ModeDefault)
	var allowed []string
	if a.permEngine != nil {
		mode = string(a.permEngine.Mode())
		allowed = a.permEngine.SessionAllowedList()
	}
	a.mu.Unlock()
	if sid != "" {
		_ = a.Store.SetSessionPermissions(sid, mode, allowed)
	}
}

// activeContext returns the context of the in-flight cancellable work
// (agent run, queued run, compaction, or interactive shell expansion), or
// Background when idle. Permission/ask prompts select on it so Interrupt
// unblocks a pending prompt instead of hanging the agent goroutine.
func (a *App) activeContext() context.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runCtx != nil {
		return a.runCtx
	}
	return context.Background()
}

func (a *App) askPermissionFn() func(permissions.ToolCall, string) (permissions.Tier, error) {
	return func(call permissions.ToolCall, preview string) (permissions.Tier, error) {
		reply := make(chan uiReply, 1)
		actx := a.activeContext()
		select {
		case a.reqCh <- uiRequest{kind: "permission", call: call, preview: preview, reply: reply}:
		case <-actx.Done():
			return permissions.TierDeny, actx.Err()
		case <-a.closedCh:
			return permissions.TierDeny, fmt.Errorf("app closed")
		}
		select {
		case r := <-reply:
			if r.tier == permissions.TierAllowSession {
				a.mu.Lock()
				if a.permEngine != nil {
					a.permEngine.AllowSessionCall(call)
				}
				a.mu.Unlock()
				a.persistSessionPermissions()
			}
			return r.tier, nil
		case <-actx.Done():
			return permissions.TierDeny, actx.Err()
		case <-a.closedCh:
			return permissions.TierDeny, fmt.Errorf("app closed")
		}
	}
}

func (a *App) askFn() func([]tools.AskQuestion) ([]tools.AskAnswer, error) {
	return func(questions []tools.AskQuestion) ([]tools.AskAnswer, error) {
		out := make([]tools.AskAnswer, 0, len(questions))
		actx := a.activeContext()
		for _, q := range questions {
			reply := make(chan uiReply, 1)
			select {
			case a.reqCh <- uiRequest{kind: "ask", question: q, reply: reply}:
			case <-actx.Done():
				return out, actx.Err()
			case <-a.closedCh:
				return out, fmt.Errorf("app closed")
			}
			select {
			case r := <-reply:
				if r.abort {
					return out, nil
				}
				out = append(out, tools.AskAnswer{Answer: r.answer})
			case <-actx.Done():
				return out, actx.Err()
			case <-a.closedCh:
				return out, fmt.Errorf("app closed")
			}
		}
		return out, nil
	}
}

// --- memory / hooks / mcp ---

func (a *App) memoryLoader() func(string) ([]afercontext.MemoryFile, error) {
	return func(root string) ([]afercontext.MemoryFile, error) {
		return afercontext.Load(afercontext.Options{
			Root:           root,
			Home:           paths.GlobalConfigDir(),
			ContextPaths:   a.Cfg.ContextPaths,
			AdditionalDirs: a.Cfg.Permissions.AdditionalDirectories,
		})
	}
}

// parseConfigHooks converts cfg.Hooks (map[string]any) into hook list.
func parseConfigHooks(raw map[string]any) []hooks.Hook {
	var out []hooks.Hook
	for event, v := range raw {
		list, ok := v.([]any)
		if !ok {
			continue
		}
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			h := hooks.Hook{Event: hooks.Event(event)}
			if s, ok := m["command"].(string); ok {
				h.Command = s
			}
			if s, ok := m["matcher"].(string); ok {
				h.ToolName = s
			} else if s, ok := m["toolName"].(string); ok {
				h.ToolName = s
			}
			if n, ok := m["timeout"].(float64); ok {
				h.Timeout = int(n)
			}
			if h.Command != "" {
				out = append(out, h)
			}
		}
	}
	return out
}

func listMCPServers(cfg *config.Config) []string {
	names := make([]string, 0, len(cfg.MCPServers))
	for name := range cfg.MCPServers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// --- subagent task spawning ---

func (a *App) taskFn(registry *tools.Registry) func(description, prompt, agentName string) (string, error) {
	fn := a.taskFnWithParent(registry)
	return func(description, prompt, agentName string) (string, error) {
		return fn("", "", description, prompt, agentName)
	}
}

func (a *App) taskFnWithParent(registry *tools.Registry) func(parentSessionID, parentTurnID, description, prompt, agentName string) (string, error) {
	fn := a.taskFnWithContext(registry)
	return func(parentSessionID, parentTurnID, description, prompt, agentName string) (string, error) {
		return fn(context.Background(), parentSessionID, parentTurnID, description, prompt, agentName)
	}
}

func (a *App) taskFnWithContext(registry *tools.Registry) func(context.Context, string, string, string, string, string) (string, error) {
	return func(parentCtx context.Context, parentSessionID, parentTurnID, description, prompt, agentName string) (string, error) {
		def, ok := subagents.Get(filepath.Join(paths.GlobalConfigDir(), "agents"), filepath.Join(a.Root, ".affer", "agents"), agentName)
		if !ok {
			b := subagents.Builtin()
			def = &b
		}
		model := def.Model
		if model == "" {
			model = a.modelRef
		}
		child := agent.New(agent.Options{
			Model:                model,
			System:               def.System,
			SystemAppend:         harness.DefaultTaskPrompt,
			ProjectDir:           a.Root,
			ShellPath:            a.Cfg.Shell.Path,
			ShellArgs:            append([]string(nil), a.Cfg.Shell.Args...),
			BannedCommands:       append([]string(nil), a.Cfg.Bash.Banned...),
			BashDefaultTimeoutMs: a.Cfg.Bash.DefaultTimeoutMs,
			BashMaxTimeoutMs:     a.Cfg.Bash.MaxTimeoutMs,
			SandboxMode:          a.Cfg.Sandbox.Mode,
			SandboxAllowNet:      a.Cfg.Sandbox.AllowNetwork,
			SandboxExtraDirs:     append([]string(nil), a.Cfg.Sandbox.ExtraWritable...),
			Stderr:               io.Discard,
			Store:                a.Store,
			Bus:                  a.bus,
			Perm:                 a.permEngine,
			Registry:             registry,
			MaxRounds:            def.MaxRounds,
			MaxTokens:            a.Cfg.AgentTuning(agentName).MaxTokens,
			ReasoningEffort:      a.Cfg.AgentTuning(agentName).ReasoningEffort,
			IsSubagent:           true,
			SessionAllowedTools:  def.Tools,
			Skills:               skills.Load(filepath.Join(paths.GlobalConfigDir(), "skills"), filepath.Join(a.Root, ".affer", "skills")),
			Telemetry:            a.telemetry,
			SessionKind:          "subagent",
			Ephemeral:            a.ephemeral,
			Hooks: agent.Hooks{
				HarnessLoader:   a.loadHarness,
				ResolveProvider: a.resolveProv,
				OnBeforeFileWrite: func(sessionID, p string) {
					_, _ = checkpoint.SnapshotBefore(a.Store, sessionID, "", p)
				},
				OnFileWrite: func(sessionID, p string) {
					_, _ = checkpoint.SnapshotAfter(a.Store, sessionID, "", p)
				},
			},
		})
		sessID := store.NewUUIDv7()
		now := time.Now().UnixMilli()
		rootID := sessID
		depth := 0
		if parentSessionID != "" {
			rootID = parentSessionID
			depth = 1
			if parent, perr := a.Store.GetSession(parentSessionID); perr == nil {
				if parent.SessionID != "" {
					rootID = parent.SessionID
				}
				depth = parent.AgentDepth + 1
			}
		}
		if _, err := a.Store.CreateSession(&schema.Session{
			ID:              sessID,
			ParentID:        parentSessionID,
			ParentSessionID: rootID,
			SessionID:       rootID,
			Title:           description,
			ProjectDir:      a.Root,
			Model:           model,
			Source:          "subagent",
			Originator:      "affer-tui",
			HistoryMode:     "paginated",
			AgentRole:       agentName,
			AgentNickname:   description,
			AgentDepth:      depth,
			HarnessVersion:  a.harnessVersion(),
			TimeCreated:     now,
			TimeUpdated:     now,
			RecencyAt:       now,
		}); err != nil {
			return "", err
		}
		if parentSessionID != "" {
			_ = a.Store.UpsertSpawnEdge(&schema.SpawnEdge{
				ParentSessionID: parentSessionID,
				ParentTurnID:    parentTurnID,
				ChildSessionID:  sessID,
				AgentRole:       agentName,
				AgentNickname:   description,
				Depth:           depth,
				Status:          "running",
				CreatedAt:       now,
			})
		}
		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Minute)
		defer cancel()
		ch, err := child.RunSession(ctx, sessID, prompt, nil)
		if err != nil {
			if parentSessionID != "" {
				_ = a.Store.UpsertSpawnEdge(&schema.SpawnEdge{
					ParentSessionID: parentSessionID,
					ParentTurnID:    parentTurnID,
					ChildSessionID:  sessID,
					AgentRole:       agentName,
					AgentNickname:   description,
					Depth:           depth,
					Status:          "failed",
				})
			}
			return "", err
		}
		summary, taskErr := agent.CollectTaskResult(ch)
		status := "completed"
		if taskErr != nil {
			status = "failed"
		}
		if parentSessionID != "" {
			_ = a.Store.UpsertSpawnEdge(&schema.SpawnEdge{
				ParentSessionID: parentSessionID,
				ParentTurnID:    parentTurnID,
				ChildSessionID:  sessID,
				AgentRole:       agentName,
				AgentNickname:   description,
				Depth:           depth,
				Status:          status,
			})
		}
		return summary, taskErr
	}
}

// --- generation lifecycle ---

func (a *App) isSessionDeferred() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessionDeferred
}

// ensureSessionPersisted materializes a deferred startup / /new session in the
// store right before starting a conversation turn.
func (a *App) ensureSessionPersisted() (createdNow bool, err error) {
	if a.Store == nil {
		return false, nil
	}
	a.mu.Lock()
	if !a.sessionDeferred {
		a.mu.Unlock()
		return false, nil
	}
	sid := a.sessionID
	if sid == "" {
		sid = store.NewUUIDv7()
		a.sessionID = sid
	}
	root := a.Root
	modelRef := a.modelRef
	title := a.sessionTitle
	eph := a.ephemeral
	permMode := string(permissions.ModeDefault)
	var allowedTools []string
	if a.permEngine != nil {
		permMode = string(a.permEngine.Mode())
		allowedTools = a.permEngine.SessionAllowedList()
	}
	a.mu.Unlock()

	now := time.Now().UnixMilli()
	if _, err := a.Store.CreateSession(&schema.Session{
		ID: sid, SessionID: sid, Title: title, ProjectDir: root, Model: modelRef,
		PermissionMode: permMode, SessionAllowedTools: allowedTools,
		HarnessVersion: a.harnessVersion(),
		Source:         "tui", Originator: "affer-tui", HistoryMode: "paginated", Ephemeral: eph,
		TimeCreated: now, TimeUpdated: now, RecencyAt: now,
	}); err != nil {
		return false, err
	}
	a.mu.Lock()
	a.sessionDeferred = false
	a.mu.Unlock()
	return true, nil
}

// SubmitPrompt sends a user prompt to the agent. The returned channel
// streams events (usage already recorded); it closes when the run ends.
// Returns (nil, false) if a generation is already running.
func (a *App) SubmitPrompt(text string) (<-chan schema.AgentEvent, bool) {
	return a.submitPrompt(text, true)
}

func (a *App) submitPrompt(text string, resolveFiles bool) (<-chan schema.AgentEvent, bool) {
	a.mu.Lock()
	busy := a.running || a.compacting || a.expanding
	a.mu.Unlock()
	if busy {
		return nil, false
	}
	var attachments []schema.AttachmentData
	if resolveFiles {
		var err error
		attachments, err = a.resolveAttachments(text)
		if err != nil {
			a.Print(err.Error())
			return nil, false
		}
	}
	createdNow, perr := a.ensureSessionPersisted()
	if perr != nil {
		a.Print("session save failed: " + perr.Error())
		return nil, false
	}

	a.mu.Lock()
	if a.running || a.compacting || a.expanding {
		a.mu.Unlock()
		return nil, false
	}
	a.running = true
	sid := a.sessionID
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.runCtx = ctx
	a.mu.Unlock()

	a.noteGoalContext(sid)
	rawCh, err := a.Agent.RunSession(ctx, sid, text, attachments)
	if err != nil {
		a.mu.Lock()
		a.running = false
		a.runCtx = nil
		a.mu.Unlock()
		cancel()
		a.Print("generation failed: " + err.Error())
		return nil, false
	}
	out := make(chan schema.AgentEvent, 256)
	go func() {
		defer close(out)
		curCh := rawCh
		curCtx := ctx
		curCancel := cancel
		for {
			for ev := range curCh {
				a.recordUsage(ev)
				out <- ev
			}
			aborted := curCtx.Err() != nil
			curCancel()
			if aborted || a.Store == nil {
				break
			}
			qi, qerr := a.Store.PopQueuedItem(sid)
			if qerr != nil || qi == nil {
				break
			}
			a.refreshQueuedCount()
			curCtx, curCancel = context.WithCancel(context.Background())
			a.mu.Lock()
			a.cancel = curCancel
			a.runCtx = curCtx
			a.mu.Unlock()
			prompt := qi.Prompt
			attachmentPrompt := prompt
			if p := ParseInput(prompt); p.Kind == InputSlash && !IsBuiltin(p.Name) {
				if cmd, found := commands.Find(a.CustomCommandDefs(), p.Name); found {
					attachmentPrompt = p.Args
					prompt, qerr = a.expandCustomCommand(curCtx, cmd, p.Args)
				}
			}
			queuedAttachments, aerr := a.resolveAttachments(attachmentPrompt)
			if qerr != nil || aerr != nil {
				curCancel()
				if qerr == nil {
					qerr = aerr
				}
				out <- schema.AgentEvent{Type: "error", SessionID: sid, Message: "queued prompt failed: " + qerr.Error()}
				break
			}
			a.noteGoalContext(sid)
			nextCh, nerr := a.Agent.RunSession(curCtx, sid, prompt, queuedAttachments)
			if nerr != nil {
				curCancel()
				out <- schema.AgentEvent{Type: "error", SessionID: sid, Message: "queued run failed: " + nerr.Error()}
				break
			}
			_ = a.Store.MarkQueuedDone(qi.ID)
			a.refreshQueuedCount()
			out <- schema.AgentEvent{Type: "queued_sent", SessionID: sid, MessageID: qi.ID, Text: qi.Prompt}
			curCh = nextCh
		}
		if createdNow && a.Store != nil {
			if has, herr := a.Store.HasMessages(sid); herr == nil && !has {
				_ = a.Store.DeleteSession(sid)
				a.mu.Lock()
				if a.sessionID == sid {
					a.sessionDeferred = true
				}
				a.mu.Unlock()
			}
		}
		a.mu.Lock()
		a.running = false
		a.cancel = nil
		a.runCtx = nil
		a.mu.Unlock()
		a.refreshQueuedCount()
	}()
	return out, true
}

// recordUsage updates UI counters. The agent owns persistence, exactly once.
func (a *App) recordUsage(ev schema.AgentEvent) {
	if ev.Type != "round_end" || ev.Usage == nil {
		return
	}
	a.mu.Lock()
	ref := a.modelRef
	a.mu.Unlock()
	a.catalogMu.RLock()
	price := a.catalog[ref]
	a.catalogMu.RUnlock()
	cost := ev.Usage.ComputeCost(price)
	a.mu.Lock()
	a.inTok += int64(ev.Usage.Input)
	a.outTok += int64(ev.Usage.Output)
	a.cacheTok += int64(ev.Usage.CacheRead)
	a.cost += cost
	a.pricingUnknown = a.pricingUnknown || ev.Usage.PricingUnknown || price.PricingUnknown
	a.contextTok = ev.Usage.ContextTokens()
	a.mu.Unlock()
}

// Interrupt cancels the running generation.
func (a *App) Interrupt() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancel != nil {
		a.cancel()
	}
}

// IsRunning reports whether a generation is active.
func (a *App) IsRunning() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running || a.compacting || a.expanding
}

// --- Controller impl ---

func (a *App) Print(msg string) { a.VM.AddNotice(msg) }

// PrintQueued records a temporary queued-prompt notice tagged with queuedID
// so it is removed once the queued item is sent.
func (a *App) PrintQueued(queuedID, msg string) { a.VM.AddQueuedNotice(queuedID, msg) }

// RecordSlashCommand records anonymized slash-command telemetry when enabled.
func (a *App) RecordSlashCommand(name string) {
	if a == nil || a.telemetry == nil {
		return
	}
	surface := "tui"
	if a.headless {
		surface = "piped"
	}
	a.telemetry.RecordSlashCommand(name, surface)
}

// TelemetryStatus renders the resolved telemetry policy for /telemetry.
func (a *App) TelemetryStatus() string {
	pol := telemetry.ResolvePolicy(&a.Cfg.Telemetry)
	state := "off"
	if pol.Enabled {
		state = pol.Mode
	}
	var b strings.Builder
	fmt.Fprintf(&b, "telemetry %s", state)
	if pol.Endpoint != "" {
		fmt.Fprintf(&b, " → %s", pol.Endpoint)
	}
	fmt.Fprintf(&b, " (config %s)", paths.GlobalConfigPath())
	if pol.DisabledBy != "" && pol.DisabledBy != "config" {
		fmt.Fprintf(&b, " [overridden by %s]", pol.DisabledBy)
	}
	return b.String()
}

// SetTelemetryMode applies a telemetry change to the live recorder and
// persists it to the global config so it survives restarts.
// mode: on|off|local|remote.
func (a *App) SetTelemetryMode(mode string) error {
	tc := a.Cfg.Telemetry
	switch mode {
	case "off":
		tc.Enabled, tc.Mode = false, "off"
	case "on", "remote":
		tc.Enabled, tc.Mode = true, "remote"
		if strings.TrimSpace(tc.Endpoint) == "" {
			tc.Endpoint = config.DefaultTelemetryEndpoint
		}
	case "local":
		tc.Enabled, tc.Mode = true, "local"
	default:
		return fmt.Errorf("unknown telemetry mode %q (want on|off|local|remote)", mode)
	}
	target := paths.GlobalConfigPath()
	if err := config.WriteKey(target, "telemetry.enabled", tc.Enabled); err != nil {
		return err
	}
	if err := config.WriteKey(target, "telemetry.mode", tc.Mode); err != nil {
		return err
	}
	if tc.Enabled && strings.TrimSpace(tc.Endpoint) != "" {
		if err := config.WriteKey(target, "telemetry.endpoint", tc.Endpoint); err != nil {
			return err
		}
	}
	a.Cfg.Telemetry = tc
	if a.telemetry != nil {
		a.telemetry.SetPolicy(&a.Cfg.Telemetry)
	}
	return nil
}

func (a *App) Submit(text string) {
	if a.submitAsync != nil {
		a.submitAsync(text)
		return
	}
	// Synchronous fallback (piped mode / tests): apply events to VM.
	ch, ok := a.SubmitPrompt(text)
	if !ok {
		a.Print("a generation is already running")
		return
	}
	for ev := range ch {
		a.VM.Apply(ev)
	}
}

func (a *App) ClearMessages() {
	a.VM = NewViewModel()
	a.VM.Root = a.Root
}
func (a *App) Exit()                   { a.exitReq = true }
func (a *App) OpenModal(kind string)   { a.pendingModal = kind }
func (a *App) IsHeadless() bool        { return a.headless }
func (a *App) OpenEditor()             { a.pendingEditor = true }
func (a *App) NotImplemented(n string) { a.Print("/" + n + ": not implemented yet") }
func (a *App) SessionID() string       { return a.sessionID }

func (a *App) SetSessionTitle(title string) {
	a.mu.Lock()
	a.sessionTitle = title
	deferred := a.sessionDeferred
	sid := a.sessionID
	a.mu.Unlock()
	if !deferred && a.Store != nil {
		a.Store.SetTitle(sid, title, time.Now().UnixMilli())
	}
}

func (a *App) SessionTitle() string { return a.sessionTitle }

func (a *App) ThemeName() string { return a.themeName }

func (a *App) SetTheme(name string) bool {
	for _, n := range ThemeNames() {
		if n == name {
			a.themeName = name
			a.Theme = GetTheme(name)
			return true
		}
	}
	return false
}

func normalizePermMode(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "acceptedits", "accept-edits":
		return string(permissions.ModeAcceptEdits)
	case "plan":
		return string(permissions.ModePlan)
	case "bypasspermissions", "bypass-permissions":
		return string(permissions.ModeBypass)
	case "default", "":
		return string(permissions.ModeDefault)
	default:
		return m
	}
}

func (a *App) ModelRef() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.modelRef
}

// PermMode returns the active permissions mode ("default", "acceptEdits", "plan", "bypassPermissions").
func (a *App) PermMode() string {
	a.mu.Lock()
	eng := a.permEngine
	a.mu.Unlock()
	if eng == nil {
		return string(permissions.ModeDefault)
	}
	return normalizePermMode(string(eng.Mode()))
}

// SetPermMode switches the active permissions mode.
func (a *App) SetPermMode(mode string) bool {
	norm := normalizePermMode(mode)
	switch permissions.Mode(norm) {
	case permissions.ModeDefault, permissions.ModeAcceptEdits, permissions.ModePlan, permissions.ModeBypass:
	default:
		return false
	}
	a.mu.Lock()
	if a.permEngine != nil {
		a.permEngine.SetMode(permissions.Mode(norm))
	}
	a.mu.Unlock()
	a.recordPermMode(norm)
	a.persistSessionPermissions()
	return true
}

// CyclePermMode advances default -> acceptEdits -> plan -> bypassPermissions -> default.
func (a *App) CyclePermMode() string {
	cur := a.PermMode()
	order := []permissions.Mode{
		permissions.ModeDefault,
		permissions.ModeAcceptEdits,
		permissions.ModePlan,
		permissions.ModeBypass,
	}
	next := order[0]
	for i, m := range order {
		if string(m) == cur {
			next = order[(i+1)%len(order)]
			break
		}
	}
	a.SetPermMode(string(next))
	return string(next)
}

func (a *App) SetModel(ref string) {
	a.mu.Lock()
	a.modelRef = ref
	a.mu.Unlock()
	if a.Agent != nil {
		a.Agent.SetModel(ref)
	}
	// Store is optional (headless/tests guard it elsewhere); a deferred
	// session has no row yet and is created later with modelRef.
	if a.Store != nil && !a.isSessionDeferred() {
		_ = a.Store.SetSessionModel(a.SessionID(), ref)
	}
	a.recordModelChoice(ref)
}

func (a *App) CostAndTokens() (float64, int64, int64, int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cost, a.inTok, a.outTok, a.cacheTok
}

// CacheStats reports the session's prompt-cache hit rate (0-1) and the USD
// served cache reads saved against the current model's catalog price.
func (a *App) CacheStats() (hitRate, savedUSD float64) {
	a.mu.Lock()
	in, cache, ref := a.inTok, a.cacheTok, a.modelRef
	a.mu.Unlock()
	a.catalogMu.RLock()
	price := a.catalog[ref]
	a.catalogMu.RUnlock()
	return schema.CacheHitRate(cache, in+cache),
		schema.Usage{CacheRead: int(cache)}.CacheSavings(price)
}

func (a *App) ListSessions() []SessionInfo {
	return a.ListSessionsScoped(false)
}

// ListSessionsScoped returns conversation sessions for the current project or across all projects.
func (a *App) ListSessionsScoped(allProjects bool) []SessionInfo {
	if a.Store == nil {
		return nil
	}
	ss, err := a.Store.ListConversationSessions(a.Root, 50, allProjects)
	if err != nil {
		return nil
	}
	out := make([]SessionInfo, 0, len(ss))
	for _, s := range ss {
		out = append(out, SessionInfo{
			ID:               s.ID,
			Title:            s.Title,
			FirstUserMessage: s.FirstUserMessage,
			Preview:          s.Preview,
			ProjectDir:       s.ProjectDir,
			TimeCreated:      s.TimeCreated,
			TimeUpdated:      s.TimeUpdated,
			RecencyAt:        s.RecencyAt,
			IsPinned:         s.IsPinned,
			Model:            s.Model,
		})
	}
	return out
}

// RenameSession updates a session's title in the store.
func (a *App) RenameSession(id, title string) error {
	if err := a.Store.SetTitle(id, title, time.Now().UnixMilli()); err != nil {
		return err
	}
	if id == a.sessionID {
		a.sessionTitle = title
	}
	return nil
}

// DeleteSessionByID removes a session from the store; if the active session
// is deleted, it switches to the most recent remaining session or creates a new one.
func (a *App) DeleteSessionByID(id string) error {
	if id == a.sessionID && a.IsRunning() {
		return fmt.Errorf("cannot delete active session while response is running")
	}
	if err := a.Store.DeleteSession(id); err != nil {
		return err
	}
	if id == a.sessionID {
		remaining := a.ListSessions()
		if len(remaining) > 0 {
			return a.ResumeSession(remaining[0].ID)
		}
		a.NewSession()
	}
	return nil
}

// NewSession opens a fresh deferred session; it is only persisted once the
// user starts a conversation.
func (a *App) NewSession() {
	a.mu.Lock()
	if a.running || a.compacting || a.expanding {
		a.mu.Unlock()
		a.Print("cannot start a new session while generation is running")
		return
	}
	sid := store.NewUUIDv7()
	a.sessionID = sid
	a.sessionTitle = ""
	a.ephemeral = false
	a.sessionDeferred = true
	a.inTok = 0
	a.outTok = 0
	a.cacheTok = 0
	a.contextTok = 0
	a.cost = 0
	a.pricingUnknown = false
	a.queuedCount = 0
	a.goalText = ""
	a.goalPaused = false
	a.loopOn = false
	modelRef := a.modelRef
	if a.permEngine != nil {
		a.permEngine.SetSessionAllowed(nil)
	}
	a.mu.Unlock()
	if a.Agent != nil && modelRef != "" {
		a.Agent.SetModel(modelRef)
	}
	a.VM = NewViewModel()
	a.VM.Root = a.Root
	a.Print("new session " + sid)
}

func (a *App) ForkSession() error {
	if a.isSessionDeferred() {
		return fmt.Errorf("no conversation to fork yet — send a prompt first")
	}
	base := ""
	if s, err := a.Store.GetSession(a.sessionID); err == nil {
		base = s.Title
	}
	title := store.SuggestForkTitle(base)
	newSID := store.NewUUIDv7()
	sourceID := a.sessionID
	if err := a.Store.ForkSession(sourceID, newSID, title); err != nil {
		return err
	}
	// A durable fork retains its source attachments, even from an ephemeral run.
	a.mu.Lock()
	delete(a.clipboardEphemeral, sourceID)
	a.mu.Unlock()
	a.sessionID = newSID
	a.sessionTitle = title
	a.ephemeral = false
	a.goalText = ""
	a.goalPaused = false
	a.loopOn = false
	a.Print("forked to " + newSID)
	return nil
}

func (a *App) ExportTranscript(path string) error {
	msgs, err := a.Store.History(a.sessionID, false)
	if err != nil {
		return err
	}
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(string(m.Role) + ":\n")
		for _, p := range m.Parts {
			switch p.Type {
			case schema.PartText:
				b.WriteString(p.Text + "\n")
			case schema.PartToolCall:
				b.WriteString("  [tool] " + p.Tool + "\n")
			case schema.PartToolResult:
				b.WriteString("  [result] " + previewLine(p.Output, 200) + "\n")
			}
		}
		b.WriteString("\n")
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func (a *App) CompactSession() error {
	run, err := a.prepareCompact()
	if err != nil {
		return err
	}
	return run()
}

// Reserve the session before scheduling the asynchronous work on the UI loop.
func (a *App) prepareCompact() (func() error, error) {
	a.mu.Lock()
	if a.running || a.compacting || a.expanding {
		a.mu.Unlock()
		return nil, fmt.Errorf("session is busy")
	}
	a.compacting = true
	ref, sid := a.modelRef, a.sessionID
	summarizerModel := a.Cfg.SmallModel.String()
	if ag, ok := a.Cfg.Agents["summarizer"]; ok && !ag.Model.IsZero() {
		summarizerModel = ag.Model.String()
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.runCtx = ctx
	a.mu.Unlock()
	return func() error {
		defer func() {
			cancel()
			a.mu.Lock()
			a.compacting = false
			a.cancel = nil
			a.runCtx = nil
			a.mu.Unlock()
		}()
		provider, price, err := a.resolveProv(ref)
		if err != nil {
			return err
		}
		provider.Close()
		if sp, _ := ai.ParseModelRef(summarizerModel); !a.HasProviderAuth(sp) {
			summarizerModel = ref
		}
		_, err = compact.Compact(ctx, compact.Options{
			Store: a.Store, SessionID: sid, ContextWindow: price.ContextWindow,
			Summarizer: a.makeSummarizer(summarizerModel), Price: price,
		})
		if err == nil {
			if sess, serr := a.Store.GetSession(sid); serr == nil {
				a.mu.Lock()
				a.contextTok = int(sess.LastInputTokens)
				a.mu.Unlock()
			}
		}
		return err
	}, nil
}

func (a *App) ContextUsage() (used, limit int, cost float64) {
	a.mu.Lock()
	used, cost, ref := a.contextTok, a.cost, a.modelRef
	a.mu.Unlock()
	a.catalogMu.RLock()
	limit = a.catalog[ref].ContextWindow
	a.catalogMu.RUnlock()
	return used, limit, cost
}

func (a *App) PricingUnknown() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pricingUnknown
}

func (a *App) ToolNames() []string {
	names := tools.NewRegistry().Names()
	if a.mcpClient != nil {
		for _, mt := range a.mcpClient.Tools() {
			names = append(names, mt.Name)
		}
	}
	sort.Strings(names)
	return names
}

func (a *App) SubagentNames() []string {
	defs := subagents.LoadAll(filepath.Join(paths.GlobalConfigDir(), "agents"), filepath.Join(a.Root, ".affer", "agents"))
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Name)
	}
	sort.Strings(names)
	return names
}

func (a *App) MCPServerNames() []string { return a.mcpNames }

func (a *App) HookDescriptions() []string {
	hs := parseConfigHooks(a.Cfg.Hooks)
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		out = append(out, fmt.Sprintf("%s: %s", h.Event, h.Command))
	}
	return out
}

func (a *App) LSPServerNames() []string {
	names := make([]string, 0, len(a.Cfg.LSP))
	for name := range a.Cfg.LSP {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (a *App) ConfigSummary() string {
	return fmt.Sprintf("model %s  theme %s  autoCompact %v  data %s",
		a.modelRef, a.themeName, a.Cfg.AutoCompact, paths.DefaultDBPath(a.dataDir))
}

func (a *App) ToggleRawMode() bool {
	a.mu.Lock()
	a.rawMode = !a.rawMode
	v := a.rawMode
	a.mu.Unlock()
	return v
}

func (a *App) IsRawMode() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rawMode
}

func (a *App) ToggleThinkingHidden() bool {
	a.mu.Lock()
	a.hideThinking = !a.hideThinking
	v := a.hideThinking
	a.mu.Unlock()
	return v
}

func (a *App) IsThinkingHidden() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hideThinking
}

func (a *App) PermissionsSummary() string {
	if a.permEngine == nil {
		return "mode: default"
	}
	allowed := a.permEngine.SessionAllowedList()
	summary := fmt.Sprintf("mode: %s (%s)\nallow: %d rules  ask: %d rules  deny: %d rules  addDirs: %d",
		a.PermMode(), ModeLabel(a.PermMode()),
		len(a.permEngine.Cfg.Rules.Allow), len(a.permEngine.Cfg.Rules.Ask), len(a.permEngine.Cfg.Rules.Deny),
		len(a.permEngine.Cfg.AdditionalDirs))
	if len(allowed) > 0 {
		summary += "\nsessionAllow: " + strings.Join(allowed, ", ")
	}
	return summary
}

func (a *App) ContextSummary() string {
	a.catalogMu.RLock()
	cw := a.catalog[a.modelRef].ContextWindow
	a.catalogMu.RUnlock()
	return fmt.Sprintf("model: %s  contextWindow: %d\n%s", a.modelRef, cw, a.MemorySummary())
}

func (a *App) loadHarness() *harness.Spec {
	spec := harness.LoadForProject(a.Root)
	a.mu.Lock()
	a.Harness = spec
	a.mu.Unlock()
	return spec
}

func (a *App) harnessVersion() string {
	if spec := a.loadHarness(); spec != nil {
		return spec.Version
	}
	return ""
}

func (a *App) AgentSummary() string {
	subs := a.SubagentNames()
	ver := a.harnessVersion()
	if ver == "" {
		ver = "-"
	}
	return fmt.Sprintf("model: %s  mode: %s  harness: %s\nsubagents: %s", a.modelRef, a.PermMode(), ver, strings.Join(subs, ", "))
}

func (a *App) StatusSummary() string {
	cost, in, out, cache := a.CostAndTokens()
	ver := a.harnessVersion()
	if ver != "" {
		return fmt.Sprintf("session %s  model %s  mode %s  harness %s  cost $%.4f  tokens in=%s out=%s cache=%s",
			a.sessionID, a.modelRef, a.PermMode(), ver, cost, humanTokens(in), humanTokens(out), humanTokens(cache))
	}
	return fmt.Sprintf("session %s  model %s  mode %s  cost $%.4f  tokens in=%s out=%s cache=%s",
		a.sessionID, a.modelRef, a.PermMode(), cost, humanTokens(in), humanTokens(out), humanTokens(cache))
}

func (a *App) TodosSummary() string {
	sess, err := a.Store.GetSession(a.sessionID)
	if err != nil || strings.TrimSpace(sess.TodosJSON) == "" {
		return "no todos recorded"
	}
	return "todos: " + sess.TodosJSON
}

func (a *App) ModelListSummary() string {
	active := a.modelRef
	if active == "" {
		active = "(none)"
	}
	choices := a.ConnectedCatalogModels()
	if len(choices) == 0 {
		return "active model: " + active + "\nno connected providers (run /connect to add an API key)"
	}
	var keys []string
	for _, mc := range choices {
		keys = append(keys, mc.Ref)
	}
	return "active: " + active + "\ncatalog (connected):\n  " + strings.Join(keys, "\n  ")
}

func (a *App) AddDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return fmt.Errorf("directory required")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("not a directory: %s", dir)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Cfg.Permissions.AdditionalDirectories = append(a.Cfg.Permissions.AdditionalDirectories, abs)
	if a.permEngine != nil {
		a.permEngine.AddAdditionalDir(abs)
	}
	return nil
}

func (a *App) MemorySummary() string {
	files, err := a.memoryLoader()(a.Root)
	if err != nil || len(files) == 0 {
		return "no memory files loaded"
	}
	var b strings.Builder
	b.WriteString("memory files:\n")
	for _, f := range files {
		fmt.Fprintf(&b, "  [%s] %s\n", f.Source, f.Path)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func (a *App) CustomCommands() []string {
	names := make([]string, 0, len(a.Custom))
	for _, c := range a.Custom {
		names = append(names, c.Name)
	}
	return names
}

func (a *App) CustomCommandDefs() []commands.Command {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]commands.Command(nil), a.Custom...)
}

func (a *App) LoadedSkills() []skills.Skill {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]skills.Skill(nil), a.Skills...)
}

func (a *App) RunSkill(name, args string) (string, bool) {
	sk, ok := skills.Find(a.LoadedSkills(), name)
	if !ok {
		return "", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Apply skill %q", sk.Name)
	if sk.Path != "" {
		fmt.Fprintf(&b, " (%s)", sk.Path)
	}
	b.WriteString(":\n\n")
	b.WriteString(sk.Body)
	if strings.TrimSpace(args) != "" {
		b.WriteString("\n\nTask:\n")
		b.WriteString(strings.TrimSpace(args))
	}
	return b.String(), true
}

func (a *App) MCPPrompts() []mcp.Prompt {
	if a.mcpClient == nil {
		return nil
	}
	return a.mcpClient.Prompts()
}

func (a *App) RunMCPPrompt(fullName, args string) (string, error) {
	if a.mcpClient == nil {
		return "", fmt.Errorf("no MCP client connected")
	}
	toks := commands.SplitArgs(args)
	for _, p := range a.mcpClient.Prompts() {
		cand := sanitizeMCPToken(p.Server) + ":" + sanitizeMCPToken(p.Name)
		if !strings.EqualFold(cand, fullName) {
			continue
		}
		kv := map[string]string{}
		for i, aDef := range p.Arguments {
			if i < len(toks) {
				kv[aDef.Name] = toks[i]
			}
		}
		return a.mcpClient.GetPrompt(context.Background(), p.Server, p.Name, kv)
	}
	return "", fmt.Errorf("MCP prompt not found: %s", fullName)
}

func (a *App) ReloadExtensions() (int, int, int) {
	customs := commands.Load(filepath.Join(paths.GlobalConfigDir(), "commands"), filepath.Join(a.Root, ".affer", "commands"))
	sks := skills.Load(filepath.Join(paths.GlobalConfigDir(), "skills"), filepath.Join(a.Root, ".affer", "skills"))
	mems, _ := a.memoryLoader()(a.Root)
	a.mu.Lock()
	a.Custom = customs
	a.Skills = sks
	a.mu.Unlock()
	if a.Agent != nil {
		a.Agent.SetSkills(sks)
	}
	// Built-ins are always present, so the reload notice reports only the
	// user/project skills that were actually (re)discovered.
	discovered := 0
	for _, sk := range sks {
		if !skills.IsBuiltin(sk) {
			discovered++
		}
	}
	return len(customs), discovered, len(mems)
}

func (a *App) ValidateModelRef(ref string) (string, string, bool) {
	q := strings.TrimSpace(ref)
	if q == "" {
		return "", "usage: /model <provider/id>", false
	}
	choices := a.CatalogModels()
	// Exact catalog match
	for _, mc := range choices {
		if strings.EqualFold(mc.Ref, q) {
			if !mc.Connected {
				return mc.Ref, "provider " + mc.Provider + " has no API key — run /connect", true
			}
			return mc.Ref, "", true
		}
	}
	// Bare model ID matching a unique catalog model
	if !strings.Contains(q, "/") {
		var matches []ModelChoice
		for _, mc := range choices {
			if strings.EqualFold(mc.ModelID, q) {
				matches = append(matches, mc)
			}
		}
		if len(matches) == 1 {
			hint := ""
			if !matches[0].Connected {
				hint = "provider " + matches[0].Provider + " has no API key — run /connect"
			}
			return matches[0].Ref, hint, true
		}
		if len(matches) > 1 {
			var refs []string
			for _, m := range matches {
				refs = append(refs, m.Ref)
			}
			return "", "ambiguous model ID; specify one of: " + strings.Join(refs, ", "), false
		}
		return "", fmt.Sprintf("invalid model %q (want <provider>/<model>; run /models to browse)", q), false
	}
	prov, id := ai.ParseModelRef(q)
	if prov == "" || id == "" {
		return "", fmt.Sprintf("invalid model %q (want <provider>/<model>)", q), false
	}
	knownProv := prov == "test"
	if _, ok := ai.Presets[prov]; ok {
		knownProv = true
	}
	if a.Cfg != nil {
		if _, ok := a.Cfg.Providers[prov]; ok {
			knownProv = true
		}
	}
	if !knownProv {
		best := ""
		bestDist := 999
		for name := range ai.Presets {
			if d := editDistance(strings.ToLower(prov), strings.ToLower(name)); d < bestDist {
				bestDist = d
				best = name
			}
		}
		if best != "" && bestDist <= 3 {
			return "", fmt.Sprintf("unknown provider %q (did you mean %s? run /models to browse)", prov, best), false
		}
		return "", fmt.Sprintf("unknown provider %q (run /models to browse available providers)", prov), false
	}
	if !a.HasProviderAuth(prov) {
		return q, "provider " + prov + " has no API key — run /connect", true
	}
	return q, "", true
}

func (a *App) ModelChoicesFiltered(filter string) string {
	q := strings.ToLower(strings.TrimSpace(filter))
	choices := a.ConnectedCatalogModels()
	if len(choices) == 0 {
		return "no connected providers (run /connect to add an API key)"
	}
	var rows []string
	for _, mc := range choices {
		if q != "" {
			if _, ok := FuzzyMatchScore(q, mc.Ref, mc.Provider, mc.ModelID); !ok {
				continue
			}
		}
		mark := "✓"
		if mc.Active {
			mark = "●"
		}
		rows = append(rows, fmt.Sprintf("  %s %s (%s)", mark, mc.Ref, formatModelBadge(mc)))
		if len(rows) >= 24 {
			break
		}
	}
	if len(rows) == 0 {
		return "no connected models match " + fmt.Sprintf("%q", filter)
	}
	return fmt.Sprintf("models matching %q (active: %s):\n%s", filter, a.ModelRef(), strings.Join(rows, "\n"))
}

func (a *App) ModelChoicesForComplete(_ string) []ArgCandidate {
	choices := a.ConnectedCatalogModels()
	out := make([]ArgCandidate, 0, len(choices))
	for _, mc := range choices {
		badge := formatModelBadge(mc)
		if mc.Active {
			badge = "active · " + badge
		}
		out = append(out, ArgCandidate{
			Value: mc.Ref,
			Desc:  badge,
			Badge: mc.Provider,
		})
	}
	return out
}

func (a *App) SessionCandidates(includeArchived bool) []ArgCandidate {
	if a.Store == nil {
		return nil
	}
	var (
		ss  []*schema.Session
		err error
	)
	if includeArchived {
		ss, err = a.Store.ListSessions(a.Root, 50, true)
	} else {
		ss, err = a.Store.ListConversationSessions(a.Root, 50, false)
	}
	if err != nil {
		return nil
	}
	out := make([]ArgCandidate, 0, len(ss))
	for _, s := range ss {
		if includeArchived && !s.Archived {
			continue
		}
		title := nonEmptyOr(s.Title, nonEmptyOr(s.FirstUserMessage, nonEmptyOr(s.Preview, "(untitled)")))
		out = append(out, ArgCandidate{Value: s.ID, Desc: truncate(title, 52), Badge: s.Model})
	}
	return out
}

func (a *App) confirmCustomShell(shellCmd string) bool {
	if a.permEngine == nil {
		return false
	}
	// Evaluate non-interactively (AskFn=nil) so rules, bashAllow, and
	// bypassPermissions authorize safely without blocking the Bubble Tea UI loop.
	res := a.permEngine.EvaluateNonInteractive(permissions.ToolCall{
		Tool: "bash",
		Args: map[string]any{"command": shellCmd},
	}, shellCmd)
	return res.Tier >= permissions.TierAllowOnce
}

func (a *App) RunCustomCommand(name, args string) (string, bool) {
	a.mu.Lock()
	customs := append([]commands.Command(nil), a.Custom...)
	a.mu.Unlock()
	cmd, ok := commands.Find(customs, name)
	if !ok {
		return "", false
	}
	out, err := a.expandCustomCommand(context.Background(), cmd, args)
	if err != nil {
		return "command expansion failed: " + err.Error(), true
	}
	return out, true
}

func (a *App) expandCustomCommand(ctx context.Context, cmd commands.Command, args string) (string, error) {
	return commands.Expand(cmd, commands.ExpandOptions{
		ProjectRoot:  a.Root,
		Args:         args,
		ConfirmShell: a.confirmCustomShell,
		Context:      ctx,
	})
}

func (a *App) trackEphemeralAttachment(path string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ephemeral || a.sessionID == "" {
		return
	}
	if a.clipboardEphemeral == nil {
		a.clipboardEphemeral = make(map[string][]string)
	}
	a.clipboardEphemeral[a.sessionID] = append(a.clipboardEphemeral[a.sessionID], path)
}

func (a *App) resolveAttachments(prompt string) ([]schema.AttachmentData, error) {
	var canRead func(string) bool
	if a.permEngine != nil {
		canRead = a.permEngine.ReadPathAllowed
	}
	allowOutside := func(path string) bool {
		if a.permEngine != nil && a.permEngine.PathWithinWorkspace(path) {
			return true
		}
		// Clipboard images are explicit user-selected attachments created by
		// affer itself in the private data directory.
		attachmentsDir := filepath.Join(a.dataDir, "attachments")
		rel, err := filepath.Rel(paths.CanonicalPath(attachmentsDir), paths.CanonicalPath(path))
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	blobDir := ""
	if a.dataDir != "" {
		blobDir = filepath.Join(a.dataDir, "attachments")
	}
	return tools.ResolveAttachmentsWithOptions(a.Root, prompt, nil, tools.ResolveAttachmentOptions{CanRead: canRead, AllowOutside: allowOutside, BlobDir: blobDir, TrackBlob: a.trackEphemeralAttachment, Ephemeral: a.ephemeral})
}
