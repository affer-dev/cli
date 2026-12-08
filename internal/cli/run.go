package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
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
	"github.com/affer-dev/affer/internal/lsp"
	"github.com/affer-dev/affer/internal/mcp"
	"github.com/affer-dev/affer/internal/modelselect"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/sandbox"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/subagents"
	"github.com/affer-dev/affer/internal/telemetry"
	"github.com/affer-dev/affer/internal/tools"
	"github.com/affer-dev/affer/internal/tui"
)

// RunFlags holds the parsed flags for `affer run`.
type RunFlags struct {
	Prompt             string
	Resume             string
	Fork               string
	ForkSet            bool
	Continue           bool
	SessionID          string
	Print              bool
	Quiet              bool
	Usage              bool
	OutputFormat       string // text | json | stream-json
	InputFormat        string
	MaxTurns           int
	Model              string
	PermMode           string
	SandboxMode        string
	MapBudget          int
	MapBudgetSet       bool
	Offline            bool
	SkipPerms          bool
	IncludePartial     bool
	AllowedTools       []string
	DisallowedTools    []string
	AddDirs            []string
	Images             []string
	AppendSystemPrompt string
	SystemPrompt       string
	MCPConfig          string
	ConfigPath         string
	Ephemeral          bool
	Last               bool
	Name               string
	AllProjects        bool
}

