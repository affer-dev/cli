package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/affer-dev/affer/internal/agent"
	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/checkpoint"
	afercontext "github.com/affer-dev/affer/internal/context"
	"github.com/affer-dev/affer/internal/eventbus"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/sandbox"
	"github.com/affer-dev/affer/internal/server"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
)

// cmdServe implements `affer serve [--port N] [--sandbox <mode>] [--map-budget <n>]`.
func (c *CLI) cmdServe(args []string) int {
	port := 3457
	sandboxMode := ""
	var mapBudget int
	var mapBudgetSet bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		key, after, hasEq := strings.Cut(a, "=")
		switch {
		case a == "--port":
			if i+1 >= len(args) {
				fmt.Fprintln(c.err(), "affer serve: --port requires a value")
				return ExitUsage
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 || n > 65535 {
				fmt.Fprintf(c.err(), "affer serve: invalid --port %q\n", args[i])
				return ExitUsage
			}
			port = n
		case key == "--sandbox":
			val := after
			if !hasEq {
				if i+1 >= len(args) {
					fmt.Fprintln(c.err(), "affer serve: --sandbox requires a value")
					return ExitUsage
				}
				i++
				val = args[i]
			}
			mode, err := sandbox.ParseMode(val)
			if err != nil {
				fmt.Fprintf(c.err(), "affer serve: %v\n", err)
				return ExitUsage
			}
			sandboxMode = string(mode)
		case key == "--map-budget":
			val := after
			if !hasEq {
				if i+1 >= len(args) {
					fmt.Fprintln(c.err(), "affer serve: --map-budget requires a value")
					return ExitUsage
				}
				i++
				val = args[i]
			}
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || n < 0 {
				fmt.Fprintf(c.err(), "affer serve: invalid --map-budget %q\n", val)
				return ExitUsage
			}
			mapBudget = n
			mapBudgetSet = true
		case a == "--offline":
			c.Offline = true
		default:
			fmt.Fprintf(c.err(), "affer serve: unknown flag %q\n", a)
			return ExitUsage
		}
	}
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "affer: %v\n", err)
		return ExitError
	}
	if sandboxMode != "" {
		cp := *cfg
		cp.Sandbox.Mode = sandboxMode
		cfg = &cp
	}
	if mapBudgetSet {
		cp := *cfg
		cp.MapBudget = mapBudget
		cfg = &cp
	}
	if c.Offline {
		cp := *cfg
		cp.Offline = true
		cp.Telemetry.Enabled = false
		cp.Telemetry.Mode = "off"
		cp.Telemetry.Endpoint = ""
		cfg = &cp
	}
	st, err := store.Open(dbPath(cfg))
	if err != nil {
		fmt.Fprintf(c.err(), "affer: cannot open database: %v\n", err)
		return ExitError
	}
	defer st.Close()

	root := projectDir()
	model := c.resolveModel(cfg, "", st)
	perm := buildPermissionEngine(cfg, nil, root)
	bus := eventbus.NewBus()
	defer bus.Close()
	if c.telemetry == nil {
		c.telemetry = c.newTelemetry(cfg)
	}
	tel := c.telemetry
	registry := tools.NewRegistry()
	registerTaskProfiles(registry, root)
	ctx := context.Background()
	mcpClient := startMCPServers(ctx, cfg, "", registry)
	if mcpClient != nil {
		defer mcpClient.Close()
	}
	lspMgr := startLSPServers(ctx, root, cfg)
	if lspMgr != nil {
		defer lspMgr.Close()
	}

	resolver := func(modelRef string) (ai.Provider, aiPrice, error) {
		return resolveVia(cfg, modelRef)
	}
	summarizerModel := cfg.SmallModel.String()
	if agCfg, ok := cfg.Agents["summarizer"]; ok && !agCfg.Model.IsZero() {
		summarizerModel = agCfg.Model.String()
	}
	memLoader := func(r string) ([]afercontext.MemoryFile, error) {
		return afercontext.Load(afercontext.Options{
			Root:           r,
			Home:           paths.GlobalConfigDir(),
			ContextPaths:   cfg.ContextPaths,
			AdditionalDirs: cfg.Permissions.AdditionalDirectories,
		})
	}
	ag := agent.New(agent.Options{
		Model:                model,
		TitleModel:           cfg.Agents["title"].Model.String(),
		SystemAppend:         "You are running in HTTP server mode.",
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
		Stderr:               c.err(),
		Store:                st,
		Bus:                  bus,
		ShellHooks:           parseHooksFromConfig(cfg.Hooks),
		Perm:                 perm,
		Registry:             registry,
		AutoCompact:          cfg.AutoCompact,
		Skills:               loadSkills(root),
		DataDir:              c.effectiveDataDir(cfg),
		MapBudget:            cfg.MapBudget,
		Offline:              cfg.Offline,
		Telemetry:            tel,
		SessionKind:          "serve",
		Hooks: agent.Hooks{
			HarnessLoader:     func() *harness.Spec { return harness.LoadForProject(root) },
			ResolveProvider:   resolver,
			MemoryLoader:      memLoader,
			SubtreeLoader:     afercontext.LoadSubtree,
			CompactSummarizer: makeAgentSummarizer(summarizerModel, resolver),
			Diagnostics:       lspDiagnosticsFn(lspMgr),
			OnBeforeFileWrite: func(sessionID, p string) {
				_, _ = checkpoint.SnapshotBefore(st, sessionID, "", p)
			},
			OnFileWrite: func(sessionID, p string) {
				_, _ = checkpoint.SnapshotAfter(st, sessionID, "", p)
				lspOnWriteFn(lspMgr)(p)
			},
			Task:            makeTaskFn(root, model, st, bus, perm, registry, resolver, cfg, tel),
			TaskWithParent:  makeTaskFnWithParent(root, model, st, bus, perm, registry, resolver, cfg, tel),
			TaskWithContext: makeTaskFnWithContext(root, model, st, bus, perm, registry, resolver, cfg, tel),
			AskPermission: func(call permissions.ToolCall, preview string) (permissions.Tier, error) {
				return permissions.TierDeny, server.ErrPermissionRequired
			},
		},
	})

	srv := server.New(server.ServerDeps{
		Runner:     server.RealAgent{A: ag},
		Store:      st,
		ProjectDir: root,
	})
	fmt.Fprintf(c.out(), "affer server listening on 127.0.0.1:%d\n", port)
	if err := srv.Serve(port); err != nil {
		fmt.Fprintf(c.err(), "affer: %v\n", err)
		return ExitError
	}
	return ExitOK
}
