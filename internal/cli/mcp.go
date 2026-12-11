package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/local"
	"github.com/affer-dev/affer/internal/mcp"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/procenv"
)

// cmdMCP implements `afference mcp` (list/add/remove/serve-proxy).
func (c *CLI) cmdMCP(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(c.err(), "usage: afference mcp <list|add|remove|get|serve-proxy> [flags]")
		return ExitUsage
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help":
		fmt.Fprintln(c.out(), "usage: afference mcp <list|add|remove|get|serve-proxy> [flags]")
		return ExitOK
	case "list":
		return c.mcpList(rest)
	case "add":
		return c.mcpAdd(rest)
	case "remove":
		return c.mcpRemove(rest)
	case "get":
		return c.mcpGet(rest)
	case "serve-proxy":
		return c.mcpServeProxy(rest)
	default:
		fmt.Fprintf(c.err(), "afference mcp: unknown subcommand %q\n", sub)
		return ExitUsage
	}
}

// toMCPServerConfig maps a config MCP entry to the client config.
func toMCPServerConfig(name string, sc *config.MCPServerConfig) mcp.ServerConfig {
	out := mcp.ServerConfig{Name: name}
	if sc == nil {
		return out
	}
	out.Transport = sc.Transport
	out.Command = sc.Command
	out.Args = sc.Args
	out.Env = sc.Env
	out.URL = sc.URL
	out.Headers = sc.Headers
	out.Disabled = sc.Disabled
	if out.Transport == "" {
		if sc.Command != "" {
			out.Transport = "stdio"
		} else if sc.URL != "" {
			out.Transport = "http"
		}
	}
	return out
}

func (c *CLI) mcpList(args []string) int {
	for _, a := range args {
		switch a {
		case "-h", "--help":
			fmt.Fprintln(c.out(), "usage: afference mcp list [--offline]")
			return ExitOK
		case "--offline":
			c.Offline = true
		default:
			fmt.Fprintf(c.err(), "afference mcp list: unexpected argument %q\n", a)
			return ExitUsage
		}
	}
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	if len(cfg.MCPServers) == 0 {
		fmt.Fprintln(c.out(), "no MCP servers configured")
		return ExitOK
	}
	for _, name := range sortedKeys(cfg.MCPServers) {
		mc := toMCPServerConfig(name, cfg.MCPServers[name])
		if mc.Transport == "" {
			continue
		}
		if mc.Disabled {
			fmt.Fprintf(c.out(), "%s  %s  disabled\n", name, mc.Transport)
			continue
		}
		if (cfg.Offline || c.Offline) && (mc.Transport == "http" || mc.Transport == "sse") && mc.URL != "" {
			if err := local.CheckEndpointAllowed(mc.URL, true); err != nil {
				fmt.Fprintf(c.out(), "%s  %s  skipped (offline mode)\n", name, mc.Transport)
				continue
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := mcp.Connect(ctx, mc)
		if err != nil {
			fmt.Fprintf(c.out(), "%s  %s  ERROR: %v\n", name, mc.Transport, err)
			cancel()
			continue
		}
		fmt.Fprintf(c.out(), "%s  %s  ok  tools=%d\n", name, mc.Transport, len(conn.Tools()))
		conn.Close()
		cancel()
	}
	return ExitOK
}

func (c *CLI) mcpAdd(args []string) int {
	name := ""
	var positional []string
	transport := ""
	url := ""
	env := map[string]string{}
	headers := map[string]string{}
	commandStarted := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if commandStarted {
			positional = append(positional, a)
			continue
		}
		key := a
		if k, _, ok := strings.Cut(a, "="); ok {
			key = k
		}
		val := func(flag string) (string, bool) {
			if _, after, ok := strings.Cut(a, "="); ok {
				return after, true
			}
			if i+1 >= len(args) {
				fmt.Fprintf(c.err(), "afference mcp add: %s requires a value\n", flag)
				return "", false
			}
			i++
			return args[i], true
		}
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(c.out(), "usage: afference mcp add <name> [--transport stdio|http|sse] [--url URL] [--env KEY=val] [--header KEY=val] [--] <command> [args...]")
			return ExitOK
		case key == "--transport":
			v, ok := val("--transport")
			if !ok {
				return ExitUsage
			}
			transport = v
		case key == "--url":
			v, ok := val("--url")
			if !ok {
				return ExitUsage
			}
			url = v
		case key == "--env":
			v, ok := val("--env")
			if !ok {
				return ExitUsage
			}
			k, ev, ok := strings.Cut(v, "=")
			if !ok || strings.TrimSpace(k) == "" {
				fmt.Fprintf(c.err(), "afference mcp add: invalid --env %q (want KEY=val)\n", v)
				return ExitUsage
			}
			env[k] = ev
		case key == "--header":
			v, ok := val("--header")
			if !ok {
				return ExitUsage
			}
			k, hv, ok := strings.Cut(v, "=")
			if !ok || strings.TrimSpace(k) == "" {
				fmt.Fprintf(c.err(), "afference mcp add: invalid --header %q (want KEY=val)\n", v)
				return ExitUsage
			}
			headers[k] = hv
		case a == "--":
			positional = append(positional, args[i+1:]...)
			i = len(args)
		default:
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				fmt.Fprintf(c.err(), "afference mcp add: unknown flag %q (use -- before command flags)\n", a)
				return ExitUsage
			}
			if name == "" {
				name = a
			} else {
				commandStarted = true
				positional = append(positional, a)
			}
		}
	}
	if transport != "" && transport != "stdio" && transport != "http" && transport != "sse" {
		fmt.Fprintf(c.err(), "afference mcp add: invalid --transport %q (want stdio|http|sse)\n", transport)
		return ExitUsage
	}
	if (transport == "http" || transport == "sse") && strings.TrimSpace(url) == "" {
		fmt.Fprintf(c.err(), "afference mcp add: --url is required for --transport %s\n", transport)
		return ExitUsage
	}
	if name == "" || (len(positional) == 0 && strings.TrimSpace(url) == "") {
		fmt.Fprintln(c.err(), "usage: afference mcp add <name> [--transport stdio|http|sse] [--url URL] [--env KEY=val] [--header KEY=val] [--] <command> [args...]")
		return ExitUsage
	}

	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	entry := map[string]any{}
	if transport != "" {
		entry["transport"] = transport
	}
	if url != "" || transport == "http" || transport == "sse" {
		entry["url"] = url
	} else {
		entry["command"] = positional[0]
		if len(positional) > 1 {
			entry["args"] = toAnyList(positional[1:])
		}
	}
	if len(env) > 0 {
		entry["env"] = mapToAnyMap(env)
	}
	if len(headers) > 0 {
		entry["headers"] = mapToAnyMap(headers)
	}
	if cfg.MCPServers != nil && cfg.MCPServers[name] != nil {
		fmt.Fprintf(c.err(), "afference mcp add: server %q already exists (remove it first)\n", name)
		return ExitError
	}
	if err := c.writeMCPEntry(name, entry); err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	fmt.Fprintf(c.out(), "added MCP server %q\n", name)
	return ExitOK
}