// parseRunFlags parses `affer run` arguments. Unknown flags are usage errors.
func parseRunFlags(args []string, stdout, stderr io.Writer) (*RunFlags, int) {
	f := &RunFlags{OutputFormat: "text", InputFormat: "text"}
	var positional []string
	bad := func(format string, a any) int {
		if a == nil {
			fmt.Fprintln(stderr, "affer run: "+format)
		} else {
			fmt.Fprintf(stderr, "affer run: "+format+"\n", a)
		}
		return ExitUsage
	}
	splitList := func(s string) []string {
		var out []string
		for _, part := range strings.Split(s, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		val := func(what string) (string, bool) {
			if _, after, ok := strings.Cut(a, "="); ok {
				return after, true
			}
			if i+1 >= len(args) {
				return "", false
			}
			i++
			return args[i], true
		}
		key := a
		if k, _, ok := strings.Cut(a, "="); ok {
			key = k
		}
		switch {
		case key == "--resume":
			if _, after, ok := strings.Cut(a, "="); ok {
				f.Resume = after
			} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				f.Resume = args[i]
			} else {
				f.Resume = "latest"
			}
		case key == "--fork":
			f.ForkSet = true
			if _, after, ok := strings.Cut(a, "="); ok {
				f.Fork = after
			} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				f.Fork = args[i]
			}
		case a == "--continue" || a == "-c":
			f.Continue = true
		case key == "--session-id":
			v, ok := val("--session-id")
			if !ok {
				return nil, bad("--session-id requires a value", nil)
			}
			f.SessionID = v
		case a == "--print" || a == "-p":
			f.Print = true
		case a == "--quiet":
			f.Quiet = true
		case a == "--usage":
			f.Usage = true
		case key == "--output-format":
			v, ok := val("--output-format")
			if !ok {
				return nil, bad("--output-format requires a value", nil)
			}
			switch v {
			case "text", "json", "stream-json":
				f.OutputFormat = v
			default:
				return nil, bad("invalid --output-format %q", v)
			}
		case key == "--input-format":
			v, ok := val("--input-format")
			if !ok {
				return nil, bad("--input-format requires a value", nil)
			}
			switch v {
			case "text", "stream-json":
				f.InputFormat = v
			default:
				return nil, bad("invalid --input-format %q", v)
			}
		case key == "--max-turns":
			v, ok := val("--max-turns")
			if !ok {
				return nil, bad("--max-turns requires a value", nil)
			}
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				return nil, bad("invalid --max-turns %q", v)
			}
			f.MaxTurns = n
		case key == "--model":
			v, ok := val("--model")
			if !ok {
				return nil, bad("--model requires a value", nil)
			}
			f.Model = v
		case key == "--permission-mode":
			v, ok := val("--permission-mode")
			if !ok {
				return nil, bad("--permission-mode requires a value", nil)
			}
			f.PermMode = v
		case key == "--sandbox":
			v, ok := val("--sandbox")
			if !ok {
				return nil, bad("--sandbox requires a value", nil)
			}
			mode, err := sandbox.ParseMode(v)
			if err != nil {
				return nil, bad("%v", err)
			}
			f.SandboxMode = string(mode)
		case key == "--map-budget":
			v, ok := val("--map-budget")
			if !ok {
				return nil, bad("--map-budget requires a value", nil)
			}
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || n < 0 {
				return nil, bad("invalid --map-budget %q", v)
			}
			f.MapBudget = n
			f.MapBudgetSet = true
		case a == "--offline":
			f.Offline = true
		case a == "--dangerously-skip-permissions":
			f.SkipPerms = true
		case a == "--include-partial-messages":
			f.IncludePartial = true
		case key == "--allowed-tools":
			v, ok := val("--allowed-tools")
			if !ok {
				return nil, bad("--allowed-tools requires a value", nil)
			}
			f.AllowedTools = append(f.AllowedTools, splitList(v)...)
		case key == "--disallowed-tools":
			v, ok := val("--disallowed-tools")
			if !ok {
				return nil, bad("--disallowed-tools requires a value", nil)
			}
			f.DisallowedTools = append(f.DisallowedTools, splitList(v)...)
		case key == "--add-dir":
			v, ok := val("--add-dir")
			if !ok {
				return nil, bad("--add-dir requires a value", nil)
			}
			f.AddDirs = append(f.AddDirs, v)
		case key == "--image":
			v, ok := val(key)
			if !ok {
				return nil, bad("%s requires a value", key)
			}
			f.Images = append(f.Images, v)
		case key == "--append-system-prompt":
			v, ok := val("--append-system-prompt")
			if !ok {
				return nil, bad("--append-system-prompt requires a value", nil)
			}
			f.AppendSystemPrompt = v
		case key == "--system-prompt":
			v, ok := val("--system-prompt")
			if !ok {
				return nil, bad("--system-prompt requires a value", nil)
			}
			f.SystemPrompt = v
		case key == "--mcp-config":
			v, ok := val("--mcp-config")
			if !ok {
				return nil, bad("--mcp-config requires a value", nil)
			}
			f.MCPConfig = v
		case a == "--ephemeral":
			f.Ephemeral = true
		case a == "--last":
			f.Last = true
		case a == "--all" || a == "--all-projects":
			f.AllProjects = true
		case key == "--name":
			v, ok := val("--name")
			if !ok {
				return nil, bad("--name requires a value", nil)
			}
			f.Name = v
		case key == "--config":
			v, ok := val("--config")
			if !ok {
				return nil, bad("--config requires a value", nil)
			}
			f.ConfigPath = v
		case a == "--help" || a == "-h":
			fmt.Fprint(stdout, "usage: affer run [flags] [prompt]\n")
			return nil, ExitOK
		case a == "--":
			positional = append(positional, args[i+1:]...)
			i = len(args)
		default:
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				return nil, bad("unknown flag %q", a)
			}
			positional = append(positional, a)
		}
	}
	if len(positional) > 0 {
		f.Prompt = strings.Join(positional, " ")
	}
	return f, -1
}

// RunResult reports the outcome of a one-shot run.
type RunResult struct {
	SessionID string
	Text      string
	Reason    string
	Usage     *schema.Usage
}

