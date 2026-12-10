// Package cli implements the affer command-line surface (SPEC §8/§11).
package cli

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/sandbox"
	"github.com/affer-dev/affer/internal/telemetry"
	"github.com/affer-dev/affer/internal/version"
)

// Exit codes (SPEC §11.1).
const (
	ExitOK      = 0
	ExitError   = 1
	ExitUsage   = 2
	ExitAborted = 130
)

// Version is the released affer version.
const Version = version.Version

// IO holds the streams Main writes to; injectable for tests.
type IO struct {
	Stdout io.Writer
	Stderr io.Writer
	Stdin  io.Reader
}

func (io IO) out() io.Writer {
	if io.Stdout != nil {
		return io.Stdout
	}
	return os.Stdout
}

func (io IO) err() io.Writer {
	if io.Stderr != nil {
		return io.Stderr
	}
	return os.Stderr
}

func (io IO) in() io.Reader {
	if io.Stdin != nil {
		return io.Stdin
	}
	return os.Stdin
}

// Main is the entrypoint: every exit path returns one of 0/1/2/130.
func Main(args []string) int {
	if sandbox.IsLandlockHelper(args) {
		return sandbox.RunLandlockHelperFromEnv()
	}
	return New(IO{}, args).Run()
}

// Env abstracts environment access for tests.
type Env map[string]string

// CLI carries parsed global state for one invocation.
type CLI struct {
	IO
	Env          Env
	Args         []string
	Config       string // --config
	DataDir      string // --data-dir
	SandboxMode  string // --sandbox
	MapBudget    int    // --map-budget
	MapBudgetSet bool
	NoColor      bool
	NoTelemetry  bool
	Offline      bool // --offline
	helpOnly     bool
	trustChecked bool
	telemetry    *telemetry.Recorder

	// trustPromptFn and trustTTYFn are overridable in tests.
	trustPromptFn func(string) (bool, error)
	trustTTYFn    func() bool
}

// New constructs a CLI invocation.
func New(io IO, args []string) *CLI {
	return &CLI{IO: io, Env: Env{}, Args: args}
}

var usageText = fmt.Sprintf(`afference %s — coding agent CLI`, Version) + `

Usage: afference <command> [flags]
       afference run [flags] [prompt]

Commands:
  tui              interactive terminal UI (bare "afference" also starts it)
  run              one-shot agent run (accepts piped stdin)
  resume           resume an existing session (by ID or name, or --last)
  fork             fork a session into a new session (optionally --before-turn)
  archive          archive a session (moves rollout to archived_sessions/)
  unarchive        restore an archived session
  delete           delete a session (--force)
  queue            enqueue follow-up prompts for a session (--resume to drain)
  migrate-rollouts convert legacy SQLite sessions to rollout JSONL + projection
  serve            HTTP API server (NDJSON /run endpoint)
  sessions         list/show/fork/archive/unarchive/pin/unpin/delete/rename/revert/turns/items/queue/backfill/migrate sessions
  models           list models from the catalog
  mcp              list/add/remove MCP servers; serve-proxy a stdio server
  auth             login/logout/status for provider API keys
  config           get/set/list configuration
  trust            trust this folder and its affer.json (providers, hooks, permissions)
  untrust          revoke trust in this folder
  telemetry        manage toggleable local/Cloudflare usage telemetry
  doctor           environment health checks
  upgrade          check for a newer release
  completion       bash/zsh/fish completion scripts
  version          print the version

Global flags:
  --config <path>   extra affer.json layer
  --data-dir <dir>  override the data directory (AFFER_DATA_DIR)
  --sandbox <mode>  OS command sandbox mode (read-only|workspace-write|danger-full-access)
  --map-budget <n>  repo-map prompt token budget (0 disables auto-injection)
  --offline         strict offline mode: local runtimes only, zero remote egress/telemetry
  --no-telemetry    disable telemetry recording/export for this run
  --version         print version and exit
  --help            print this help

Exit codes: 0 ok · 1 error · 2 usage · 130 aborted (SIGINT)
`