func (c *CLI) mcpGet(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(c.out(), "usage: afference mcp get <name>")
		return ExitOK
	}
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(c.err(), "usage: afference mcp get <name>")
		return ExitUsage
	}
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	sc := cfg.MCPServers[args[0]]
	if sc == nil {
		fmt.Fprintf(c.err(), "afference mcp get: no such server %q\n", args[0])
		return ExitError
	}
	data, err := json.MarshalIndent(sc, "", "  ")
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	fmt.Fprintln(c.out(), string(data))
	return ExitOK
}

func (c *CLI) mcpRemove(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(c.out(), "usage: afference mcp remove <name>")
		return ExitOK
	}
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(c.err(), "usage: afference mcp remove <name>")
		return ExitUsage
	}
	name := args[0]
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	if cfg.MCPServers == nil || cfg.MCPServers[name] == nil {
		fmt.Fprintf(c.err(), "afference mcp remove: no such server %q\n", name)
		return ExitError
	}
	path := c.mcpConfigPath()
	if err := config.RemoveKey(path, []string{"mcpServers", name}); err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	fmt.Fprintf(c.out(), "removed MCP server %q\n", name)
	return ExitOK
}

// mcpConfigPath picks the file mutated by mcp add/remove: the extra
// --config layer when given, else the global affer.json.
func (c *CLI) mcpConfigPath() string {
	if c.Config != "" {
		return c.Config
	}
	return paths.GlobalConfigPath()
}

func (c *CLI) writeMCPEntry(name string, entry map[string]any) error {
	path := c.mcpConfigPath()
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		doc := map[string]any{"mcpServers": map[string]any{name: entry}}
		data, _ := json.MarshalIndent(doc, "", "  ")
		return os.WriteFile(path, append(data, '\n'), 0o600)
	}
	if err := config.SetInFile(path, "mcpServers."+name, entry); err != nil {
		return err
	}
	if _, hasEnv := entry["env"]; hasEnv {
		_ = os.Chmod(path, 0o600)
	}
	if _, hasHeaders := entry["headers"]; hasHeaders {
		_ = os.Chmod(path, 0o600)
	}
	return nil
}

// mcpServeProxy bridges the local stdio JSON-RPC stream to a configured
// stdio MCP server: bytes on stdin are forwarded verbatim to the server
// process and its stdout is forwarded back.
func (c *CLI) mcpServeProxy(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(c.out(), "usage: afference mcp serve-proxy <name>")
		return ExitOK
	}
	if len(args) == 0 {
		fmt.Fprintln(c.err(), "usage: afference mcp serve-proxy <name>")
		return ExitUsage
	}
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	sc := cfg.MCPServers[args[0]]
	if sc != nil && sc.Disabled {
		fmt.Fprintf(c.err(), "afference mcp serve-proxy: %q is disabled\n", args[0])
		return ExitError
	}
	if sc == nil || sc.Command == "" {
		fmt.Fprintf(c.err(), "afference mcp serve-proxy: %q is not a configured stdio server\n", args[0])
		return ExitError
	}
	cmd := exec.Command(sc.Command, sc.Args...)
	cmd.Env = procenv.Merge(os.Environ(), sc.Env)
	procenv.PrepareTree(cmd)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	stderr := io.Discard
	if os.Getenv("AFFER_PROXY_STDERR") != "" {
		stderr = os.Stderr
	}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	pg := procenv.AssignProcessGroup(cmd)
	defer pg.Release()

	sigCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	done := make(chan struct{})
	go func() {
		select {
		case <-sigCtx.Done():
			pg.Kill(cmd)
		case <-done:
		}
	}()
	err = cmd.Wait()
	close(done)
	stopSig()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func toAnyList(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func mapToAnyMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
