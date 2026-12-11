// Package runtime assembles the shared affer execution stack (store,
// permissions, event bus, telemetry, tools registry, MCP/LSP managers,
// provider resolver, harness, skills, hooks, and agent) used by headless
// `affer run`, HTTP `affer serve`, and interactive `affer tui`.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/affer-dev/affer/internal/compact"
	"github.com/affer-dev/affer/internal/config"
	afercontext "github.com/affer-dev/affer/internal/context"
	"github.com/affer-dev/affer/internal/eventbus"
	"github.com/affer-dev/affer/internal/fsutil"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/hooks"
	"github.com/affer-dev/affer/internal/local"
	"github.com/affer-dev/affer/internal/lsp"
	"github.com/affer-dev/affer/internal/mcp"
	"github.com/affer-dev/affer/internal/modelselect"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/skills"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/subagents"
	"github.com/affer-dev/affer/internal/telemetry"
	"github.com/affer-dev/affer/internal/tools"
)

// Options configures a single assembled affer runtime.
type Options struct {
	Config     *config.Config
	DataDir    string
	ProjectDir string
	Stderr     io.Writer

	SessionKind    string // "run" | "serve" | "tui"
	Originator     string // "affer-cli" | "affer-tui"
	Ephemeral      bool
	ExplicitModel  string
	SystemPrompt   string
	SystemAppend   string
	MaxRounds      int
	ExtraMCPConfig string
	MCPTimeout     time.Duration
	LSPTimeout     time.Duration

	// Permission overrides layered on top of cfg.Permissions.
	PermMode        permissions.Mode
	SkipPerms       bool
	AllowedTools    []string
	DisallowedTools []string
	AdditionalDirs  []string

	// Optional pre-built or mode-specific dependencies.
	Store            *store.Store
	Telemetry        *telemetry.Recorder
	TelemetryVersion string
	DisableTelemetry bool
	CatalogFn        func() map[string]schema.ModelPrice

	Ask                   func([]tools.AskQuestion) ([]tools.AskAnswer, error)
	AskPermission         func(permissions.ToolCall, string) (permissions.Tier, error)
	AskSubagentPermission func(label string, call permissions.ToolCall, preview string) (permissions.Tier, error)
	OnSubagentEvent       func(SubagentEvent)
	SessionIDFallback     func() string
	ActiveModelFn         func() string
	HarnessLoader         func() *harness.Spec
}

// Runtime holds the fully wired runtime stack shared by run, serve, and tui.
type Runtime struct {
	Config          *config.Config
	DataDir         string
	ProjectDir      string
	Model           string
	TitleModel      string
	SummarizerModel string

	Store       *store.Store
	Bus         *eventbus.Bus
	Telemetry   *telemetry.Recorder
	Perm        *permissions.Engine
	Registry    *tools.Registry
	MCP         *mcp.Client
	LSP         *lsp.Manager
	Harness     *harness.Spec
	Skills      []skills.Skill
	ResolveProv func(modelRef string) (ai.Provider, schema.ModelPrice, error)
	Diagnostics func(path string) (string, error)
	OnFileWrite func(sessionID, path string)
	Agent       *agent.Agent

	ownsStore     bool
	ownsTelemetry bool
}

