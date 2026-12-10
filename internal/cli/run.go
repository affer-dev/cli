package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/commands"
	"github.com/affer-dev/affer/internal/compact"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/modelselect"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/runtime"
	"github.com/affer-dev/affer/internal/sandbox"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tools"
	"github.com/affer-dev/affer/internal/tui"
)

// RunFlags holds the parsed flags for `afference run`.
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
	VerifyCmd          string
	LoopInterval       time.Duration
	LoopMax            int
}

// parseRunFlags parses `afference run` arguments. Unknown flags are usage errors.
func parseRunFlags(args []string, stdout, stderr io.Writer) (*RunFlags, int) {
	f := &RunFlags{OutputFormat: "text", InputFormat: "text"}
	var positional []string
	bad := func(format string, a any) int {
		if a == nil {
			fmt.Fprintln(stderr, "afference run: "+format)
		} else {
			fmt.Fprintf(stderr, "afference run: "+format+"\n", a)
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
			if strings.TrimSpace(v) == "" {
				return nil, bad("invalid --permission-mode %q", v)
			}
			switch norm := permissions.NormalizeMode(permissions.Mode(v)); norm {
			case permissions.ModeDefault, permissions.ModePlan, permissions.ModeAcceptEdits, permissions.ModeBypass:
				f.PermMode = string(norm)
			default:
				return nil, bad("invalid --permission-mode %q", v)
			}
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
		case key == "--verify-cmd":
			v, ok := val("--verify-cmd")
			if !ok {
				return nil, bad("--verify-cmd requires a value", nil)
			}
			f.VerifyCmd = strings.TrimSpace(v)
		case key == "--loop":
			v, ok := val("--loop")
			if !ok {
				return nil, bad("--loop requires a duration (e.g. 30s, 5m, 1h)", nil)
			}
			d, err := tui.ParseLoopInterval(v)
			if err != nil {
				return nil, bad("--loop: %v", err)
			}
			f.LoopInterval = d
		case key == "--loop-max":
			v, ok := val("--loop-max")
			if !ok {
				return nil, bad("--loop-max requires a positive integer", nil)
			}
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || n <= 0 {
				return nil, bad("invalid --loop-max %q", v)
			}
			f.LoopMax = n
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
			fmt.Fprint(stdout, "usage: afference run [flags] [prompt]\n")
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
	if flags == nil {
		flags = &RunFlags{OutputFormat: "text", InputFormat: "text"}
	}
	if flags.Offline {
		c.Offline = true
		cp := *cfg
		cp.Offline = true
		cp.Telemetry.Enabled = false
		cp.Telemetry.Mode = "off"
		cp.Telemetry.Endpoint = ""
		cfg = &cp
	}
	if flags.SandboxMode != "" {
		cp := *cfg
		cp.Sandbox.Mode = flags.SandboxMode
		cfg = &cp
	}
	if flags.MapBudgetSet {
		cp := *cfg
		cp.MapBudget = flags.MapBudget
		cfg = &cp
	}

	root := projectDir()
	warnUntrustedProject(c, cfg)
	if c.telemetry == nil {
		c.telemetry = c.newTelemetry(cfg)
	}

	rt, err := runtime.Assemble(ctx, runtime.Options{
		Config:          cfg,
		DataDir:         c.effectiveDataDir(cfg),
		ProjectDir:      root,
		Stderr:          c.err(),
		SessionKind:     "run",
		Originator:      "affer-cli",
		Ephemeral:       flags.Ephemeral,
		ExplicitModel:   flags.Model,
		SystemPrompt:    flags.SystemPrompt,
		SystemAppend:    flags.AppendSystemPrompt,
		MaxRounds:       flags.MaxTurns,
		ExtraMCPConfig:  flags.MCPConfig,
		PermMode:        permissions.Mode(flags.PermMode),
		SkipPerms:       flags.SkipPerms,
		AllowedTools:    flags.AllowedTools,
		DisallowedTools: flags.DisallowedTools,
		AdditionalDirs:  flags.AddDirs,
		Telemetry:       c.telemetry,
	})
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return RunResult{}, ExitError
	}
	defer rt.Close()

	st := rt.Store
	model := rt.Model
	perm := rt.Perm
	spec := rt.Harness
	ag := rt.Agent

	if model == "" {
		fmt.Fprintln(c.err(), "afference: no model configured and no connected provider found; pass --model <provider/id>, set \"model\" in affer.json, or run `afference auth login <provider>`")
		return RunResult{}, ExitError
	}
	// Fail fast if the resolved primary provider/key cannot be resolved.
	initProv, _, err := rt.ResolveProv(model)
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return RunResult{}, ExitError
	}
	_ = initProv.Close()
	if !flags.Ephemeral {
		modelselect.RecordRecentModel(rt.DataDir, model)
	}

	sessionID := flags.SessionID
	if sessionID == "" {
		sessionID = newSessionID()
	}
	resuming := false
	if flags.Resume != "" && flags.Resume != "latest" {
		resolved, gerr := st.ResolveSession(flags.Resume, root, true)
		if gerr != nil {
			fmt.Fprintf(c.err(), "afference: session %q not found: %v\n", flags.Resume, gerr)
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
			fmt.Fprintln(c.err(), "afference: --fork requires a source session or prior session history")
			return RunResult{}, ExitError
		}
		srcSess, gerr := st.ResolveSession(srcID, root, true)
		if gerr != nil {
			fmt.Fprintf(c.err(), "afference: fork source %q not found: %v\n", srcID, gerr)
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
			fmt.Fprintf(c.err(), "afference: fork failed: %v\n", ferr)
			return RunResult{}, ExitError
		}
		sessionID = forkID
		resuming = true
		if flags.Ephemeral {
			forkedID := sessionID
			defer func() { _ = st.DeleteSession(forkedID) }()
		}
	}

	if !resuming {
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
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return RunResult{}, ExitError
		}
		if flags.Ephemeral {
			defer func() { _ = st.DeleteEphemeralSession(sessionID) }()
		}
	}

	// Slash-command handling parity with the TUI: custom .md commands expand
	// to their prompt; builtin interactive commands are rejected instead of
	// being sent to the model as literal text. Unknown "/..." input passes
	// through unchanged.
	prompt, reject, xerr := expandRunPrompt(root, flags.Prompt)
	if xerr != nil {
		fmt.Fprintf(c.err(), "afference: command failed: %v\n", xerr)
		return RunResult{SessionID: sessionID}, ExitUsage
	}
	if reject != "" {
		fmt.Fprintf(c.err(), "afference: /%s is an interactive TUI command; pipe it to `afference tui` instead\n", reject)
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
		fmt.Fprintf(c.err(), "afference: %v\n", aerr)
		return RunResult{SessionID: sessionID}, ExitUsage
	}
	runOnce := func() (RunResult, int) {
		evs, err := ag.RunSession(ctx, sessionID, prompt, attachments)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return RunResult{SessionID: sessionID}, ExitError
		}

		res := c.consumeEvents(c.out(), c.err(), evs, flags)
		res.SessionID = sessionID
		if res.Reason == string(schema.CompleteAborted) || ctx.Err() != nil {
			return res, ExitAborted
		}
		if res.Reason == string(schema.CompleteError) {
			return res, ExitError
		}
		if flags.VerifyCmd != "" {
			vres, verr := runtime.RunVerify(ctx, runtime.VerifyOptions{
				Root:      root,
				Command:   flags.VerifyCmd,
				ShellPath: cfg.Shell.Path,
				ShellArgs: cfg.Shell.Args,
				Timeout:   runtime.EffectiveVerifyTimeout(cfg.Verify.TimeoutMs),
			})
			if verr != nil {
				fmt.Fprintf(c.err(), "afference verify: %v\n", verr)
				return res, ExitError
			}
			if !vres.Passed {
				if vres.TimedOut {
					fmt.Fprintf(c.err(), "afference verify FAIL: `%s` (timed out after %s)\n%s\n", vres.Command, vres.Duration.Round(time.Millisecond), vres.Output)
				} else {
					fmt.Fprintf(c.err(), "afference verify FAIL: `%s` (exit %d, %s)\n%s\n", vres.Command, vres.ExitCode, vres.Duration.Round(time.Millisecond), vres.Output)
				}
				return res, ExitError
			}
			if !flags.Quiet && flags.OutputFormat == "text" {
				fmt.Fprintf(c.out(), "verify PASS: `%s` (%s)\n", vres.Command, vres.Duration.Round(time.Millisecond))
			}
		}
		return res, ExitOK
	}

	if flags.LoopInterval <= 0 {
		return runOnce()
	}

	var lastRes RunResult
	for iter := 1; ; iter++ {
		var code int
		lastRes, code = runOnce()
		if code != ExitOK {
			return lastRes, code
		}
		if flags.LoopMax > 0 && iter >= flags.LoopMax {
			return lastRes, ExitOK
		}
		if !waitLoopInterval(ctx, flags.LoopInterval) {
			return lastRes, ExitAborted
		}
	}
}

// expandRunPrompt applies slash-command semantics for `afference run`: custom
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
				fmt.Fprintf(errW, "afference: %s\n", ev.Message)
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

func makeAgentSummarizer(modelRef string, resolver func(string) (ai.Provider, schema.ModelPrice, error)) compact.Summarizer {
	return runtime.MakeSummarizer(modelRef, resolver)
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

// waitLoopInterval sleeps for d or returns false immediately when ctx is canceled.
var waitLoopInterval = func(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
