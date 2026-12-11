package config

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
)

// maxConfigFileBytes caps each affer.json config layer read by Load so an
// untrusted project config or oversized file cannot exhaust memory at startup.
const maxConfigFileBytes = 2 << 20 // 2 MiB

// Options controls Load behavior.
type Options struct {
	// Dir is the starting directory for project config discovery
	// (defaults to the process working directory).
	Dir string
	// ExtraPath is the explicit --config path; it wins over every
	// other file layer. When empty, $AFFER_CONFIG is consulted.
	ExtraPath string
}

// Load builds the effective configuration by merging, left to right
// (later wins per key):
//
//	builtin defaults -> global affer.json -> project affer.json ->
//	extra (--config / $AFFER_CONFIG) file -> environment overrides.
//
// All files are parsed with schema.ParseJSONC and validated strictly;
// if any file has problems the returned error lists every issue as
// "file:line:col: jsonpath: message".
func Load(opts Options) (*Config, error) {
	var issues []string
	var layers []map[string]any

	var ignored []string
	addLayer := func(path string, required, project bool) {
		if path == "" {
			return
		}
		data, err := readBoundedRegularFile(path, maxConfigFileBytes)
		if err != nil {
			if required || !errors.Is(err, os.ErrNotExist) {
				issues = append(issues, fmt.Sprintf("%s:1:1: $: %v", path, err))
			}
			return
		}
		root, perr := schema.ParseJSONC(string(data))
		if perr != nil {
			pe, ok := perr.(*schema.ParseError)
			if ok {
				issues = append(issues, fmt.Sprintf("%s:%d:%d: $: parse error: %s", path, pe.Line, pe.Col, pe.Msg))
			} else {
				issues = append(issues, fmt.Sprintf("%s:1:1: $: parse error: %v", path, perr))
			}
			return
		}
		issues = append(issues, validateNode(path, root)...)
		layer := nodeToMap(root)
		if project && !IsProjectConfigTrusted(path, data) {
			// Untrusted project config may not run hooks/LSP, redirect
			// providers, or loosen permissions until the user runs `affer trust`.
			ignored = append(ignored, stripUntrustedProject(layer)...)
		}
		layers = append(layers, layer)
	}

	// Defaults as the base layer (no default primary model; active model is
	// resolved from configured/connected providers and recent usage).
	base := map[string]any{
		"smallModel":  DefaultSmallModel,
		"mapBudget":   float64(1500),
		"autoCompact": true,
		"tui":         map[string]any{"theme": DefaultTheme},
		"bash": map[string]any{
			"banned":           toAnyList(DefaultBannedCommands),
			"defaultTimeoutMs": float64(DefaultBashTimeoutMs),
			"maxTimeoutMs":     float64(DefaultBashMaxMs),
		},
		"sandbox": map[string]any{
			"mode": "workspace-write",
		},
		"telemetry": map[string]any{
			"enabled":  false,
			"mode":     "off",
			"endpoint": DefaultTelemetryEndpoint,
		},
	}

	addLayer(paths.GlobalConfigPath(), false, false)
	addLayer(projectConfigPath(opts.Dir), false, true)
	if opts.ExtraPath != "" {
		addLayer(opts.ExtraPath, true, false)
	} else if v := os.Getenv("AFFER_CONFIG"); v != "" {
		addLayer(v, true, false)
	}

	if len(issues) > 0 {
		return nil, &ValidationError{Issues: issues}
	}

	merged := base
	for _, l := range layers {
		merged = nodeToMapOf(mergeValue(merged, l))
	}

	cfg := decodeConfig(valueToNode(merged))
	cfg.ProjectConfigIgnored = ignored
	applyEnvOverrides(cfg)
	expandHeaders(cfg)
	return cfg, nil
}

func nodeToMapOf(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func toAnyList(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func projectConfigPath(dir string) string {
	if dir == "" {
		dir = "."
	}
	return paths.FindProjectConfig(dir)
}

// applyEnvOverrides applies AFFER_* environment overrides on top of the
// merged file configuration.
func applyEnvOverrides(cfg *Config) {
	if v := os.Getenv("AFFER_MODEL"); v != "" {
		cfg.Model = ParseModelRef(v)
	}
	if v := os.Getenv("AFFER_SMALL_MODEL"); v != "" {
		cfg.SmallModel = ParseModelRef(v)
	}
	if ep := os.Getenv("AFFER_LOCAL_ENDPOINT"); ep != "" {
		if cfg.Providers == nil {
			cfg.Providers = map[string]*ProviderConfig{}
		}
		p, exists := cfg.Providers["local"]
		if !exists || p == nil {
			p = &ProviderConfig{Type: ProviderOpenAICompatible}
			cfg.Providers["local"] = p
		}
		if p.Type == "" {
			p.Type = ProviderOpenAICompatible
		}
		p.BaseURL = ep
	}
	if v := os.Getenv("AFFER_DATA_DIR"); v != "" {
		cfg.Data.Directory = v
	}
	if v := strings.TrimSpace(os.Getenv("AFFER_TELEMETRY_ENDPOINT")); v != "" {
		cfg.Telemetry.Endpoint = v
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("AFFER_TELEMETRY"))); v != "" {
		switch v {
		case "0", "false", "off", "no":
			cfg.Telemetry.Enabled = false
			cfg.Telemetry.Mode = "off"
		case "1", "true", "on", "yes":
			cfg.Telemetry.Enabled = true
			if cfg.Telemetry.Mode == "" || cfg.Telemetry.Mode == "off" {
				if strings.TrimSpace(cfg.Telemetry.Endpoint) != "" {
					cfg.Telemetry.Mode = "remote"
				} else {
					cfg.Telemetry.Mode = "local"
				}
			}
		case "local", "remote":
			cfg.Telemetry.Enabled = true
			cfg.Telemetry.Mode = v
		}
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("DO_NOT_TRACK"))); v == "1" || v == "true" || v == "yes" {
		cfg.Telemetry.Enabled = false
		cfg.Telemetry.Mode = "off"
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("AFFER_OFFLINE"))); v == "1" || v == "true" || v == "on" || v == "yes" {
		cfg.Offline = true
	}
	if cfg.Offline {
		cfg.Telemetry.Enabled = false
		cfg.Telemetry.Mode = "off"
		cfg.Telemetry.Endpoint = ""
	}
}