// Assemble builds the complete runtime stack from opts so run, serve, and tui
// share one wiring path. Callers must call Close() when finished.
func Assemble(ctx context.Context, opts Options) (*Runtime, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := opts.Config
	if cfg == nil {
		loaded, err := config.Load(config.Options{Dir: "."})
		if err != nil {
			return nil, err
		}
		cfg = loaded
	}

	root := strings.TrimSpace(opts.ProjectDir)
	if root == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		root = wd
		if pr := paths.FindProjectRoot(wd); pr != "" {
			root = pr
		}
	}

	dataDir := EffectiveDataDir(opts.DataDir, cfg)
	if cfg.Data.Directory == "" && dataDir != "" {
		cp := *cfg
		cp.Data.Directory = dataDir
		cfg = &cp
	}

	st := opts.Store
	ownsStore := false
	if st == nil {
		opened, err := store.Open(paths.DefaultDBPath(dataDir))
		if err != nil {
			return nil, fmt.Errorf("cannot open database: %w", err)
		}
		st = opened
		ownsStore = true
	}

	originator := opts.Originator
	if originator == "" {
		originator = "affer-cli"
	}

	model := ResolveInitialModel(cfg, dataDir, opts.ExplicitModel, st)
	auth, _ := config.LoadAuth(paths.AuthPath())

	titleModel := resolveAuxModel(cfg, auth, "title", "", false)
	if opts.SessionKind == "tui" && titleModel == "" {
		if sm := cfg.SmallModel.String(); sm != "" && modelselect.IsModelConnected(cfg, auth, sm) {
			titleModel = sm
		}
	}
	summarizerModel := resolveAuxModel(cfg, auth, "summarizer", cfg.SmallModel.String(), true)
	if summarizerModel == "" {
		summarizerModel = model
	}

	perm := BuildPermissionEngine(cfg, root, opts.PermMode, opts.SkipPerms, opts.AllowedTools, opts.DisallowedTools, opts.AdditionalDirs)
	bus := eventbus.NewBus()

	tel := opts.Telemetry
	ownsTelemetry := false
	if tel == nil && !opts.DisableTelemetry && !cfg.Offline {
		tel = telemetry.NewRecorder(&cfg.Telemetry, dataDir, opts.TelemetryVersion)
		ownsTelemetry = true
	}

	activeModel := func() string {
		if opts.ActiveModelFn != nil {
			if m := strings.TrimSpace(opts.ActiveModelFn()); m != "" {
				return m
			}
		}
		return model
	}

	resolver := func(modelRef string) (ai.Provider, schema.ModelPrice, error) {
		if strings.TrimSpace(modelRef) == "" {
			modelRef = activeModel()
		}
		var extra map[string]schema.ModelPrice
		if opts.CatalogFn != nil {
			extra = opts.CatalogFn()
		}
		return ResolveProvider(cfg, dataDir, modelRef, extra)
	}

	registry := tools.NewRegistry()
	RegisterTaskProfiles(registry, root)

	loadHarness := opts.HarnessLoader
	if loadHarness == nil {
		loadHarness = func() *harness.Spec { return harness.LoadForProject(root) }
	}

	var (
		mcpClient    *mcp.Client
		lspMgr       *lsp.Manager
		spec         *harness.Spec
		loadedSkills []skills.Skill
		initWG       sync.WaitGroup
	)
	initWG.Add(4)
	go func() {
		defer initWG.Done()
		mcpCtx := ctx
		if opts.MCPTimeout > 0 {
			var mcpCancel context.CancelFunc
			mcpCtx, mcpCancel = context.WithTimeout(ctx, opts.MCPTimeout)
			defer mcpCancel()
		}
		mcpClient = StartMCPServers(mcpCtx, cfg, opts.ExtraMCPConfig, registry)
	}()
	go func() {
		defer initWG.Done()
		lspCtx := ctx
		if opts.LSPTimeout > 0 {
			var lspCancel context.CancelFunc
			lspCtx, lspCancel = context.WithTimeout(ctx, opts.LSPTimeout)
			defer lspCancel()
		}
		lspMgr = StartLSPServers(lspCtx, root, cfg)
	}()
	go func() {
		defer initWG.Done()
		spec = loadHarness()
	}()
	go func() {
		defer initWG.Done()
		loadedSkills = LoadSkills(root)
	}()
	initWG.Wait()

	memLoader := MemoryLoaderWithDataDir(cfg, dataDir, opts.AdditionalDirs...)

	lspWrite := LSPOnWriteFn(lspMgr)
	diagFn := LSPDiagnosticsFn(lspMgr)
	onFileWrite := func(sessionID, p string) {
		if sessionID == "" && opts.SessionIDFallback != nil {
			sessionID = opts.SessionIDFallback()
		}
		_, _ = checkpoint.SnapshotAfter(st, sessionID, "", p)
		lspWrite(p)
	}

	stderr := opts.Stderr
	if stderr == nil {
		stderr = io.Discard
	}

	taskWithContext := MakeTaskFnWithContext(TaskOptions{
		Root:                  root,
		ActiveModel:           activeModel,
		Originator:            originator,
		Ephemeral:             opts.Ephemeral,
		Store:                 st,
		Bus:                   bus,
		Perm:                  perm,
		Registry:              registry,
		Resolver:              resolver,
		Config:                cfg,
		Telemetry:             tel,
		HarnessLoader:         loadHarness,
		AskPermission:         opts.AskPermission,
		AskSubagentPermission: opts.AskSubagentPermission,
		OnSubagentEvent:       opts.OnSubagentEvent,
	})
	taskWithParent := func(parentSessionID, parentTurnID string, req tools.TaskRequest) (string, error) {
		return taskWithContext(context.Background(), parentSessionID, parentTurnID, req)
	}
	taskSimple := func(req tools.TaskRequest) (string, error) {
		return taskWithParent("", "", req)
	}

	ag := agent.New(agent.Options{
		Model:                model,
		TitleModel:           titleModel,
		System:               opts.SystemPrompt,
		SystemAppend:         opts.SystemAppend,
		MaxRounds:            opts.MaxRounds,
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
		Stderr:               stderr,
		Store:                st,
		Bus:                  bus,
		ShellHooks:           ParseConfigHooks(cfg.Hooks),
		Perm:                 perm,
		Registry:             registry,
		DataDir:              dataDir,
		MapBudget:            cfg.MapBudget,
		Offline:              cfg.Offline,
		AutoCompact:          cfg.AutoCompact,
		Skills:               loadedSkills,
		Telemetry:            tel,
		SessionKind:          opts.SessionKind,
		Ephemeral:            opts.Ephemeral,
		Hooks: agent.Hooks{
			HarnessLoader:   loadHarness,
			ResolveProvider: resolver,
			MemoryLoader:    memLoader,
			SubtreeLoader: func(r, touched string) []afercontext.MemoryFile {
				return afercontext.LoadSubtreeWithProjectMemory(r, dataDir, touched)
			},
			CompactSummarizer: MakeSummarizer(summarizerModel, resolver),
			Ask:               opts.Ask,
			AskPermission:     opts.AskPermission,
			Diagnostics:       diagFn,
			OnBeforeFileWrite: func(sessionID, p string) {
				_, _ = checkpoint.SnapshotBefore(st, sessionID, "", p)
			},
			OnFileWrite:     onFileWrite,
			Task:            taskSimple,
			TaskWithParent:  taskWithParent,
			TaskWithContext: taskWithContext,
		},
	})

	return &Runtime{
		Config:          cfg,
		DataDir:         dataDir,
		ProjectDir:      root,
		Model:           model,
		TitleModel:      titleModel,
		SummarizerModel: summarizerModel,
		Store:           st,
		Bus:             bus,
		Telemetry:       tel,
		Perm:            perm,
		Registry:        registry,
		MCP:             mcpClient,
		LSP:             lspMgr,
		Harness:         spec,
		Skills:          loadedSkills,
		ResolveProv:     resolver,
		Diagnostics:     diagFn,
		OnFileWrite:     onFileWrite,
		Agent:           ag,
		ownsStore:       ownsStore,
		ownsTelemetry:   ownsTelemetry,
	}, nil
}

