package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/runtime"
	"github.com/affer-dev/affer/internal/sandbox"
	"github.com/affer-dev/affer/internal/server"
)

// cmdServe implements `afference serve [--port N] [--sandbox <mode>] [--map-budget <n>]`.
func (c *CLI) cmdServe(args []string) int {
	port := 3457
	sandboxMode := ""
	var mapBudget int
	var mapBudgetSet bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		key, after, hasEq := strings.Cut(a, "=")
		switch {
		case key == "--port":
			val := after
			if !hasEq {
				if i+1 >= len(args) {
					fmt.Fprintln(c.err(), "afference serve: --port requires a value")
					return ExitUsage
				}
				i++
				val = args[i]
			}
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || n <= 0 || n > 65535 {
				fmt.Fprintf(c.err(), "afference serve: invalid --port %q\n", val)
				return ExitUsage
			}
			port = n
		case key == "--sandbox":
			val := after
			if !hasEq {
				if i+1 >= len(args) {
					fmt.Fprintln(c.err(), "afference serve: --sandbox requires a value")
					return ExitUsage
				}
				i++
				val = args[i]
			}
			mode, err := sandbox.ParseMode(val)
			if err != nil {
				fmt.Fprintf(c.err(), "afference serve: %v\n", err)
				return ExitUsage
			}
			sandboxMode = string(mode)
		case key == "--map-budget":
			val := after
			if !hasEq {
				if i+1 >= len(args) {
					fmt.Fprintln(c.err(), "afference serve: --map-budget requires a value")
					return ExitUsage
				}
				i++
				val = args[i]
			}
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || n < 0 {
				fmt.Fprintf(c.err(), "afference serve: invalid --map-budget %q\n", val)
				return ExitUsage
			}
			mapBudget = n
			mapBudgetSet = true
		case a == "--offline":
			c.Offline = true
		case a == "-h" || a == "--help":
			fmt.Fprintln(c.out(), "usage: afference serve [--port N] [--sandbox <mode>] [--map-budget <n>] [--offline]")
			return ExitOK
		default:
			fmt.Fprintf(c.err(), "afference serve: unknown flag %q\n", a)
			return ExitUsage
		}
	}
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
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
	if c.telemetry == nil {
		c.telemetry = c.newTelemetry(cfg)
	}

	rt, err := runtime.Assemble(context.Background(), runtime.Options{
		Config:       cfg,
		DataDir:      c.effectiveDataDir(cfg),
		ProjectDir:   projectDir(),
		Stderr:       c.err(),
		SessionKind:  "serve",
		Originator:   "affer-cli",
		SystemAppend: "You are running in HTTP server mode.",
		Telemetry:    c.telemetry,
		AskPermission: func(call permissions.ToolCall, preview string) (permissions.Tier, error) {
			return permissions.TierDeny, server.ErrPermissionRequired
		},
	})
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	defer rt.Close()

	srv := server.New(server.ServerDeps{
		Runner:     server.RealAgent{A: rt.Agent},
		Store:      rt.Store,
		ProjectDir: rt.ProjectDir,
	})
	fmt.Fprintf(c.out(), "affer server listening on 127.0.0.1:%d\n", port)
	if err := srv.Serve(port); err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	return ExitOK
}
