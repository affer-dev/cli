package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/local"
	"github.com/affer-dev/affer/internal/modelselect"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

// loadConfig builds the effective config honoring --config/--data-dir.
func (c *CLI) loadConfig() (*config.Config, error) {
	cfg, err := config.Load(config.Options{ExtraPath: c.Config})
	if err != nil {
		return nil, err
	}
	if c.DataDir != "" {
		cfg.Data.Directory = c.DataDir
	}
	if c.SandboxMode != "" {
		cfg.Sandbox.Mode = c.SandboxMode
	}
	if c.MapBudgetSet {
		cfg.MapBudget = c.MapBudget
	}
	if c.Offline {
		cfg.Offline = true
	}
	if cfg.Offline {
		cfg.Telemetry.Enabled = false
		cfg.Telemetry.Mode = "off"
		cfg.Telemetry.Endpoint = ""
	}
	return cfg, nil
}

// dbPath returns the session database path for cfg, creating the dir.
func dbPath(cfg *config.Config) string {
	return paths.DefaultDBPath(cfg.Data.Directory)
}

func (c *CLI) effectiveDataDir(cfg *config.Config) string {
	if c.DataDir != "" {
		return c.DataDir
	}
	if cfg != nil && cfg.Data.Directory != "" {
		return cfg.Data.Directory
	}
	return paths.DataDir()
}

func (c *CLI) recentSessionModels(cfg *config.Config, st *store.Store) []string {
	if st == nil {
		dbFile := filepath.Join(c.effectiveDataDir(cfg), "state.db")
		if _, err := os.Stat(dbFile); err != nil {
			return nil
		}
		opened, err := store.Open(dbFile)
		if err != nil {
			return nil
		}
		defer opened.Close()
		st = opened
	}
	sessList, err := st.ListSessionsWithFilter(store.ListSessionsFilter{AllProjects: true, Limit: 15, SortBy: "updated"})
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(sessList))
	for _, s := range sessList {
		if s.Model != "" {
			out = append(out, s.Model)
		}
	}
	return out
}

func (c *CLI) resolveModel(cfg *config.Config, explicit string, st *store.Store) string {
	dataDir := c.effectiveDataDir(cfg)
	var sessModels []string
	if strings.TrimSpace(explicit) == "" && (cfg == nil || cfg.Model.IsZero()) {
		sessModels = c.recentSessionModels(cfg, st)
	}
	return modelselect.ResolveInitial(modelselect.ResolveOptions{
		ExplicitModel: explicit,
		Cfg:           cfg,
		DataDir:       dataDir,
		SessionModels: sessModels,
	})
}

// aiProviderConfig maps a config provider entry to an ai.ProviderConfig.
func aiProviderConfig(name string, p *config.ProviderConfig, dataDirs ...string) ai.ProviderConfig {
	out := ai.ProviderConfig{Name: name, Models: map[string]schema.ModelPrice{}}
	if p != nil {
		out.Type = string(p.Type)
		out.BaseURL = p.BaseURL
		out.APIKey = p.APIKey
		out.Headers = p.ResolveHeaders(os.Getenv)
		out.Disabled = p.Disabled
	}
	if preset, ok := ai.Presets[name]; ok {
		if out.Type == "" {
			out.Type = preset.Type
		}
		if out.BaseURL == "" {
			out.BaseURL = preset.BaseURL
		}
		if out.EnvVar == "" {
			out.EnvVar = preset.EnvVar
		}
		out.NoAuth = preset.NoAuth
	}
	if out.Type == "" {
		out.Type = "openai-compatible"
	}
	// Adapters receive a bare model ID, while the shared catalog is keyed by
	// provider/model. Populate the adapter metadata from builtin and cached
	// entries so context limits, capabilities and pricing survive normal run,
	// serve, and helper execution even before a live /models refresh.
	dataDir := ""
	if len(dataDirs) > 0 {
		dataDir = dataDirs[0]
	}
	if dataDir == "" {
		dataDir = paths.DataDir()
	}
	for ref, price := range ai.EffectiveCatalog(dataDir) {
		provider, modelID := ai.ParseModelRef(ref)
		if provider == name && modelID != "" {
			out.Models[modelID] = price
		}
	}
	if p != nil {
		for _, configured := range p.Models {
			modelID := strings.TrimSpace(configured)
			if modelID == "" {
				continue
			}
			if provider, bare := ai.ParseModelRef(modelID); provider == name && bare != "" {
				modelID = bare
			}
			if _, ok := out.Models[modelID]; !ok {
				out.Models[modelID] = schema.ModelPrice{
					ContextWindow:    200000,
					DefaultMaxTokens: 8192,
					PricingUnknown:   true,
				}
			}
		}
	}
	return out
}