// Close releases MCP, LSP, bus, and any Store/Telemetry owned by Runtime.
func (r *Runtime) Close() {
	if r == nil {
		return
	}
	var closeWG sync.WaitGroup
	if r.MCP != nil {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			r.MCP.Close()
		}()
	}
	if r.LSP != nil {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			r.LSP.Close()
		}()
	}
	if r.ownsTelemetry && r.Telemetry != nil {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			r.Telemetry.Close()
		}()
	}
	closeWG.Wait()
	if r.Bus != nil {
		r.Bus.Close()
	}
	if r.ownsStore && r.Store != nil {
		r.Store.Close()
	}
}

// EffectiveDataDir returns the resolved data directory in precedence order:
// explicit override -> cfg.Data.Directory -> paths.DataDir().
func EffectiveDataDir(explicit string, cfg *config.Config) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	if cfg != nil && strings.TrimSpace(cfg.Data.Directory) != "" {
		return cfg.Data.Directory
	}
	return paths.DataDir()
}

// ResolveInitialModel resolves the initial model ref honoring --offline,
// explicit overrides, affer.json, tui-state.json, and recent sessions.
func ResolveInitialModel(cfg *config.Config, dataDir, explicit string, st *store.Store) string {
	var sessModels []string
	if strings.TrimSpace(explicit) == "" && (cfg == nil || cfg.Model.IsZero()) && st != nil {
		if sessList, err := st.ListSessionsWithFilter(store.ListSessionsFilter{AllProjects: true, Limit: 15, SortBy: "updated"}); err == nil {
			for _, s := range sessList {
				if s.Model != "" {
					sessModels = append(sessModels, s.Model)
				}
			}
		}
	}
	return modelselect.ResolveInitial(modelselect.ResolveOptions{
		ExplicitModel: explicit,
		Cfg:           cfg,
		DataDir:       dataDir,
		SessionModels: sessModels,
	})
}

func resolveAuxModel(cfg *config.Config, auth config.AuthStore, agentKey, fallback string, allowFallback bool) string {
	if cfg == nil {
		return ""
	}
	if agCfg, ok := cfg.Agents[agentKey]; ok && !agCfg.Model.IsZero() {
		return agCfg.Model.String()
	}
	if allowFallback && fallback != "" && modelselect.IsModelConnected(cfg, auth, fallback) {
		return fallback
	}
	return ""
}

// AIProviderConfig maps a config provider entry and catalog metadata to an
// ai.ProviderConfig.
func AIProviderConfig(name string, p *config.ProviderConfig, dataDir string, extraCatalog map[string]schema.ModelPrice) ai.ProviderConfig {
	out := ai.ProviderConfig{Name: name, Models: map[string]schema.ModelPrice{}}
	if p != nil {
		out.Type = string(p.Type)
		out.BaseURL = p.BaseURL
		// Leave out.APIKey empty here so callers resolve credentials through
		// config.ResolveKey (honoring env precedence and ${VAR} expansion).
		out.Headers = p.ResolveHeaders(os.Getenv)
		out.Disabled = p.Disabled
	}
	if preset, ok := ai.Presets[name]; ok {
		if out.Type == "" {
			out.Type = preset.Type
		}
		if out.BaseURL == "" {
			out.BaseURL = preset.BaseURL
		}
		if out.EnvVar == "" {
			out.EnvVar = preset.EnvVar
		}
		out.NoAuth = preset.NoAuth
	}
	if out.Type == "" {
		out.Type = "openai-compatible"
	}
	if dataDir == "" {
		dataDir = paths.DataDir()
	}
	catalog := ai.EffectiveCatalog(dataDir)
	if len(extraCatalog) > 0 {
		catalog = ai.MergeCatalog(catalog, extraCatalog)
	}
	for ref, price := range catalog {
		provider, modelID := ai.ParseModelRef(ref)
		if provider == name && modelID != "" {
			out.Models[modelID] = price
		}
	}
	if p != nil {
		for _, configured := range p.Models {
			modelID := strings.TrimSpace(configured)
			if modelID == "" {
				continue
			}
			if provider, bare := ai.ParseModelRef(modelID); provider == name && bare != "" {
				modelID = bare
			}
			if _, ok := out.Models[modelID]; !ok {
				out.Models[modelID] = schema.ModelPrice{
					ContextWindow:    200000,
					DefaultMaxTokens: 131072,
					PricingUnknown:   true,
				}
			}
		}
	}
	return out
}