// RunOnce executes a single-turn agent run, writing output per format.
// The returned int is the process exit code.
func (c *CLI) RunOnce(ctx context.Context, cfg *config.Config, flags *RunFlags) (RunResult, int) {
	st, err := store.Open(dbPath(cfg))
	if err != nil {
		fmt.Fprintf(c.err(), "affer: cannot open database: %v\n", err)
		return RunResult{}, ExitError
	}
	defer st.Close()

	if flags != nil && flags.Offline {
		c.Offline = true
		cp := *cfg
		cp.Offline = true
		cp.Telemetry.Enabled = false
		cp.Telemetry.Mode = "off"
		cp.Telemetry.Endpoint = ""
		cfg = &cp
	}

	model := c.resolveModel(cfg, flags.Model, st)
	if model == "" {
		fmt.Fprintln(c.err(), "affer: no model configured and no connected provider found; pass --model <provider/id>, set \"model\" in affer.json, or run `affer auth login <provider>`")
		return RunResult{}, ExitError
	}
	// Fail fast if the resolved primary provider/key cannot be resolved.
	initProv, _, err := c.resolveProvider(cfg, model)
	if err != nil {
		fmt.Fprintf(c.err(), "affer: %v\n", err)
		return RunResult{}, ExitError
	}
	_ = initProv.Close()
	if !flags.Ephemeral {
		modelselect.RecordRecentModel(c.effectiveDataDir(cfg), model)
	}

	sandboxMode := cfg.Sandbox.Mode
	if flags != nil && flags.SandboxMode != "" {
		cp := *cfg
		cp.Sandbox.Mode = flags.SandboxMode
		cfg = &cp
		sandboxMode = flags.SandboxMode
	}
	if flags != nil && flags.MapBudgetSet {
		cp := *cfg
		cp.MapBudget = flags.MapBudget
		cfg = &cp
	}

	root := projectDir()
	warnUntrustedProject(c, cfg)
	auth, _ := config.LoadAuth(paths.AuthPath())
	titleModel := cfg.Agents["title"].Model.String()
	if agCfg, ok := cfg.Agents["title"]; ok && !agCfg.Model.IsZero() {
		titleModel = agCfg.Model.String()
	} else if titleModel != "" && !modelselect.IsModelConnected(cfg, auth, titleModel) {
		titleModel = ""
	}
	summarizerModel := cfg.SmallModel.String()
	if agCfg, ok := cfg.Agents["summarizer"]; ok && !agCfg.Model.IsZero() {
		summarizerModel = agCfg.Model.String()
	} else if !modelselect.IsModelConnected(cfg, auth, summarizerModel) {
		summarizerModel = model
	}

	perm := buildPermissionEngine(cfg, flags, root)
	bus := eventbus.NewBus()
	defer bus.Close()
	if c.telemetry == nil {
		c.telemetry = c.newTelemetry(cfg)
	}
	tel := c.telemetry

	resolver := func(modelRef string) (ai.Provider, schema.ModelPrice, error) {
		if modelRef == "" {
			modelRef = model
		}
		return c.resolveProvider(cfg, modelRef)
	}
	summarizer := makeAgentSummarizer(summarizerModel, resolver)

	registry := tools.NewRegistry()
	registerTaskProfiles(registry, root)
	mcpClient := startMCPServers(ctx, cfg, flags.MCPConfig, registry)
	if mcpClient != nil {
		defer mcpClient.Close()
	}
	lspMgr := startLSPServers(ctx, root, cfg)
	if lspMgr != nil {
		defer lspMgr.Close()
	}

	loadHarness := func() *harness.Spec {
		return harness.LoadForProject(root)
	}
	spec := loadHarness()

	addDirs := append([]string(nil), cfg.Permissions.AdditionalDirectories...)
	addDirs = append(addDirs, flags.AddDirs...)
	memLoader := func(r string) ([]afercontext.MemoryFile, error) {
		return afercontext.Load(afercontext.Options{
			Root:           r,
			Home:           paths.GlobalConfigDir(),
			ContextPaths:   cfg.ContextPaths,
			AdditionalDirs: addDirs,
		})
	}

	ag := agent.New(agent.Options{
		Model:                model,
		TitleModel:           titleModel,
		System:               flags.SystemPrompt,
		SystemAppend:         flags.AppendSystemPrompt,
		MaxRounds:            flags.MaxTurns,
		MaxTokens:            cfg.AgentTuning("main").MaxTokens,
		ReasoningEffort:      cfg.AgentTuning("main").ReasoningEffort,
		ProjectDir:           root,
		ShellPath:            cfg.Shell.Path,
		ShellArgs:            append([]string(nil), cfg.Shell.Args...),
		BannedCommands:       append([]string(nil), cfg.Bash.Banned...),
		BashDefaultTimeoutMs: cfg.Bash.DefaultTimeoutMs,
		BashMaxTimeoutMs:     cfg.Bash.MaxTimeoutMs,
		SandboxMode:          sandboxMode,
		SandboxAllowNet:      cfg.Sandbox.AllowNetwork,
		SandboxExtraDirs:     append([]string(nil), cfg.Sandbox.ExtraWritable...),
		Stderr:               c.err(),
		Store:                st,
		Bus:                  bus,
		ShellHooks:           parseHooksFromConfig(cfg.Hooks),
		Perm:                 perm,
		Registry:             registry,
		DataDir:              c.effectiveDataDir(cfg),
		MapBudget:            cfg.MapBudget,
		Offline:              cfg.Offline,
		AutoCompact:          cfg.AutoCompact,
		Skills:               loadSkills(root),
		Telemetry:            tel,
		SessionKind:          "run",
		Ephemeral:            flags.Ephemeral,
		Hooks: agent.Hooks{
			HarnessLoader:     loadHarness,
			ResolveProvider:   resolver,
			MemoryLoader:      memLoader,
			SubtreeLoader:     afercontext.LoadSubtree,
			CompactSummarizer: summarizer,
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
		},
	})

	sessionID := flags.SessionID
	if sessionID == "" {
		sessionID = newSessionID()
	}
	resuming := false
	if flags.Resume != "" && flags.Resume != "latest" {
		resolved, gerr := st.ResolveSession(flags.Resume, root, true)
		if gerr != nil {
			fmt.Fprintf(c.err(), "affer: session %q not found: %v\n", flags.Resume, gerr)
			return RunResult{}, ExitError
		}
		if resolved.Archived {
			_, _ = st.UnarchiveSession(resolved.ID)
		}
		sessionID = resolved.ID
		resuming = true
	} else if flags.Resume == "latest" || flags.Continue || flags.Last {
		if last := latestSessionID(st, root); last != "" {
			sessionID = last
			resuming = true
		}
	}
	if flags.ForkSet {
		srcID := flags.Fork
		if srcID == "" {
			if resuming {
				srcID = sessionID
			} else {
				srcID = latestSessionID(st, root)
			}
		}
		if srcID == "" {
			fmt.Fprintln(c.err(), "affer: --fork requires a source session or prior session history")
			return RunResult{}, ExitError
		}
		srcSess, gerr := st.ResolveSession(srcID, root, true)
		if gerr != nil {
			fmt.Fprintf(c.err(), "affer: fork source %q not found: %v\n", srcID, gerr)
			return RunResult{}, ExitError
		}
		forkID := newSessionID()
		if flags.SessionID != "" {
			forkID = flags.SessionID
		}
		forkTitle := flags.Name
		if forkTitle == "" {
			forkTitle = store.SuggestForkTitle(srcSess.Title)
		}
		if ferr := st.ForkSession(srcSess.ID, forkID, forkTitle); ferr != nil {
			fmt.Fprintf(c.err(), "affer: fork failed: %v\n", ferr)
			return RunResult{}, ExitError
		}
		sessionID = forkID
		resuming = true
	}

	var prevLastMsgID string
	if resuming {
		if hist, herr := st.History(sessionID, false); herr == nil && len(hist) > 0 {
			prevLastMsgID = hist[len(hist)-1].ID
		}
	} else {
		now := time.Now().UnixMilli()
		if _, err := st.CreateSession(&schema.Session{
			ID:                  sessionID,
			SessionID:           sessionID,
			Title:               flags.Name,
			ProjectDir:          root,
			Model:               model,
			PermissionMode:      string(perm.Mode()),
			SessionAllowedTools: perm.SessionAllowedList(),
			HarnessVersion:      spec.Version,
			Source:              "run",
			Originator:          "affer-cli",
			HistoryMode:         "paginated",
			Ephemeral:           flags.Ephemeral,
			TimeCreated:         now,
			TimeUpdated:         now,
			RecencyAt:           now,
		}); err != nil {
			fmt.Fprintf(c.err(), "affer: %v\n", err)
			return RunResult{}, ExitError
		}
		if flags.Ephemeral {
			defer func() { _ = st.DeleteEphemeralSession(sessionID) }()
		}
	}
	_ = prevLastMsgID

	// Slash-command handling parity with the TUI: custom .md commands expand
	// to their prompt; builtin interactive commands are rejected instead of
	// being sent to the model as literal text. Unknown "/..." input passes
	// through unchanged.
	prompt, reject, xerr := expandRunPrompt(root, flags.Prompt)
	if xerr != nil {
		fmt.Fprintf(c.err(), "affer: command failed: %v\n", xerr)
		return RunResult{SessionID: sessionID}, ExitUsage
	}
	if reject != "" {
		fmt.Fprintf(c.err(), "affer: /%s is an interactive TUI command; pipe it to `affer tui` instead\n", reject)
		return RunResult{SessionID: sessionID}, ExitUsage
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGINT)
	defer signal.Stop(sig)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		select {
		case <-sig:
			cancel()
		case <-done:
		}
	}()
	defer close(done)

	attachments, aerr := tools.ResolveAttachmentsWithOptions(root, prompt, flags.Images, tools.ResolveAttachmentOptions{CanRead: perm.ReadPathAllowed, AllowOutside: perm.PathWithinWorkspace, BlobDir: filepath.Join(c.effectiveDataDir(cfg), "attachments")})
	if aerr != nil {
		fmt.Fprintf(c.err(), "affer: %v\n", aerr)
		return RunResult{SessionID: sessionID}, ExitUsage
	}
	evs, err := ag.RunSession(ctx, sessionID, prompt, attachments)
	if err != nil {
		fmt.Fprintf(c.err(), "affer: %v\n", err)
		return RunResult{SessionID: sessionID}, ExitError
	}

	res := c.consumeEvents(c.out(), c.err(), evs, flags)
	res.SessionID = sessionID
	if flags.OutputFormat == "stream-json" && prevLastMsgID != "" && res.SessionID == "" {
		res.SessionID = sessionID
	}
	if res.Reason == string(schema.CompleteAborted) || ctx.Err() != nil {
		return res, ExitAborted
	}
	if res.Reason == string(schema.CompleteError) {
		return res, ExitError
	}
	return res, ExitOK
}