// resolveProvider builds a provider for a "provider/model" reference,
// resolving the API key via env -> auth.json -> config literal.
func (c *CLI) resolveProvider(cfg *config.Config, modelRef string) (ai.Provider, schema.ModelPrice, error) {
	providerName, modelID := ai.ParseModelRef(modelRef)
	if providerName == "" {
		return nil, schema.ModelPrice{}, fmt.Errorf("model %q is missing a provider prefix (want provider/model)", modelRef)
	}
	auth, _ := config.LoadAuth(paths.AuthPath())
	provCfg, hasProv := cfg.Providers[providerName]
	aiCfg := aiProviderConfig(providerName, provCfg, c.effectiveDataDir(cfg))
	if hasProv && provCfg != nil && provCfg.Disabled {
		return nil, schema.ModelPrice{}, fmt.Errorf("provider %q is disabled in config", providerName)
	}
	if err := local.CheckEndpointAllowed(aiCfg.BaseURL, cfg != nil && cfg.Offline); err != nil {
		return nil, schema.ModelPrice{}, err
	}
	if !aiCfg.NoAuth && aiCfg.APIKey == "" {
		rr := config.ResolveKey(providerName, cfg, auth, paths.AuthPath())
		if rr.Key == "" {
			hint := aiCfg.EnvVar
			if hint == "" {
				hint = "AFFER_" + upper(providerName) + "_API_KEY"
			}
			return nil, schema.ModelPrice{}, fmt.Errorf("no API key for provider %q; set %s or run `affer auth login %s`", providerName, hint, providerName)
		}
		aiCfg.APIKey = rr.Key
	}
	prov, err := ai.NewProvider(aiCfg)
	if err != nil {
		return nil, schema.ModelPrice{}, err
	}
	price := modelPrice(cfg, aiCfg, providerName, modelID)
	if local.IsLocalProvider(providerName, aiCfg.BaseURL) {
		mapBudget := 1500
		if cfg != nil {
			mapBudget = cfg.MapBudget
		}
		price, _ = local.EnrichModelPrice(context.Background(), providerName, aiCfg.BaseURL, modelID, price, mapBudget)
	}
	return prov, price, nil
}

// modelPrice looks up pricing from the catalog then provider overrides.
func modelPrice(cfg *config.Config, aiCfg ai.ProviderConfig, providerName, modelID string) schema.ModelPrice {
	// Use the same adapter metadata passed to the provider first. This keeps
	// precheck limits/capabilities and usage accounting identical when a
	// --data-dir override or an explicit provider model entry is active.
	if p, ok := aiCfg.Models[modelID]; ok {
		return p
	}
	dataDir := ""
	if cfg != nil {
		dataDir = cfg.Data.Directory
	}
	catalog := ai.EffectiveCatalog(dataDir)
	if p, ok := catalog[providerName+"/"+modelID]; ok {
		return p
	}
	return schema.ModelPrice{ContextWindow: 200000, DefaultMaxTokens: 8192, PricingUnknown: true}
}

func upper(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r >= 'a' && r <= 'z' {
			r -= 32
		}
		out = append(out, r)
	}
	return string(out)
}

// isTTY reports whether f is an interactive terminal.
func isTTY(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// projectDir returns the effective project directory.
func projectDir() string {
	if root := paths.FindProjectRoot("."); root != "" {
		return root
	}
	wd, _ := os.Getwd()
	return wd
}

// aiPrice aliases schema.ModelPrice (readability at call sites).
type aiPrice = schema.ModelPrice

// resolveVia resolves any model ref against cfg, falling back to the
// connected/recent model for empty refs.
func resolveVia(cfg *config.Config, modelRef string) (ai.Provider, schema.ModelPrice, error) {
	if modelRef == "" {
		dataDir := ""
		if cfg != nil {
			dataDir = cfg.Data.Directory
		}
		if dataDir == "" {
			dataDir = paths.DataDir()
		}
		modelRef = modelselect.ResolveInitial(modelselect.ResolveOptions{Cfg: cfg, DataDir: dataDir})
	}
	if modelRef == "" {
		return nil, schema.ModelPrice{}, fmt.Errorf("no model configured and no connected provider found; set \"model\" in affer.json or run `affer auth login <provider>`")
	}
	providerName, _ := ai.ParseModelRef(modelRef)
	auth, _ := config.LoadAuth(paths.AuthPath())
	provCfg := cfg.Providers[providerName]
	dataDir := ""
	if cfg != nil {
		dataDir = cfg.Data.Directory
	}
	aiCfg := aiProviderConfig(providerName, provCfg, dataDir)
	if err := local.CheckEndpointAllowed(aiCfg.BaseURL, cfg != nil && cfg.Offline); err != nil {
		return nil, schema.ModelPrice{}, err
	}
	if !aiCfg.NoAuth && aiCfg.APIKey == "" {
		rr := config.ResolveKey(providerName, cfg, auth, paths.AuthPath())
		if rr.Err != nil {
			return nil, schema.ModelPrice{}, fmt.Errorf("load credentials for provider %q: %w", providerName, rr.Err)
		}
		if rr.Key == "" {
			return nil, schema.ModelPrice{}, fmt.Errorf("no API key for provider %q; set %s", providerName, envHint(cfg, providerName))
		}
		aiCfg.APIKey = rr.Key
	}
	prov, err := ai.NewProvider(aiCfg)
	if err != nil {
		return nil, schema.ModelPrice{}, err
	}
	catalog := ai.EffectiveCatalog(dataDir)
	price := schema.ModelPrice{ContextWindow: 200000, DefaultMaxTokens: 8192, PricingUnknown: true}
	_, modelID := ai.ParseModelRef(modelRef)
	if p, ok := aiCfg.Models[modelID]; ok {
		price = p
	} else if p, ok := catalog[modelRef]; ok {
		price = p
	}
	if local.IsLocalProvider(providerName, aiCfg.BaseURL) {
		mapBudget := 1500
		if cfg != nil {
			mapBudget = cfg.MapBudget
		}
		price, _ = local.EnrichModelPrice(context.Background(), providerName, aiCfg.BaseURL, modelID, price, mapBudget)
	}
	return prov, price, nil
}