// ResolveProvider builds a provider and pricing metadata for modelRef across
// run, serve, and tui, enforcing offline endpoint checks and credential lookup.
func ResolveProvider(cfg *config.Config, dataDir, modelRef string, extraCatalog map[string]schema.ModelPrice) (ai.Provider, schema.ModelPrice, error) {
	if strings.TrimSpace(modelRef) == "" {
		modelRef = modelselect.ResolveInitial(modelselect.ResolveOptions{Cfg: cfg, DataDir: EffectiveDataDir(dataDir, cfg)})
	}
	if strings.TrimSpace(modelRef) == "" {
		return nil, schema.ModelPrice{}, fmt.Errorf("no model configured and no connected provider found; set \"model\" in affer.json or run `afference auth login <provider>`")
	}
	providerName, modelID := ai.ParseModelRef(modelRef)
	if providerName == "" || modelID == "" {
		return nil, schema.ModelPrice{}, fmt.Errorf("model %q is missing a provider prefix (want provider/model)", modelRef)
	}
	auth, _ := config.LoadAuth(paths.AuthPath())
	var provCfg *config.ProviderConfig
	var hasProv bool
	if cfg != nil {
		provCfg, hasProv = cfg.Providers[providerName]
	}
	effDataDir := EffectiveDataDir(dataDir, cfg)
	aiCfg := AIProviderConfig(providerName, provCfg, effDataDir, extraCatalog)
	if hasProv && provCfg != nil && provCfg.Disabled {
		return nil, schema.ModelPrice{}, fmt.Errorf("provider %q is disabled in config", providerName)
	}
	if !hasProv {
		if _, isPreset := ai.Presets[providerName]; !isPreset {
			return nil, schema.ModelPrice{}, fmt.Errorf("unknown provider %q", providerName)
		}
	}
	if err := local.CheckEndpointAllowed(aiCfg.BaseURL, cfg != nil && cfg.Offline); err != nil {
		return nil, schema.ModelPrice{}, err
	}
	if !aiCfg.NoAuth && aiCfg.APIKey == "" {
		rr := config.ResolveKey(providerName, cfg, auth, paths.AuthPath())
		if rr.Err != nil {
			return nil, schema.ModelPrice{}, fmt.Errorf("load credentials for provider %q: %w", providerName, rr.Err)
		}
		if rr.Key == "" {
			hint := aiCfg.EnvVar
			if hint == "" {
				hint = "AFFER_" + strings.ToUpper(providerName) + "_API_KEY"
			}
			return nil, schema.ModelPrice{}, fmt.Errorf("no API key for provider %q; set %s or run `afference auth login %s`", providerName, hint, providerName)
		}
		aiCfg.APIKey = rr.Key
	}
	price := ModelPrice(cfg, dataDir, aiCfg, providerName, modelID)
	aiCfg.Models[modelID] = price
	if local.IsLocalProvider(providerName, aiCfg.BaseURL) {
		mapBudget := 1500
		if cfg != nil {
			mapBudget = cfg.MapBudget
		}
		price, _ = local.EnrichModelPrice(context.Background(), providerName, aiCfg.BaseURL, modelID, price, mapBudget)
		if provCfg != nil && provCfg.SupportsImages != nil {
			price.SupportsAttachments = *provCfg.SupportsImages
		}
		aiCfg.Models[modelID] = price
	}
	prov, err := ai.NewProvider(aiCfg)
	if err != nil {
		return nil, schema.ModelPrice{}, err
	}
	return prov, price, nil
}

// ModelPrice resolves the pricing and context limits for providerName/modelID
// from aiCfg.Models, falling back to the effective catalog and safe defaults.
func isMultimodalProtocol(providerType string) bool {
	switch strings.ToLower(strings.TrimSpace(providerType)) {
	case "openai", "openai-compatible", "openai-responses", "responses", "anthropic", "gemini":
		return true
	default:
		return false
	}
}

func applyImageSupportPolicy(cfg *config.Config, aiCfg ai.ProviderConfig, providerName string, price schema.ModelPrice) schema.ModelPrice {
	if cfg != nil {
		if cp, ok := cfg.Providers[providerName]; ok && cp != nil && cp.SupportsImages != nil {
			price.SupportsAttachments = *cp.SupportsImages
			return price
		}
	}
	if !price.SupportsAttachments && price.PricingUnknown && isMultimodalProtocol(aiCfg.Type) {
		price.SupportsAttachments = true
	}
	return price
}

