package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/tui"
)

// cmdTrust implements `afference trust`: approve the project affer.json so its
// providers, hooks, MCP servers, and permission rules take effect.
func (c *CLI) cmdTrust(args []string) int {
	return c.trustProject(args, true)
}

// cmdUntrust implements `afference untrust`: revoke approval and return the
// project to the stripped, safe-by-default configuration.
func (c *CLI) cmdUntrust(args []string) int {
	return c.trustProject(args, false)
}

func (c *CLI) trustProject(args []string, approve bool) int {
	cmd := "trust"
	if !approve {
		cmd = "untrust"
	}
	dir := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--dir":
			if i+1 >= len(args) {
				fmt.Fprintf(c.err(), "afference %s: --dir requires a value\n", cmd)
				return ExitUsage
			}
			i++
			dir = strings.TrimSpace(args[i])
			if dir == "" {
				fmt.Fprintf(c.err(), "afference %s: --dir requires a non-empty value\n", cmd)
				return ExitUsage
			}
		case strings.HasPrefix(a, "--dir="):
			dir = strings.TrimSpace(strings.TrimPrefix(a, "--dir="))
			if dir == "" {
				fmt.Fprintf(c.err(), "afference %s: --dir requires a non-empty value\n", cmd)
				return ExitUsage
			}
		case a == "-h" || a == "--help":
			fmt.Fprintf(c.out(), "usage: afference %s [--dir <project>]\n", cmd)
			return ExitOK
		default:
			fmt.Fprintf(c.err(), "afference %s: unknown argument %q\n", cmd, a)
			return ExitUsage
		}
	}
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		fmt.Fprintf(c.err(), "afference %s: %v\n", cmd, err)
		return ExitError
	}
	cfgPath := paths.FindProjectConfig(abs)
	target := cfgPath
	if target == "" {
		target = abs
	}
	if approve {
		info, err := os.Stat(abs)
		if err != nil {
			fmt.Fprintf(c.err(), "afference trust: %v\n", err)
			return ExitError
		}
		if !info.IsDir() {
			fmt.Fprintf(c.err(), "afference trust: %s is not a directory\n", abs)
			return ExitError
		}
		if err := config.TrustProjectDir(abs); err != nil {
			fmt.Fprintf(c.err(), "afference trust: %v\n", err)
			return ExitError
		}
		fmt.Fprintf(c.out(), "trusted %s\n", target)
		fmt.Fprintln(c.out(), "warning: trusted hooks, MCP servers, LSP servers, custom shells, provider endpoints, and permission rules from this project are now active")
		return ExitOK
	}
	if err := config.UntrustProjectDir(abs); err != nil {
		fmt.Fprintf(c.err(), "afference untrust: %v\n", err)
		return ExitError
	}
	fmt.Fprintf(c.out(), "untrusted %s\n", target)
	return ExitOK
}

// warnUntrustedProject tells the user which project settings were ignored so
// an untrusted repo never silently weakens their permissions.
func warnUntrustedProject(c *CLI, cfg *config.Config) {
	if cfg == nil || len(cfg.ProjectConfigIgnored) == 0 {
		return
	}
	fmt.Fprintf(c.err(), "afference: project affer.json is not trusted; ignored: %s\n", strings.Join(cfg.ProjectConfigIgnored, ", "))
	fmt.Fprintln(c.err(), "afference: review it and run `afference trust` to enable those settings")
}

// ensureFolderTrust shows the first-run trust prompt before the TUI starts.
// It returns the config to use (reloaded after approval) and false when the
// user declines, in which case the caller must exit without starting the TUI.
func (c *CLI) ensureFolderTrust(cfg *config.Config) (*config.Config, bool) {
	if c.trustChecked {
		return cfg, true
	}
	c.trustChecked = true
	root := projectDir()
	tty := c.trustTTYFn
	if tty == nil {
		tty = func() bool { return isTTY(stdinOrNil()) }
	}
	if !tty() || config.IsProjectDirTrusted(root) {
		return cfg, true
	}
	prompt := c.trustPromptFn
	if prompt == nil {
		prompt = tui.ConfirmFolderTrust
	}
	ok, err := prompt(root)
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return cfg, false
	}
	if !ok {
		fmt.Fprintln(c.err(), "afference: folder not trusted; exiting (run `afference trust` to approve)")
		return cfg, false
	}
	if err := config.TrustProjectDir(root); err != nil {
		fmt.Fprintf(c.err(), "afference: could not record trust: %v\n", err)
		return cfg, false
	}
	if reloaded, err := c.loadConfig(); err == nil {
		cfg = reloaded
	}
	return cfg, true
}