// expandRunPrompt applies slash-command semantics for `affer run`: custom
// .md commands expand to their prompt body; builtin interactive commands
// return their name as the reject reason; anything else passes through
// unchanged. Shell directives inside custom commands are refused (no
// interactive confirmation in headless mode).
func expandRunPrompt(root, raw string) (prompt, reject string, err error) {
	p := tui.ParseInput(raw)
	if p.Kind != tui.InputSlash {
		return raw, "", nil
	}
	customs := commands.Load(filepath.Join(paths.GlobalConfigDir(), "commands"), filepath.Join(root, ".affer", "commands"))
	if cmd, found := commands.Find(customs, p.Name); found {
		out, xerr := commands.Expand(cmd, commands.ExpandOptions{ProjectRoot: root, Args: p.Args})
		if xerr != nil {
			return "", "", xerr
		}
		return out, "", nil
	}
	if tui.IsBuiltin(p.Name) {
		return "", p.Name, nil
	}
	return raw, "", nil
}

// buildPermissionEngine maps config permissions onto the engine.
func buildPermissionEngine(cfg *config.Config, flags *RunFlags, root string) *permissions.Engine {
	pc := permissions.Config{ToolModes: map[string]permissions.Mode{}, Root: root}
	switch {
	case flags != nil && flags.SkipPerms:
		pc.Mode = permissions.ModeBypass
	case flags != nil && flags.PermMode != "":
		pc.Mode = permissions.Mode(flags.PermMode)
	case cfg.Permissions.DefaultMode != "":
		pc.Mode = permissions.Mode(cfg.Permissions.DefaultMode)
	default:
		pc.Mode = permissions.ModeDefault
	}
	allow := append([]string(nil), cfg.Permissions.Rules.Allow...)
	deny := append([]string(nil), cfg.Permissions.Rules.Deny...)
	addDirs := append([]string(nil), cfg.Permissions.AdditionalDirectories...)
	if flags != nil {
		allow = append(allow, flags.AllowedTools...)
		deny = append(deny, flags.DisallowedTools...)
		addDirs = append(addDirs, flags.AddDirs...)
	}
	pc.Rules = permissions.Rules{
		Allow: allow,
		Ask:   cfg.Permissions.Rules.Ask,
		Deny:  deny,
	}
	pc.BashAllow = cfg.Permissions.BashAllow
	pc.AdditionalDirs = addDirs
	for tool, mode := range cfg.Permissions.Modes {
		pc.ToolModes[tool] = permissions.Mode(mode)
	}
	return &permissions.Engine{Cfg: pc, Session: &permissions.Session{Allowed: map[string]bool{}}}
}