func ModelPrice(cfg *config.Config, dataDir string, aiCfg ai.ProviderConfig, providerName, modelID string) schema.ModelPrice {
	if p, ok := aiCfg.Models[modelID]; ok {
		return applyImageSupportPolicy(cfg, aiCfg, providerName, p)
	}
	if dataDir == "" {
		dataDir = EffectiveDataDir("", cfg)
	}
	if p, ok := ai.EffectiveCatalog(dataDir)[providerName+"/"+modelID]; ok {
		return applyImageSupportPolicy(cfg, aiCfg, providerName, p)
	}
	return applyImageSupportPolicy(cfg, aiCfg, providerName, schema.ModelPrice{
		ContextWindow:    200000,
		DefaultMaxTokens: 131072,
		PricingUnknown:   !aiCfg.NoAuth,
	})
}

// BuildPermissionEngine maps config permissions and optional overrides onto a
// permissions.Engine.
func BuildPermissionEngine(cfg *config.Config, root string, mode permissions.Mode, skipPerms bool, allow, deny, addDirs []string) *permissions.Engine {
	pc := permissions.Config{ToolModes: map[string]permissions.Mode{}, Root: root}
	var cfgPerms config.PermissionsConfig
	if cfg != nil {
		cfgPerms = cfg.Permissions
	}
	switch {
	case skipPerms:
		pc.Mode = permissions.ModeBypass
	case mode != "":
		pc.Mode = permissions.NormalizeMode(mode)
	case cfgPerms.DefaultMode != "":
		pc.Mode = permissions.NormalizeMode(permissions.Mode(cfgPerms.DefaultMode))
	default:
		pc.Mode = permissions.ModeDefault
	}
	mergedAllow := append([]string(nil), cfgPerms.Rules.Allow...)
	mergedAllow = append(mergedAllow, allow...)
	mergedDeny := append([]string(nil), cfgPerms.Rules.Deny...)
	mergedDeny = append(mergedDeny, deny...)
	mergedDirs := append([]string(nil), cfgPerms.AdditionalDirectories...)
	mergedDirs = append(mergedDirs, addDirs...)

	pc.Rules = permissions.Rules{
		Allow: mergedAllow,
		Ask:   append([]string(nil), cfgPerms.Rules.Ask...),
		Deny:  mergedDeny,
	}
	pc.BashAllow = append([]string(nil), cfgPerms.BashAllow...)
	pc.AdditionalDirs = mergedDirs
	for tool, m := range cfgPerms.Modes {
		pc.ToolModes[tool] = permissions.Mode(m)
	}
	return &permissions.Engine{Cfg: pc, Session: &permissions.Session{Allowed: map[string]bool{}}}
}

// ParseConfigHooks converts cfg.Hooks (map[string]any) into a slice of hooks.Hook.
func ParseConfigHooks(raw map[string]any) []hooks.Hook {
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

// MakeSummarizer returns a compact.Summarizer backed by resolver.
func MakeSummarizer(modelRef string, resolver func(string) (ai.Provider, schema.ModelPrice, error)) compact.Summarizer {
	if modelRef == "" || resolver == nil {
		return nil
	}
	return func(ctx context.Context, transcript string) (string, error) {
		prov, price, err := resolver(modelRef)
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
				"Preserve key decisions, active goals, modified file paths, open tasks, and unresolved errors or blockers. Be concise.",
			Messages: []schema.Message{{
				ID: store.NewUUIDv7(), Role: schema.RoleUser, TimeCreated: time.Now().UnixMilli(),
				Parts: []schema.Part{{ID: store.NewUUIDv7(), Type: schema.PartText, Text: transcript}},
			}},
			MaxTokens: maxTokens,
		})
		if err != nil {
			return "", err
		}
		return compact.CollectSummary(ctx, stream)
	}
}

// MaterializeMCPToolResult translates an MCP call outcome into a tools.Result,
// preserving server error payloads and partial binary conversion details.
func MaterializeMCPToolResult(result mcp.ToolResult, callErr error, outputDir string, supportsImages bool) tools.Result {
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
	return tools.Result{
		Output:      out,
		Attachments: materialized.Attachments,
		IsErr:       materialized.IsError || callErr != nil || conversionErr != nil,
	}
}

const (
	maxLSPNotifyBytes = 2 << 20 // 2 MiB cap for LSP didOpen/didChange notifications
	maxMCPConfigBytes = 2 << 20 // 2 MiB cap for extra MCP config files
)

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	b, _, err := fsutil.ReadBoundedRegularFile(path, maxBytes)
	return b, err
}

