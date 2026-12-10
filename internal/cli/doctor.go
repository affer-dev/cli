package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/local"
	"github.com/affer-dev/affer/internal/mcp"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/store"
)

// cmdDoctor implements `afference doctor`: PASS/FAIL/WARN checks.
func (c *CLI) cmdDoctor(args []string) int {
	asJSON := false
	for _, a := range args {
		switch a {
		case "-h", "--help":
			fmt.Fprintln(c.out(), "usage: afference doctor [--json] [--offline]")
			return ExitOK
		case "--json":
			asJSON = true
		case "--offline":
			c.Offline = true
		default:
			fmt.Fprintf(c.err(), "afference doctor: unknown flag or argument %q\n", a)
			return ExitUsage
		}
	}
	type check struct {
		Name   string `json:"name"`
		Status string `json:"status"` // PASS | FAIL | WARN
		Detail string `json:"detail,omitempty"`
	}
	var results []check
	emit := func(name, status, detail string) {
		results = append(results, check{Name: name, Status: status, Detail: detail})
	}

	cfg, cfgErr := c.loadConfig()
	if cfgErr != nil {
		emit("config", "FAIL", cfgErr.Error())
	} else {
		emit("config", "PASS", "parses and validates")
	}
	dataDir := c.effectiveDataDir(cfg)

	// Database opens & migrates.
	if cfg != nil {
		st, err := store.Open(dbPath(cfg))
		if err != nil {
			emit("database", "FAIL", err.Error())
		} else {
			st.Close()
			emit("database", "PASS", dbPath(cfg))
		}
	}

	// Providers resolvable with key-source hints.
	if cfg != nil {
		names := sortedKeys(cfg.Providers)
		if len(names) == 0 {
			emit("providers", "PASS", "no custom providers; presets used on demand")
		}
		authPath := paths.AuthPath()
		auth, _ := config.LoadAuth(authPath)
		if auth == nil {
			auth = config.AuthStore{}
		}
		for _, name := range names {
			p := cfg.Providers[name]
			if p == nil {
				emit("provider."+name, "WARN", "empty provider config")
				continue
			}
			if p.Disabled {
				emit("provider."+name, "WARN", "disabled in config")
				continue
			}
			aiCfg := aiProviderConfig(name, p, dataDir)
			if aiCfg.NoAuth || aiCfg.APIKey != "" || config.ResolveKey(name, cfg, auth, authPath).Key != "" {
				emit("provider."+name, "PASS", aiCfg.Type)
				continue
			}
			emit("provider."+name, "FAIL", "no API key; set "+envHint(cfg, name)+" or run `afference auth login "+name+"`")
		}
	}

	// MCP servers connectable with tool counts.
	if cfg != nil && len(cfg.MCPServers) > 0 {
		for _, name := range sortedKeys(cfg.MCPServers) {
			mc := toMCPServerConfig(name, cfg.MCPServers[name])
			if mc.Transport == "" {
				continue
			}
			if mc.Disabled {
				emit("mcp."+name, "PASS", "disabled")
				continue
			}
			if (cfg.Offline || c.Offline) && (mc.Transport == "http" || mc.Transport == "sse") && mc.URL != "" {
				if err := local.CheckEndpointAllowed(mc.URL, true); err != nil {
					emit("mcp."+name, "PASS", "skipped remote probe in offline mode")
					continue
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			conn, err := mcp.Connect(ctx, mc)
			if err != nil {
				emit("mcp."+name, "WARN", err.Error())
			} else {
				emit("mcp."+name, "PASS", fmt.Sprintf("%d tools", len(conn.Tools())))
				conn.Close()
			}
			cancel()
		}
	}

	// LSP servers spawnable.
	if cfg != nil && len(cfg.LSP) > 0 {
		for _, name := range sortedKeys(cfg.LSP) {
			cmdStr := ""
			if sc := cfg.LSP[name]; sc != nil {
				cmdStr = sc.Command
			}
			if cmdStr == "" {
				emit("lsp."+name, "WARN", "no command configured")
				continue
			}
			if _, err := exec.LookPath(cmdStr); err != nil {
				emit("lsp."+name, "FAIL", fmt.Sprintf("command %q not found on PATH", cmdStr))
			} else {
				emit("lsp."+name, "PASS", cmdStr)
			}
		}
	}

	// Project root found.
	root := paths.FindProjectRoot(".")
	hasMarker := false
	for _, m := range []string{".git", ".affer", "package.json", "go.mod"} {
		if _, err := os.Stat(filepath.Join(root, m)); err == nil {
			hasMarker = true
			break
		}
	}
	if root != "" && hasMarker {
		emit("project-root", "PASS", root)
	} else {
		emit("project-root", "WARN", "no .git/package.json marker; using cwd")
	}

	// Runtime/tooling diagnostics.
	if gitPath, err := exec.LookPath("git"); err == nil {
		emit("git", "PASS", gitPath)
	} else {
		emit("git", "WARN", "git not found on PATH")
	}
	emit("runtime", "PASS", runtime.Version()+" "+runtime.GOOS+"/"+runtime.GOARCH)

	// Data dir writable.
	// Bootstrap the data dir if missing so a fresh install passes doctor.
	_ = os.MkdirAll(dataDir, 0o755)
	if f, err := os.CreateTemp(dataDir, ".doctor-write-probe-*"); err != nil {
		emit("data-dir", "FAIL", fmt.Sprintf("%s: %v", dataDir, err))
	} else {
		probePath := f.Name()
		_, werr := f.Write([]byte("ok"))
		cerr := f.Close()
		_ = os.Remove(probePath)
		if werr != nil {
			emit("data-dir", "FAIL", fmt.Sprintf("%s: %v", dataDir, werr))
		} else if cerr != nil {
			emit("data-dir", "FAIL", fmt.Sprintf("%s: %v", dataDir, cerr))
		} else {
			emit("data-dir", "PASS", dataDir)
		}
	}
	if cfg != nil {
		tStatus, tDetail := formatTelemetryDoctorDetail(cfg, dataDir, c.NoTelemetry)
		emit("telemetry", tStatus, tDetail)
		if cfg.Offline {
			emit("offline", "PASS", "enabled (remote egress & telemetry blocked; localhost/LAN only)")
		} else {
			emit("offline", "PASS", "disabled (online mode)")
		}
		customLocal := map[string]string{}
		for name, p := range cfg.Providers {
			if p != nil && !p.Disabled && local.IsLocalProvider(name, p.BaseURL) && strings.TrimSpace(p.BaseURL) != "" {
				customLocal[name] = p.BaseURL
			}
		}
		lctx, lcancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		statuses := local.ProbeAll(lctx, customLocal)
		lcancel()
		for _, st := range statuses {
			if st.Reachable {
				emit("local."+st.Provider, "PASS", fmt.Sprintf("%s (%d model(s))", st.RootURL, len(st.Models)))
			} else {
				emit("local."+st.Provider, "PASS", fmt.Sprintf("%s (not running)", st.RootURL))
			}
		}
	}

	failed := false
	for _, r := range results {
		if r.Status == "FAIL" {
			failed = true
			break
		}
	}
	if asJSON {
		data, _ := json.MarshalIndent(results, "", "  ")
		fmt.Fprintln(c.out(), string(data))
	} else {
		for _, r := range results {
			fmt.Fprintf(c.out(), "%-4s %-16s %s\n", r.Status, r.Name, r.Detail)
		}
	}
	if failed {
		return ExitError
	}
	return ExitOK
}
