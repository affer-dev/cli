package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/local"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
)

// cmdModels implements `afference models`.
func (c *CLI) cmdModels(args []string) int {
	provider := ""
	all := false
	asJSON := false
	refresh := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(c.out(), "usage: afference models [--provider <name>] [--all] [--refresh] [--offline] [--json]")
			return ExitOK
		case a == "--provider":
			if i+1 >= len(args) {
				fmt.Fprintln(c.err(), "afference models: --provider requires a value")
				return ExitUsage
			}
			i++
			provider = strings.ToLower(strings.TrimSpace(args[i]))
			if provider == "" {
				fmt.Fprintln(c.err(), "afference models: --provider requires a non-empty value")
				return ExitUsage
			}
		case strings.HasPrefix(a, "--provider="):
			provider = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--provider=")))
			if provider == "" {
				fmt.Fprintln(c.err(), "afference models: --provider requires a non-empty value")
				return ExitUsage
			}
		case a == "--all":
			all = true
		case a == "--json":
			asJSON = true
		case a == "--refresh":
			refresh = true
		case a == "--offline":
			c.Offline = true
		default:
			fmt.Fprintf(c.err(), "afference models: unknown flag %q\n", a)
			return ExitUsage
		}
	}

	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	if provider == "" {
		if active := c.resolveModel(cfg, "", nil); active != "" {
			provider, _ = ai.ParseModelRef(active)
		}
	}
	if provider == "" && !all {
		if asJSON {
			fmt.Fprintln(c.out(), "{}")
			return ExitOK
		}
		fmt.Fprintln(c.out(), "no connected providers or configured model (use --provider, --all, or `afference auth login <provider>`)")
		return ExitOK
	}

	dataDir := c.effectiveDataDir(cfg)
	catalog := ai.EffectiveCatalog(dataDir)
	if catalog == nil {
		catalog = map[string]schema.ModelPrice{}
	}
	// Configured custom IDs are discoverable even when the provider has no
	// builtin catalog entry. Their price remains explicitly unknown.
	injectProviderModels := func(name string, p *config.ProviderConfig, skipDisabled bool) {
		if p == nil || (skipDisabled && p.Disabled) {
			return
		}
		for _, id := range p.Models {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if pref, bare := ai.ParseModelRef(id); pref == name && bare != "" {
				id = bare
			}
			ref := name + "/" + id
			if _, ok := catalog[ref]; !ok {
				catalog[ref] = schema.ModelPrice{ContextWindow: 200000, DefaultMaxTokens: 8192, PricingUnknown: true}
			}
		}
	}
	if all {
		for _, name := range sortedKeys(cfg.Providers) {
			injectProviderModels(name, cfg.Providers[name], true)
		}
	} else if provider != "" {
		injectProviderModels(provider, cfg.Providers[provider], false)
	}
	if refresh && (cfg.Offline || c.Offline) && provider != "" {
		baseURL := aiProviderConfig(provider, cfg.Providers[provider], dataDir).BaseURL
		if err := local.CheckEndpointAllowed(baseURL, true); err != nil {
			fmt.Fprintf(c.err(), "afference models: --refresh blocked for remote provider %q: %v\n", provider, err)
			return ExitError
		}
	}
	if refresh || len(catalog) == 0 {
		fetched := c.fetchCatalog(cfg, provider)
		if (refresh && (all || provider == "")) || local.IsLocalProvider(provider, aiProviderConfig(provider, cfg.Providers[provider], dataDir).BaseURL) {
			if probed := c.probeLocalCatalog(cfg, provider); len(probed) > 0 {
				if fetched == nil {
					fetched = map[string]schema.ModelPrice{}
				}
				for k, v := range probed {
					fetched[k] = v
				}
			}
		}
		if len(fetched) > 0 {
			// /models commonly omits rates and capability fields. Merge partial
			// records so refresh cannot erase authoritative builtin/cache data or
			// turn a known paid model into a free one.
			catalog = ai.MergeCatalog(catalog, fetched)
			_ = ai.SaveCatalog(dataDir, catalog)
		}
	}

	var keys []string
	if all {
		for k := range catalog {
			keys = append(keys, k)
		}
	} else {
		for k := range catalog {
			if strings.HasPrefix(k, provider+"/") {
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		if asJSON {
			fmt.Fprintln(c.out(), "{}")
			return ExitOK
		}
		fmt.Fprintf(c.out(), "no models for provider %q in catalog\n", provider)
		return ExitOK
	}
	if asJSON {
		out := map[string]schema.ModelPrice{}
		for _, k := range keys {
			out[k] = catalog[k]
		}
		enc := json.NewEncoder(c.out())
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return ExitOK
	}
	for _, k := range keys {
		p := catalog[k]
		if p.PricingUnknown {
			fmt.Fprintf(c.out(), "%s  ctx=%d  pricing=unknown\n", k, p.ContextWindow)
			continue
		}
		fmt.Fprintf(c.out(), "%s  ctx=%d  in=$%.2f/1M  out=$%.2f/1M\n", k, p.ContextWindow, p.Input, p.Output)
	}
	return ExitOK
}

// fetchCatalog attempts a live /models fetch from the provider; failures
// are non-fatal (offline environments fall back to builtins).
func (c *CLI) fetchCatalog(cfg *config.Config, provider string) map[string]schema.ModelPrice {
	authPath := paths.AuthPath()
	auth, _ := config.LoadAuth(authPath)
	if auth == nil {
		auth = config.AuthStore{}
	}
	var provCfg *config.ProviderConfig
	if cfg != nil {
		provCfg = cfg.Providers[provider]
	}
	aiCfg := aiProviderConfig(provider, provCfg, c.effectiveDataDir(cfg))
	if err := local.CheckEndpointAllowed(aiCfg.BaseURL, c.Offline || (cfg != nil && cfg.Offline)); err != nil {
		return nil
	}
	if !aiCfg.NoAuth && aiCfg.APIKey == "" {
		if rr := config.ResolveKey(provider, cfg, auth, authPath); rr.Key != "" {
			aiCfg.APIKey = rr.Key
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return ai.FetchCatalog(ctx, aiCfg)
}

func (c *CLI) probeLocalCatalog(cfg *config.Config, onlyProvider string) map[string]schema.ModelPrice {
	custom := map[string]string{}
	mapBudget := 1500
	if cfg != nil {
		mapBudget = cfg.MapBudget
		for name, p := range cfg.Providers {
			if p != nil && !p.Disabled && local.IsLocalProvider(name, p.BaseURL) && strings.TrimSpace(p.BaseURL) != "" {
				custom[name] = p.BaseURL
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	statuses := local.ProbeAll(ctx, custom)
	out := map[string]schema.ModelPrice{}
	for _, st := range statuses {
		if !st.Reachable {
			continue
		}
		if onlyProvider != "" && st.Provider != onlyProvider {
			continue
		}
		for i := range st.Models {
			m := st.Models[i]
			prof := local.ResolveProfile(st.Provider, m.ModelID, &m, mapBudget)
			out[st.Provider+"/"+m.ModelID] = local.ToModelPrice(prof)
		}
	}
	return out
}