// StartMCPServers connects configured MCP servers and registers their tools.
func StartMCPServers(ctx context.Context, cfg *config.Config, extraMCPConfig string, registry *tools.Registry) *mcp.Client {
	if ctx == nil {
		ctx = context.Background()
	}
	var cfgs []mcp.ServerConfig
	if cfg != nil {
		names := make([]string, 0, len(cfg.MCPServers))
		for name := range cfg.MCPServers {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if mc := toMCPServerConfig(name, cfg.MCPServers[name]); mc.Transport != "" {
				cfgs = append(cfgs, mc)
			}
		}
	}
	if extraMCPConfig != "" {
		raw := strings.TrimSpace(extraMCPConfig)
		var data []byte
		if strings.HasPrefix(raw, "{") {
			data = []byte(raw)
		} else if b, err := readBoundedRegularFile(raw, maxMCPConfigBytes); err == nil {
			data = b
		}
		if len(data) > 0 {
			var doc struct {
				MCPServers map[string]*config.MCPServerConfig `json:"mcpServers"`
			}
			if json.Unmarshal(data, &doc) == nil && len(doc.MCPServers) > 0 {
				names := make([]string, 0, len(doc.MCPServers))
				for name := range doc.MCPServers {
					names = append(names, name)
				}
				sort.Strings(names)
				for _, name := range names {
					if mc := toMCPServerConfig(name, doc.MCPServers[name]); mc.Transport != "" {
						cfgs = append(cfgs, mc)
					}
				}
			}
		}
	}
	if len(cfgs) == 0 {
		return nil
	}
	client := mcp.NewClient()
	client.ConnectAll(ctx, cfgs, 0)
	mcpTools := client.Tools()
	deferTools := tools.ShouldDeferMCPTools(len(mcpTools))
	for _, t := range mcpTools {
		mt := t
		def := tools.Def{Name: mt.Name, Server: mt.Server, Description: mt.Description, Params: mt.Schema}
		impl := func(tc *tools.Context, args map[string]any) tools.Result {
			cctx, cancel := context.WithTimeout(tc.GoContext(), 300*time.Second)
			defer cancel()
			callResult, callErr := client.CallToolResult(cctx, mt.Name, args)
			return MaterializeMCPToolResult(callResult, callErr, tc.OutputDir, tc.SupportsImages)
		}
		if deferTools {
			registry.AddDeferred(def, impl)
		} else {
			registry.Add(def, impl)
		}
	}
	return client
}