// consumeEvents drains the agent event channel and renders output.
func (c *CLI) consumeEvents(out, errW io.Writer, evs <-chan schema.AgentEvent, flags *RunFlags) RunResult {
	var res RunResult
	format := flags.OutputFormat
	enc := json.NewEncoder(out)
	// Accumulate streamed text in a builder: res.Text is only read once at
	// the end, so per-delta string concatenation would be O(n²).
	var textBuf strings.Builder
	for ev := range evs {
		switch ev.Type {
		case "session":
			res.SessionID = ev.SessionID
			if format == "stream-json" {
				_ = enc.Encode(ev)
			}
		case "text_delta":
			textBuf.WriteString(ev.Text)
			switch format {
			case "stream-json":
				_ = enc.Encode(ev)
			case "json":
				// text accumulated; emitted at the end
			default:
				if !flags.Quiet {
					fmt.Fprint(out, ev.Text)
				}
			}
		case "complete":
			res.Reason = string(ev.Reason)
			res.Usage = ev.Usage
			if format == "stream-json" {
				_ = enc.Encode(ev)
			}
		case "error":
			if format == "stream-json" {
				_ = enc.Encode(ev)
			} else if !flags.Quiet {
				fmt.Fprintf(errW, "affer: %s\n", ev.Message)
			}
		default:
			if format == "stream-json" {
				_ = enc.Encode(ev)
			}
		}
	}
	res.Text = textBuf.String()
	switch format {
	case "json":
		outObj := map[string]any{
			"session_id": res.SessionID,
			"reason":     res.Reason,
			"result":     res.Text,
		}
		if flags.Usage && res.Usage != nil {
			outObj["usage"] = res.Usage
		}
		_ = enc.Encode(outObj)
	case "text":
		if !flags.Quiet {
			fmt.Fprintln(out)
		}
		if flags.Usage && res.Usage != nil {
			fmt.Fprintf(out, "usage: input=%d output=%d cache_read=%d cache_hit=%d%% cost=$%.6f",
				res.Usage.Input, res.Usage.Output, res.Usage.CacheRead, res.Usage.CacheHitPercent(), res.Usage.Cost)
			if res.Usage.PricingUnknown {
				fmt.Fprint(out, " pricing=unknown")
			}
			fmt.Fprintln(out)
		}
	}
	return res
}

