package cli

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/paths"
)

// cmdAuth implements `afference auth` (login/logout/status).
func (c *CLI) cmdAuth(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(c.err(), "usage: afference auth <login|logout|status|list> [provider] [key]")
		return ExitUsage
	}
	switch args[0] {
	case "-h", "--help":
		fmt.Fprintln(c.out(), "usage: afference auth <login|logout|status|list> [provider] [key]")
		return ExitOK
	case "login":
		return c.authLogin(args[1:])
	case "logout":
		return c.authLogout(args[1:])
	case "status":
		return c.authStatus(args[1:])
	case "list":
		return c.authStatus(args[1:])
	default:
		fmt.Fprintf(c.err(), "afference auth: unknown subcommand %q\n", args[0])
		return ExitUsage
	}
}

func (c *CLI) authLogin(args []string) int {
	provider := ""
	key := ""
	var positional []string
flagLoop:
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-h" || a == "--help" {
			fmt.Fprintln(c.out(), "usage: afference auth login <provider> [key]")
			return ExitOK
		}
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break flagLoop
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			fmt.Fprintf(c.err(), "afference auth login: unknown flag %q\n", a)
			return ExitUsage
		}
		positional = append(positional, a)
	}
	if len(positional) > 0 {
		provider = positional[0]
	}
	if len(positional) > 1 {
		key = positional[1]
	}
	if provider == "" {
		fmt.Fprintln(c.err(), "afference auth login: provider required (e.g. anthropic, openai, gemini)")
		return ExitUsage
	}
	// CI: key may be piped on stdin.
	inIsTTY := false
	if f, ok := c.in().(*os.File); ok && isTTY(f) {
		inIsTTY = true
	}
	if key == "" && !inIsTTY {
		sc := bufio.NewScanner(c.in())
		if sc.Scan() {
			key = strings.TrimSpace(sc.Text())
		}
	}
	if key == "" {
		fmt.Fprintln(c.err(), "afference auth login: API key required (argument or piped stdin)")
		return ExitUsage
	}
	path := paths.AuthPath()
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
	}
	store_, err := config.LoadAuth(path)
	if err != nil {
		// LoadAuth already maps a missing file to an empty store; any other
		// error (corrupt JSON, unreadable file) must not be "fixed" by
		// overwriting auth.json and discarding every other saved key.
		fmt.Fprintf(c.err(), "afference: cannot read %s: %v (fix or remove it, then retry)\n", path, err)
		return ExitError
	}
	store_[provider] = key
	if err := config.SaveAuth(path, store_); err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	fmt.Fprintf(c.out(), "saved API key for %q in %s\n", provider, path)
	return ExitOK
}

func (c *CLI) authLogout(args []string) int {
	var positional []string
flagLoop:
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(c.out(), "usage: afference auth logout <provider>")
			return ExitOK
		case a == "--":
			positional = append(positional, args[i+1:]...)
			break flagLoop
		case strings.HasPrefix(a, "-") && len(a) > 1:
			fmt.Fprintf(c.err(), "afference auth logout: unknown flag %q\n", a)
			return ExitUsage
		default:
			positional = append(positional, a)
		}
	}
	if len(positional) == 0 {
		fmt.Fprintln(c.err(), "afference auth logout: provider required")
		return ExitUsage
	}
	provider := positional[0]
	path := paths.AuthPath()
	store_, err := config.LoadAuth(path)
	if err != nil {
		fmt.Fprintf(c.err(), "afference: cannot read %s: %v\n", path, err)
		return ExitError
	}
	if _, ok := store_[provider]; !ok {
		fmt.Fprintf(c.err(), "afference auth logout: no saved key for %q\n", provider)
		return ExitError
	}
	delete(store_, provider)
	if err := config.SaveAuth(path, store_); err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	fmt.Fprintf(c.out(), "removed API key for %q\n", provider)
	return ExitOK
}

func (c *CLI) authStatus(args []string) int {
	for _, a := range args {
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(c.out(), "usage: afference auth status")
			return ExitOK
		case strings.HasPrefix(a, "-") && len(a) > 1:
			fmt.Fprintf(c.err(), "afference auth status: unknown flag %q\n", a)
			return ExitUsage
		default:
			fmt.Fprintf(c.err(), "afference auth status: unexpected argument %q\n", a)
			return ExitUsage
		}
	}
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	authPath := paths.AuthPath()
	auth, _ := config.LoadAuth(authPath)
	if auth == nil {
		auth = config.AuthStore{}
	}
	providers := sortedKeys(aiPresetsNames())
	if cfg != nil {
		var custom []string
		for name := range cfg.Providers {
			if !contains(providers, name) {
				custom = append(custom, name)
			}
		}
		sort.Strings(custom)
		providers = append(providers, custom...)
	}
	dataDir := c.effectiveDataDir(cfg)
	status := 0
	for _, name := range providers {
		var provCfg *config.ProviderConfig
		if cfg != nil {
			provCfg = cfg.Providers[name]
		}
		if provCfg != nil && provCfg.Disabled {
			fmt.Fprintf(c.out(), "%-12s disabled\n", name)
			continue
		}
		if aiProviderConfig(name, provCfg, dataDir).NoAuth {
			fmt.Fprintf(c.out(), "%-12s no-auth (local)\n", name)
			continue
		}
		rr := config.ResolveKey(name, cfg, auth, authPath)
		switch {
		case rr.Key == "":
			fmt.Fprintf(c.out(), "%-12s MISSING (set %s or `afference auth login %s`)\n", name, envHint(cfg, name), name)
		case rr.Literal:
			fmt.Fprintf(c.out(), "%-12s config-literal (warning: prefer env or auth.json)\n", name)
		default:
			fmt.Fprintf(c.out(), "%-12s ok\n", name)
		}
	}
	return status
}

func envHint(cfg *config.Config, provider string) string {
	var provCfg *config.ProviderConfig
	if cfg != nil {
		provCfg = cfg.Providers[provider]
	}
	aiCfg := aiProviderConfig(provider, provCfg)
	if aiCfg.EnvVar != "" {
		return aiCfg.EnvVar
	}
	return "AFFER_" + strings.ToUpper(provider) + "_API_KEY"
}

func aiPresetsNames() map[string]bool {
	out := map[string]bool{}
	for _, name := range presetNames {
		out[name] = true
	}
	return out
}

// presetNames lists builtin provider names (duplicated from ai.Presets keys
// to avoid importing ai here).
var presetNames = []string{"anthropic", "openai", "gemini", "groq", "deepseek", "openrouter", "ollama", "llamacpp", "vllm"}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}