func toMCPServerConfig(name string, sc *config.MCPServerConfig) mcp.ServerConfig {
	if sc == nil {
		return mcp.ServerConfig{}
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
	return mc
}

// StartLSPServers starts all configured LSP servers for root.
func StartLSPServers(ctx context.Context, root string, cfg *config.Config) *lsp.Manager {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg == nil || len(cfg.LSP) == 0 {
		return nil
	}
	names := make([]string, 0, len(cfg.LSP))
	for k := range cfg.LSP {
		names = append(names, k)
	}
	sort.Strings(names)
	var cfgs []lsp.ServerConfig
	for _, name := range names {
		sc := cfg.LSP[name]
		if sc == nil || sc.Command == "" {
			continue
		}
		cfgs = append(cfgs, lsp.ServerConfig{
			Name:    name,
			Command: sc.Command,
			Args:    sc.Args,
			Env:     sc.Env,
		})
	}
	if len(cfgs) == 0 {
		return nil
	}
	mgr := lsp.NewManager(root)
	mgr.StartAll(ctx, cfgs)
	return mgr
}

// LSPDiagnosticsFn returns a diagnostics callback, or nil when mgr is nil.
func LSPDiagnosticsFn(mgr *lsp.Manager) func(string) (string, error) {
	if mgr == nil {
		return nil
	}
	return func(path string) (string, error) {
		return mgr.GetDiagnostics(path), nil
	}
}

// LSPOnWriteFn always returns a non-nil write notification callback. When mgr
// is nil it returns a no-op function so callers can invoke it unconditionally
// without panicking.
func LSPOnWriteFn(mgr *lsp.Manager) func(string) {
	if mgr == nil {
		return func(string) {}
	}
	return func(path string) {
		uri := lsp.PathToURI(path)
		if b, err := readBoundedRegularFile(path, maxLSPNotifyBytes); err == nil {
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

// LoadSkills loads built-in, global, and project skills.
func LoadSkills(root string) []skills.Skill {
	return skills.Load(filepath.Join(paths.GlobalConfigDir(), "skills"), filepath.Join(root, ".affer", "skills"))
}

// RegisterTaskProfiles loads subagent profiles and registers them on registry.
func RegisterTaskProfiles(registry *tools.Registry, root string) {
	profiles := map[string]string{}
	for _, def := range subagents.LoadAll(filepath.Join(paths.GlobalConfigDir(), "agents"), filepath.Join(root, ".affer", "agents")) {
		profiles[def.Name] = def.Description
	}
	registry.SetTaskProfiles(profiles)
}

// SubagentEvent carries live lifecycle and transcript updates for a dispatched subagent.
type SubagentEvent struct {
	Kind            string // "started" | "event" | "finished"
	SessionID       string
	CallID          string
	ParentSessionID string
	ParentTurnID    string
	Label           string
	Description     string
	Prompt          string
	Model           string
	Event           schema.AgentEvent
	Summary         string
	Status          string // "running" | "done" | "failed" | "cancelled"
	Err             error
	Cancel          context.CancelFunc
}

// TaskOptions configures the shared subagent task spawner.
type TaskOptions struct {
	Root                  string
	ActiveModel           func() string
	Originator            string
	Ephemeral             bool
	Store                 *store.Store
	Bus                   *eventbus.Bus
	Perm                  *permissions.Engine
	Registry              *tools.Registry
	Resolver              func(string) (ai.Provider, schema.ModelPrice, error)
	Config                *config.Config
	Telemetry             *telemetry.Recorder
	HarnessLoader         func() *harness.Spec
	AskPermission         func(permissions.ToolCall, string) (permissions.Tier, error)
	AskSubagentPermission func(label string, call permissions.ToolCall, preview string) (permissions.Tier, error)
	OnSubagentEvent       func(SubagentEvent)
}

// MakeTaskFnWithContext returns the shared subagent runner wired into run,
// serve, and tui.
func MakeTaskFnWithContext(opts TaskOptions) func(context.Context, string, string, tools.TaskRequest) (string, error) {
	return func(parentCtx context.Context, parentSessionID, parentTurnID string, req tools.TaskRequest) (string, error) {
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		description := strings.TrimSpace(req.Description)
		prompt := req.Prompt
		agentName := strings.TrimSpace(req.Agent)

		def, ok := subagents.Get(filepath.Join(paths.GlobalConfigDir(), "agents"), filepath.Join(opts.Root, ".affer", "agents"), agentName)
		if !ok {
			b := subagents.Builtin()
			def = &b
		}
		model := strings.TrimSpace(req.Model)
		if model == "" {
			model = strings.TrimSpace(def.Model)
		}
		if model == "" && opts.ActiveModel != nil {
			model = strings.TrimSpace(opts.ActiveModel())
		}
		if opts.Resolver != nil && model != "" {
			if _, _, err := opts.Resolver(model); err != nil {
				return "", fmt.Errorf("subagent model %q unavailable: %w", model, err)
			}
		}

		label := agentName
		if label == "" || label == "task" {
			label = "agent"
		}
		var askPerm func(permissions.ToolCall, string) (permissions.Tier, error)
		if opts.AskSubagentPermission != nil {
			askPerm = func(call permissions.ToolCall, preview string) (permissions.Tier, error) {
				return opts.AskSubagentPermission(label, call, preview)
			}
		} else if opts.AskPermission != nil {
			askPerm = opts.AskPermission
		}

		loadHarness := opts.HarnessLoader
		if loadHarness == nil {
			loadHarness = func() *harness.Spec { return harness.LoadForProject(opts.Root) }
		}
		var cfg config.Config
		if opts.Config != nil {
			cfg = *opts.Config
		}
		child := agent.New(agent.Options{
			Model:                model,
			System:               def.System,
			SystemAppend:         harness.DefaultTaskPrompt,
			ProjectDir:           opts.Root,
			ShellPath:            cfg.Shell.Path,
			ShellArgs:            append([]string(nil), cfg.Shell.Args...),
			BannedCommands:       append([]string(nil), cfg.Bash.Banned...),
			BashDefaultTimeoutMs: cfg.Bash.DefaultTimeoutMs,
			BashMaxTimeoutMs:     cfg.Bash.MaxTimeoutMs,
			SandboxMode:          cfg.Sandbox.Mode,
			SandboxAllowNet:      cfg.Sandbox.AllowNetwork,
			SandboxExtraDirs:     append([]string(nil), cfg.Sandbox.ExtraWritable...),
			Stderr:               io.Discard,
			Store:                opts.Store,
			Bus:                  opts.Bus,
			Perm:                 opts.Perm,
			Registry:             opts.Registry,
			MaxRounds:            def.MaxRounds,
			MaxTokens:            cfg.AgentTuning(agentName).MaxTokens,
			ReasoningEffort:      cfg.AgentTuning(agentName).ReasoningEffort,
			IsSubagent:           true,
			SessionAllowedTools:  def.Tools,
			Skills:               LoadSkills(opts.Root),
			Telemetry:            opts.Telemetry,
			SessionKind:          "subagent",
			Ephemeral:            opts.Ephemeral,
			Hooks: agent.Hooks{
				HarnessLoader:   loadHarness,
				ResolveProvider: opts.Resolver,
				AskPermission:   askPerm,
				OnBeforeFileWrite: func(sessionID, p string) {
					_, _ = checkpoint.SnapshotBefore(opts.Store, sessionID, "", p)
				},
				OnFileWrite: func(sessionID, p string) {
					_, _ = checkpoint.SnapshotAfter(opts.Store, sessionID, "", p)
				},
			},
		})
		sessID := store.NewUUIDv7()
		now := time.Now().UnixMilli()
		rootSessionID := sessID
		depth := 0
		if parentSessionID != "" {
			rootSessionID = parentSessionID
			depth = 1
			if parent, perr := opts.Store.GetSession(parentSessionID); perr == nil {
				if parent.SessionID != "" {
					rootSessionID = parent.SessionID
				}
				depth = parent.AgentDepth + 1
			}
		}
		harnessVer := ""
		if sp := loadHarness(); sp != nil {
			harnessVer = sp.Version
		}
		if _, err := opts.Store.CreateSession(&schema.Session{
			ID:              sessID,
			ParentID:        parentSessionID,
			ParentSessionID: rootSessionID,
			SessionID:       rootSessionID,
			Title:           description,
			ProjectDir:      opts.Root,
			Model:           model,
			Source:          "subagent",
			Originator:      opts.Originator,
			HistoryMode:     "paginated",
			AgentRole:       agentName,
			AgentNickname:   description,
			AgentDepth:      depth,
			HarnessVersion:  harnessVer,
			TimeCreated:     now,
			TimeUpdated:     now,
			RecencyAt:       now,
		}); err != nil {
			return "", err
		}
		if parentSessionID != "" {
			_ = opts.Store.UpsertSpawnEdge(&schema.SpawnEdge{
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
		if opts.OnSubagentEvent != nil {
			opts.OnSubagentEvent(SubagentEvent{
				Kind:            "started",
				SessionID:       sessID,
				CallID:          req.CallID,
				ParentSessionID: parentSessionID,
				ParentTurnID:    parentTurnID,
				Label:           label,
				Description:     description,
				Prompt:          prompt,
				Model:           model,
				Status:          "running",
				Cancel:          cancel,
			})
		}
		ch, err := child.RunSession(ctx, sessID, prompt, nil)
		if err != nil {
			if parentSessionID != "" {
				_ = opts.Store.UpsertSpawnEdge(&schema.SpawnEdge{
					ParentSessionID: parentSessionID,
					ParentTurnID:    parentTurnID,
					ChildSessionID:  sessID,
					AgentRole:       agentName,
					AgentNickname:   description,
					Depth:           depth,
					Status:          "failed",
				})
			}
			if opts.OnSubagentEvent != nil {
				opts.OnSubagentEvent(SubagentEvent{
					Kind:            "finished",
					SessionID:       sessID,
					ParentSessionID: parentSessionID,
					ParentTurnID:    parentTurnID,
					Label:           label,
					Description:     description,
					Prompt:          prompt,
					Model:           model,
					Status:          "failed",
					Err:             err,
				})
			}
			return "", err
		}
		evCh := ch
		if opts.OnSubagentEvent != nil {
			tap := make(chan schema.AgentEvent, 64)
			go func() {
				defer close(tap)
				for ev := range ch {
					opts.OnSubagentEvent(SubagentEvent{
						Kind:            "event",
						SessionID:       sessID,
						CallID:          req.CallID,
						ParentSessionID: parentSessionID,
						ParentTurnID:    parentTurnID,
						Label:           label,
						Description:     description,
						Model:           model,
						Event:           ev,
					})
					tap <- ev
				}
			}()
			evCh = tap
		}
		summary, taskErr := agent.CollectTaskResult(evCh)
		status := "completed"
		uiStatus := "done"
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(taskErr, context.Canceled) {
			status = "cancelled"
			uiStatus = "cancelled"
		} else if taskErr != nil {
			status = "failed"
			uiStatus = "failed"
		}
		if parentSessionID != "" {
			_ = opts.Store.UpsertSpawnEdge(&schema.SpawnEdge{
				ParentSessionID: parentSessionID,
				ParentTurnID:    parentTurnID,
				ChildSessionID:  sessID,
				AgentRole:       agentName,
				AgentNickname:   description,
				Depth:           depth,
				Status:          status,
			})
		}
		if opts.OnSubagentEvent != nil {
			opts.OnSubagentEvent(SubagentEvent{
				Kind:            "finished",
				SessionID:       sessID,
				CallID:          req.CallID,
				ParentSessionID: parentSessionID,
				ParentTurnID:    parentTurnID,
				Label:           label,
				Description:     description,
				Prompt:          prompt,
				Model:           model,
				Summary:         summary,
				Status:          uiStatus,
				Err:             taskErr,
			})
		}
		return summary, taskErr
	}
}

// MemoryLoader returns the shared AFFER.md/CLAUDE.md memory loader for cfg.
func MemoryLoader(cfg *config.Config, extraDirs ...string) func(string) ([]afercontext.MemoryFile, error) {
	return MemoryLoaderWithDataDir(cfg, EffectiveDataDir("", cfg), extraDirs...)
}

// MemoryLoaderWithDataDir returns the shared memory loader bound to a specific dataDir
// for persistent cross-session project memories.
func MemoryLoaderWithDataDir(cfg *config.Config, dataDir string, extraDirs ...string) func(string) ([]afercontext.MemoryFile, error) {
	var ctxPaths, addDirs []string
	if cfg != nil {
		ctxPaths = cfg.ContextPaths
		addDirs = append(addDirs, cfg.Permissions.AdditionalDirectories...)
	}
	addDirs = append(addDirs, extraDirs...)
	effDataDir := EffectiveDataDir(dataDir, cfg)
	return func(r string) ([]afercontext.MemoryFile, error) {
		return afercontext.Load(afercontext.Options{
			Root:           r,
			Home:           paths.GlobalConfigDir(),
			DataDir:        effDataDir,
			ContextPaths:   ctxPaths,
			AdditionalDirs: addDirs,
		})
	}
}