func parseHooksFromConfig(raw map[string]any) []hooks.Hook {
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

func makeAgentSummarizer(modelRef string, resolver func(string) (ai.Provider, schema.ModelPrice, error)) compact.Summarizer {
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
				"Preserve key decisions, file paths, and open tasks. Be concise.",
			Messages: []schema.Message{{
				ID: newSessionID(), Role: schema.RoleUser, TimeCreated: time.Now().UnixMilli(),
				Parts: []schema.Part{{ID: newSessionID(), Type: schema.PartText, Text: transcript}},
			}},
			MaxTokens: maxTokens,
		})
		if err != nil {
			return "", err
		}
		return compact.CollectSummary(ctx, stream)
	}
}

func startMCPServers(ctx context.Context, cfg *config.Config, mcpConfig string, registry *tools.Registry) *mcp.Client {
	cfgs := make([]mcp.ServerConfig, 0, len(cfg.MCPServers))
	for _, name := range sortedKeys(cfg.MCPServers) {
		if mc := toMCPServerConfig(name, cfg.MCPServers[name]); mc.Transport != "" {
			cfgs = append(cfgs, mc)
		}
	}
	if mcpConfig != "" {
		raw := strings.TrimSpace(mcpConfig)
		var data []byte
		if strings.HasPrefix(raw, "{") {
			data = []byte(raw)
		} else if b, err := os.ReadFile(raw); err == nil {
			data = b
		}
		if len(data) > 0 {
			var doc struct {
				MCPServers map[string]*config.MCPServerConfig `json:"mcpServers"`
			}
			if json.Unmarshal(data, &doc) == nil && len(doc.MCPServers) > 0 {
				for _, name := range sortedKeys(doc.MCPServers) {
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
			materialized, materializeErr := callResult.Materialize(tc.OutputDir, tc.SupportsImages)
			out := tools.Result{
				Output:      materialized.Output,
				Attachments: materialized.Attachments,
				IsErr:       materialized.IsError || callErr != nil || materializeErr != nil,
			}
			// CallToolResult preserves a server error payload while returning its
			// transport/RPC error. Keep both so the model sees the payload and the
			// reason the call was classified as failed.
			if callErr != nil {
				if out.Output != "" {
					out.Output += "\n" + callErr.Error()
				} else {
					out.Output = callErr.Error()
				}
			}
			return out
		}
		if deferTools {
			registry.AddDeferred(def, impl)
		} else {
			registry.Add(def, impl)
		}
	}
	return client
}

func startLSPServers(ctx context.Context, root string, cfg *config.Config) *lsp.Manager {
	if len(cfg.LSP) == 0 {
		return nil
	}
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
	mgr.StartAll(ctx, cfgs)
	return mgr
}

func lspDiagnosticsFn(mgr *lsp.Manager) func(string) (string, error) {
	if mgr == nil {
		return nil
	}
	return func(path string) (string, error) {
		return mgr.GetDiagnostics(path), nil
	}
}

func lspOnWriteFn(mgr *lsp.Manager) func(string) {
	if mgr == nil {
		return nil
	}
	return func(path string) {
		uri := lsp.PathToURI(path)
		if b, err := os.ReadFile(path); err == nil {
			text, decodeErr := tools.DecodeText(b)
			if decodeErr != nil {
				// LSP positions are UTF-8 text. Do not broadcast undecoded bytes
				// as if they were valid source; the next diagnostics request can
				// retry after the file becomes decodable.
				return
			}
			mgr.DidOpenAll(uri, "", text)
			mgr.DidChangeAll(uri, text)
			mgr.DidSaveAll(uri)
		}
	}
}

func makeTaskFn(root, primaryModel string, st *store.Store, bus *eventbus.Bus, perm *permissions.Engine, registry *tools.Registry, resolver func(string) (ai.Provider, schema.ModelPrice, error), cfg *config.Config, tel ...*telemetry.Recorder) func(string, string, string) (string, error) {
	fn := makeTaskFnWithParent(root, primaryModel, st, bus, perm, registry, resolver, cfg, tel...)
	return func(description, prompt, agentName string) (string, error) {
		return fn("", "", description, prompt, agentName)
	}
}

func makeTaskFnWithParent(root, primaryModel string, st *store.Store, bus *eventbus.Bus, perm *permissions.Engine, registry *tools.Registry, resolver func(string) (ai.Provider, schema.ModelPrice, error), cfg *config.Config, tel ...*telemetry.Recorder) func(string, string, string, string, string) (string, error) {
	fn := makeTaskFnWithContext(root, primaryModel, st, bus, perm, registry, resolver, cfg, tel...)
	return func(parentSessionID, parentTurnID, description, prompt, agentName string) (string, error) {
		return fn(context.Background(), parentSessionID, parentTurnID, description, prompt, agentName)
	}
}

func makeTaskFnWithContext(root, primaryModel string, st *store.Store, bus *eventbus.Bus, perm *permissions.Engine, registry *tools.Registry, resolver func(string) (ai.Provider, schema.ModelPrice, error), cfg *config.Config, tel ...*telemetry.Recorder) func(context.Context, string, string, string, string, string) (string, error) {
	var rec *telemetry.Recorder
	if len(tel) > 0 {
		rec = tel[0]
	}
	return func(parentCtx context.Context, parentSessionID, parentTurnID, description, prompt, agentName string) (string, error) {
		def, ok := subagents.Get(filepath.Join(paths.GlobalConfigDir(), "agents"), filepath.Join(root, ".affer", "agents"), agentName)
		if !ok {
			b := subagents.Builtin()
			def = &b
		}
		model := def.Model
		if model == "" {
			model = primaryModel
		}
		child := agent.New(agent.Options{
			Model:                model,
			System:               def.System,
			SystemAppend:         harness.DefaultTaskPrompt,
			ProjectDir:           root,
			ShellPath:            cfg.Shell.Path,
			ShellArgs:            append([]string(nil), cfg.Shell.Args...),
			BannedCommands:       append([]string(nil), cfg.Bash.Banned...),
			BashDefaultTimeoutMs: cfg.Bash.DefaultTimeoutMs,
			BashMaxTimeoutMs:     cfg.Bash.MaxTimeoutMs,
			SandboxMode:          cfg.Sandbox.Mode,
			SandboxAllowNet:      cfg.Sandbox.AllowNetwork,
			SandboxExtraDirs:     append([]string(nil), cfg.Sandbox.ExtraWritable...),
			Store:                st,
			Bus:                  bus,
			Perm:                 perm,
			Registry:             registry,
			MaxRounds:            def.MaxRounds,
			MaxTokens:            cfg.AgentTuning(agentName).MaxTokens,
			ReasoningEffort:      cfg.AgentTuning(agentName).ReasoningEffort,
			IsSubagent:           true,
			SessionAllowedTools:  def.Tools,
			Skills:               loadSkills(root),
			Telemetry:            rec,
			SessionKind:          "subagent",
			Hooks: agent.Hooks{
				HarnessLoader:   func() *harness.Spec { return harness.LoadForProject(root) },
				ResolveProvider: resolver,
				OnBeforeFileWrite: func(sessionID, p string) {
					_, _ = checkpoint.SnapshotBefore(st, sessionID, "", p)
				},
				OnFileWrite: func(sessionID, p string) {
					_, _ = checkpoint.SnapshotAfter(st, sessionID, "", p)
				},
			},
		})
		sessID := newSessionID()
		now := time.Now().UnixMilli()
		rootSessionID := sessID
		depth := 0
		if parentSessionID != "" {
			rootSessionID = parentSessionID
			depth = 1
			if parent, perr := st.GetSession(parentSessionID); perr == nil {
				if parent.SessionID != "" {
					rootSessionID = parent.SessionID
				}
				depth = parent.AgentDepth + 1
			}
		}
		if _, err := st.CreateSession(&schema.Session{
			ID:              sessID,
			ParentID:        parentSessionID,
			ParentSessionID: rootSessionID,
			SessionID:       rootSessionID,
			Title:           description,
			ProjectDir:      root,
			Model:           model,
			Source:          "subagent",
			Originator:      "affer-cli",
			HistoryMode:     "paginated",
			AgentRole:       agentName,
			AgentNickname:   description,
			AgentDepth:      depth,
			HarnessVersion:  harness.LoadForProject(root).Version,
			TimeCreated:     now,
			TimeUpdated:     now,
			RecencyAt:       now,
		}); err != nil {
			return "", err
		}
		if parentSessionID != "" {
			_ = st.UpsertSpawnEdge(&schema.SpawnEdge{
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
				_ = st.UpsertSpawnEdge(&schema.SpawnEdge{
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
			_ = st.UpsertSpawnEdge(&schema.SpawnEdge{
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

// newSessionID mints a time-ordered UUIDv7 session id.
func registerTaskProfiles(registry *tools.Registry, root string) {
	profiles := map[string]string{}
	for _, def := range subagents.LoadAll(filepath.Join(paths.GlobalConfigDir(), "agents"), filepath.Join(root, ".affer", "agents")) {
		profiles[def.Name] = def.Description
	}
	registry.SetTaskProfiles(profiles)
}

func newSessionID() string {
	return store.NewUUIDv7()
}

// latestSessionID returns the most recent session for the project.
func latestSessionID(st *store.Store, project string) string {
	sess, err := st.ListSessions(project, 1, true)
	if err != nil || len(sess) == 0 {
		return ""
	}
	return sess[0].ID
}