// Run parses global flags and dispatches to the subcommand.
func (c *CLI) Run() int {
	var positional []string
	continueLast := false
	for i := 0; i < len(c.Args); i++ {
		a := c.Args[i]
		// Global flags apply before the subcommand token; everything
		// after the first positional is the subcommand's business.
		if len(positional) > 0 {
			positional = append(positional, c.Args[i:]...)
			break
		}
		switch {
		case a == "-c" || a == "--continue":
			// Keep parsing global flags (afference -c --config x); the tui
			// subcommand is assembled after the loop.
			continueLast = true
		case a == "--version" || a == "-V":
			fmt.Fprintf(c.out(), "afference %s\n", Version)
			return ExitOK
		case a == "--help" || a == "-h" || a == "help":
			c.helpOnly = true
		case a == "--config":
			if i+1 >= len(c.Args) {
				fmt.Fprintln(c.err(), "afference: --config requires a value")
				return ExitUsage
			}
			i++
			c.Config = c.Args[i]
		case strings.HasPrefix(a, "--config="):
			c.Config = strings.TrimPrefix(a, "--config=")
		case a == "--data-dir":
			if i+1 >= len(c.Args) {
				fmt.Fprintln(c.err(), "afference: --data-dir requires a value")
				return ExitUsage
			}
			i++
			c.DataDir = c.Args[i]
		case strings.HasPrefix(a, "--data-dir="):
			c.DataDir = strings.TrimPrefix(a, "--data-dir=")
		case a == "--sandbox":
			if i+1 >= len(c.Args) {
				fmt.Fprintln(c.err(), "afference: --sandbox requires a value")
				return ExitUsage
			}
			i++
			mode, err := sandbox.ParseMode(c.Args[i])
			if err != nil {
				fmt.Fprintf(c.err(), "afference: %v\n", err)
				return ExitUsage
			}
			c.SandboxMode = string(mode)
		case strings.HasPrefix(a, "--sandbox="):
			mode, err := sandbox.ParseMode(strings.TrimPrefix(a, "--sandbox="))
			if err != nil {
				fmt.Fprintf(c.err(), "afference: %v\n", err)
				return ExitUsage
			}
			c.SandboxMode = string(mode)
		case a == "--map-budget":
			if i+1 >= len(c.Args) {
				fmt.Fprintln(c.err(), "afference: --map-budget requires a value")
				return ExitUsage
			}
			i++
			n, err := strconv.Atoi(strings.TrimSpace(c.Args[i]))
			if err != nil || n < 0 {
				fmt.Fprintf(c.err(), "afference: invalid --map-budget %q\n", c.Args[i])
				return ExitUsage
			}
			c.MapBudget = n
			c.MapBudgetSet = true
		case strings.HasPrefix(a, "--map-budget="):
			v := strings.TrimPrefix(a, "--map-budget=")
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || n < 0 {
				fmt.Fprintf(c.err(), "afference: invalid --map-budget %q\n", v)
				return ExitUsage
			}
			c.MapBudget = n
			c.MapBudgetSet = true
		case a == "--no-telemetry":
			c.NoTelemetry = true
		case a == "--offline":
			c.Offline = true
		case a == "--":
			positional = append(positional, c.Args[i+1:]...)
			i = len(c.Args)
		case strings.HasPrefix(a, "-") && len(a) > 1 && a != "-":
			fmt.Fprintf(c.err(), "afference: unknown flag %q\n\n%s", a, usageText)
			return ExitUsage
		default:
			positional = append(positional, a)
		}
	}
	if continueLast {
		positional = append([]string{"tui", "-c"}, positional...)
	}
	if c.DataDir != "" {
		if c.Env != nil {
			c.Env["AFFER_DATA_DIR"] = c.DataDir
		}
		prevDataDir, hadPrevDataDir := os.LookupEnv("AFFER_DATA_DIR")
		_ = os.Setenv("AFFER_DATA_DIR", c.DataDir)
		defer func() {
			if hadPrevDataDir {
				_ = os.Setenv("AFFER_DATA_DIR", prevDataDir)
			} else {
				_ = os.Unsetenv("AFFER_DATA_DIR")
			}
		}()
	}
	if _, ok := os.LookupEnv("NO_COLOR"); ok {
		c.NoColor = true
	}

	if len(positional) == 0 || c.helpOnly && len(positional) == 0 {
		// Bare invocation on a terminal launches the interactive UI;
		// otherwise (scripts, pipes) print usage.
		if !c.helpOnly && isTTY(stdinOrNil()) {
			// tui.NewApp surfaces the one-time telemetry disclosure.
			return c.cmdTUI(nil)
		}
		c.maybeTelemetryNotice()
		fmt.Fprint(c.out(), usageText)
		return ExitOK
	}

	cmd, rest := positional[0], positional[1:]
	if cmd == "rsi" {
		fmt.Fprintln(c.err(), "rsi was removed in v0.0.4; edit .affer/harness/*.md directly")
		return ExitUsage
	}
	if cmd != "tui" && cmd != "telemetry" {
		c.maybeTelemetryNotice()
	}
	if c.helpOnly {
		c.printSubcommandHelp(cmd)
		return ExitOK
	}
	for _, a := range rest {
		if a == "--" {
			break
		}
		if a == "--help" || a == "-h" {
			c.printSubcommandHelp(cmd)
			return ExitOK
		}
	}
	cmdStart := time.Now()
	headless := !isTTY(stdinOrNil())
	code := ExitOK
	skipTelRecord := false

	switch cmd {
	case "run":
		code = c.cmdRun(rest)
	case "tui":
		code = c.cmdTUI(rest)
	case "sessions":
		code = c.cmdSessions(rest)
	case "resume":
		code = c.cmdResume(rest)
	case "fork":
		code = c.cmdFork(rest)
	case "archive":
		code = c.cmdArchive(rest)
	case "unarchive":
		code = c.cmdUnarchive(rest)
	case "delete":
		code = c.cmdDeleteSession(rest)
	case "queue":
		code = c.cmdQueue(rest)
	case "migrate-rollouts":
		code = c.cmdMigrateRollouts(rest)
	case "models":
		code = c.cmdModels(rest)
	case "mcp":
		code = c.cmdMCP(rest)
	case "auth":
		code = c.cmdAuth(rest)
	case "config":
		code = c.cmdConfig(rest)
	case "telemetry":
		code, skipTelRecord = c.cmdTelemetry(rest)
	case "trust":
		code = c.cmdTrust(rest)
	case "untrust":
		code = c.cmdUntrust(rest)
	case "doctor":
		code = c.cmdDoctor(rest)
	case "serve":
		code = c.cmdServe(rest)
	case "upgrade":
		code = c.cmdUpgrade(rest)
	case "completion":
		code = c.cmdCompletion(rest)
	case "version":
		fmt.Fprintf(c.out(), "afference %s\n", Version)
		code = ExitOK
	default:
		fmt.Fprintf(c.err(), "afference: unknown command %q\n\n%s", cmd, usageText)
		code = ExitUsage
	}
	c.finishCommandTelemetry(cmd, code, cmdStart, headless, skipTelRecord)
	return code
}

