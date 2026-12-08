package cli

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/modelselect"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/runtime"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

// loadConfig builds the effective config honoring --config/--data-dir.
func (c *CLI) loadConfig() (*config.Config, error) {
	cfg, err := config.Load(config.Options{ExtraPath: c.Config})
	if err != nil {
		return nil, err
	}
	dataDir := c.DataDir
	if dataDir == "" && c.Env != nil {
		dataDir = c.Env["AFFER_DATA_DIR"]
	}
	if dataDir != "" {
		cfg.Data.Directory = dataDir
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
	if c.Env != nil && c.Env["AFFER_DATA_DIR"] != "" {
		return c.Env["AFFER_DATA_DIR"]
	}
	return runtime.EffectiveDataDir("", cfg)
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

// aiProviderConfig delegates to runtime.AIProviderConfig.
func aiProviderConfig(name string, p *config.ProviderConfig, dataDirs ...string) ai.ProviderConfig {
	dataDir := ""
	if len(dataDirs) > 0 {
		dataDir = dataDirs[0]
	}
	return runtime.AIProviderConfig(name, p, dataDir, nil)
}

// resolveProvider delegates to runtime.ResolveProvider.
func (c *CLI) resolveProvider(cfg *config.Config, modelRef string) (ai.Provider, schema.ModelPrice, error) {
	return runtime.ResolveProvider(cfg, c.effectiveDataDir(cfg), modelRef, nil)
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

// resolveVia delegates to runtime.ResolveProvider.
func resolveVia(cfg *config.Config, modelRef string) (ai.Provider, schema.ModelPrice, error) {
	return runtime.ResolveProvider(cfg, runtime.EffectiveDataDir("", cfg), modelRef, nil)
}

func upper(s string) string { return strings.ToUpper(s) }

func modelPrice(cfg *config.Config, aiCfg ai.ProviderConfig, providerName, modelID string) schema.ModelPrice {
	if p, ok := aiCfg.Models[modelID]; ok {
		return p
	}
	dataDir := runtime.EffectiveDataDir("", cfg)
	if p, ok := ai.EffectiveCatalog(dataDir)[providerName+"/"+modelID]; ok {
		return p
	}
	return schema.ModelPrice{ContextWindow: 200000, DefaultMaxTokens: 8192, PricingUnknown: true}
}
