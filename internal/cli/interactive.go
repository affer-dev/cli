package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/affer-dev/affer/internal/sandbox"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tui"
)

type tuiFlags struct {
	SessionID    string
	SandboxMode  string
	MapBudget    int
	MapBudgetSet bool
	Prompt       []string
	ContinueLast bool
	Ephemeral    bool
	Offline      bool
}

func parseTUIFlags(args []string, out, errOut io.Writer) (*tuiFlags, int) {
	f := &tuiFlags{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			f.Prompt = append(f.Prompt, args[i+1:]...)
			break
		}
		key, after, hasEq := strings.Cut(a, "=")
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(out, "usage: afference tui [--session|-s|--resume <id>] [--continue|-c|--last] [--ephemeral] [--sandbox <mode>] [--map-budget <n>] [--offline] [--] [prompt]")
			return nil, ExitOK
		case a == "--ephemeral":
			f.Ephemeral = true
		case a == "--continue" || a == "-c" || a == "--last":
			f.ContinueLast = true
		case key == "--session" || key == "-s" || key == "--resume":
			val := after
			if !hasEq {
				if i+1 >= len(args) {
					fmt.Fprintf(errOut, "afference tui: %s requires a value\n", key)
					return nil, ExitUsage
				}
				i++
				val = args[i]
			}
			if strings.TrimSpace(val) == "" {
				fmt.Fprintf(errOut, "afference tui: %s requires a value\n", key)
				return nil, ExitUsage
			}
			f.SessionID = val
		case key == "--sandbox":
			val := after
			if !hasEq {
				if i+1 >= len(args) {
					fmt.Fprintln(errOut, "afference tui: --sandbox requires a value")
					return nil, ExitUsage
				}
				i++
				val = args[i]
			}
			mode, err := sandbox.ParseMode(val)
			if err != nil {
				fmt.Fprintf(errOut, "afference tui: %v\n", err)
				return nil, ExitUsage
			}
			f.SandboxMode = string(mode)
		case key == "--map-budget":
			val := after
			if !hasEq {
				if i+1 >= len(args) {
					fmt.Fprintln(errOut, "afference tui: --map-budget requires a value")
					return nil, ExitUsage
				}
				i++
				val = args[i]
			}
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || n < 0 {
				fmt.Fprintf(errOut, "afference tui: invalid --map-budget %q\n", val)
				return nil, ExitUsage
			}
			f.MapBudget = n
			f.MapBudgetSet = true
		case a == "--offline":
			f.Offline = true
		default:
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				fmt.Fprintf(errOut, "afference tui: unknown flag %q\n", a)
				return nil, ExitUsage
			}
			f.Prompt = append(f.Prompt, a)
		}
	}
	return f, -1
}

// cmdTUI implements the bare `afference tui` command; it wires the loaded
// config into internal/tui.RunInteractive.
func (c *CLI) cmdTUI(args []string) int {
	flags, code := parseTUIFlags(args, c.out(), c.err())
	if code != -1 {
		return code
	}
	if flags.Offline {
		c.Offline = true
	}
	sessionID := flags.SessionID
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	cfg, ok := c.ensureFolderTrust(cfg)
	if !ok {
		return ExitError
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
	if flags.ContinueLast && sessionID == "" {
		if st, serr := store.Open(dbPath(cfg)); serr == nil {
			sessionID = latestSessionID(st, projectDir())
			st.Close()
		}
	}
	if c.NoTelemetry || c.Offline {
		cp := *cfg
		if c.Offline {
			cp.Offline = true
			cp.Telemetry.Endpoint = ""
		}
		cp.Telemetry.Enabled = false
		cp.Telemetry.Mode = "off"
		cfg = &cp
	}
	opts := tui.Options{
		Config:        cfg,
		DataDir:       c.effectiveDataDir(cfg),
		SessionID:     sessionID,
		Ephemeral:     flags.Ephemeral,
		InitialPrompt: strings.Join(flags.Prompt, " "),
		// Piped stdin (scripts, `echo "/recap" | affer tui`) runs headless
		// through runPiped, which also dispatches slash commands.
		PipedMode: !isTTY(stdinOrNil()),
	}
	if err := tui.RunInteractive(opts); err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	return ExitOK
}