// printSubcommandHelp prints targeted help for a subcommand (or global usage).
func (c *CLI) printSubcommandHelp(cmd string) {
	switch cmd {
	case "run":
		fmt.Fprint(c.out(), "usage: afference run [flags] [prompt]\n\nFlags: --model, --resume [id|name], --fork [id|name], --continue/-c, --last, --ephemeral, --name <title>, --session-id, --print/-p, --quiet, --usage, --output-format text|json|stream-json, --input-format text|stream-json, --max-turns <n>, --permission-mode <m>, --sandbox <mode>, --map-budget <n>, --offline, --allowed-tools, --disallowed-tools, --add-dir, --image <path>, --system-prompt, --append-system-prompt, --mcp-config, --dangerously-skip-permissions, --include-partial-messages\n")
	case "tui":
		fmt.Fprint(c.out(), "usage: afference tui [--session <id|name>] [--last|-c] [--ephemeral] [--sandbox <mode>] [--map-budget <n>] [--offline]\n")
	case "resume":
		fmt.Fprint(c.out(), "usage: afference resume [<id|name>] [--last] [--all] [--archived] [-p <prompt>] [--model <m>] [--json]\n")
	case "fork":
		fmt.Fprint(c.out(), "usage: afference fork [<id|name>] [--last] [--before-turn <turn_id>] [--name <title>] [-p <prompt>] [--open] [--json]\n")
	case "archive":
		fmt.Fprint(c.out(), "usage: afference archive <id|name> [--json]\n")
	case "unarchive":
		fmt.Fprint(c.out(), "usage: afference unarchive <id|name> [--json]\n")
	case "delete":
		fmt.Fprint(c.out(), "usage: afference delete <id|name> --force [--json]\n")
	case "queue":
		fmt.Fprint(c.out(), "usage: afference queue --thread <id|name> [--message <text>] [--mode followup|steer] [--resume] [--list] [--clear] [--json]\n")
	case "migrate-rollouts":
		fmt.Fprint(c.out(), "usage: afference migrate-rollouts [--apply] [--thread <id>] [--json]\n")
	case "sessions":
		fmt.Fprint(c.out(), "usage: afference sessions [list|show|fork|archive|unarchive|pin|unpin|delete|rename|revert|turns|items|queue|backfill|migrate] [flags]\n")
	case "models":
		fmt.Fprint(c.out(), "usage: afference models [--provider <name>] [--all] [--json] [--refresh]\n")
	case "mcp":
		fmt.Fprint(c.out(), "usage: afference mcp <list|add|remove|get|serve-proxy> [flags]\n")
	case "auth":
		fmt.Fprint(c.out(), "usage: afference auth <login|logout|status|list> [provider] [key]\n")
	case "config":
		fmt.Fprint(c.out(), "usage: afference config <list|show|get|set|schema> [...]\n")
	case "telemetry":
		fmt.Fprint(c.out(), "usage: afference telemetry <status|enable|disable|stats|inspect|clear|flush> [--mode local|remote] [--endpoint <url>] [--days <n>] [--model <m>] [--provider <p>] [--limit <n>] [--global] [--json]\n")
	case "trust", "untrust":
		fmt.Fprintf(c.out(), "usage: afference %s [--dir <project>]\n", cmd)
	case "doctor":
		fmt.Fprint(c.out(), "usage: afference doctor [--json]\n")
	case "serve":
		fmt.Fprint(c.out(), "usage: afference serve [--port 3457] [--sandbox <mode>] [--map-budget <n>]\n")
	case "upgrade":
		fmt.Fprint(c.out(), "usage: afference upgrade [--check]\n")
	case "completion":
		fmt.Fprint(c.out(), "usage: afference completion <bash|zsh|fish>\n")
	default:
		fmt.Fprint(c.out(), usageText)
	}
}

// sortedKeys returns map keys sorted ascending.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
