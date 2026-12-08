package cli

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/affer-dev/affer/internal/sandbox"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tui"
)

// cmdTUI implements the bare `affer tui` command; it wires the loaded
// config into internal/tui.RunInteractive.
func (c *CLI) cmdTUI(args []string) int {
	var sessionID string
	var sandboxMode string
	var mapBudget int
	var mapBudgetSet bool
	var prompt []string
	var continueLast, ephemeral bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		key, after, hasEq := strings.Cut(a, "=")
		switch {
		case a == "--ephemeral":
			ephemeral = true
		case a == "--continue" || a == "-c" || a == "--last":
			continueLast = true
		case a == "--session" || a == "-s" || a == "--resume":
			if i+1 >= len(args) {
				fmt.Fprintf(c.err(), "affer tui: %s requires a value\n", a)
				return ExitUsage
			}
			i++
			sessionID = args[i]
		case key == "--sandbox":
			val := after
			if !hasEq {
				if i+1 >= len(args) {
					fmt.Fprintln(c.err(), "affer tui: --sandbox requires a value")
					return ExitUsage
				}
				i++
				val = args[i]
			}
			mode, err := sandbox.ParseMode(val)
			if err != nil {
				fmt.Fprintf(c.err(), "affer tui: %v\n", err)
				return ExitUsage
			}
			sandboxMode = string(mode)
		case key == "--map-budget":
			val := after
			if !hasEq {
				if i+1 >= len(args) {
					fmt.Fprintln(c.err(), "affer tui: --map-budget requires a value")
					return ExitUsage
				}
				i++
				val = args[i]
			}
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || n < 0 {
				fmt.Fprintf(c.err(), "affer tui: invalid --map-budget %q\n", val)
				return ExitUsage
			}
			mapBudget = n
			mapBudgetSet = true
		case a == "--offline":
			c.Offline = true
		default:
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				fmt.Fprintf(c.err(), "affer tui: unknown flag %q\n", a)
				return ExitUsage
			}
			prompt = append(prompt, a)
		}
	}
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "affer: %v\n", err)
		return ExitError
	}
	cfg, ok := c.ensureFolderTrust(cfg)
	if !ok {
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
	if continueLast && sessionID == "" {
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
		Ephemeral:     ephemeral,
		InitialPrompt: strings.Join(prompt, " "),
		// Piped stdin (scripts, `echo "/recap" | affer tui`) runs headless
		// through runPiped, which also dispatches slash commands.
		PipedMode: !isTTY(stdinOrNil()),
	}
	if err := tui.RunInteractive(opts); err != nil {
		fmt.Fprintf(os.Stderr, "affer: %v\n", err)
		return ExitError
	}
	return ExitOK
}
