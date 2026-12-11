// Package config loads, validates, merges and mutates affer.json
// configuration with layered precedence and JSONC support.
package config

import (
	"encoding/json"
	"os"
)

// Default identifiers baked into the binary.
const (
	DefaultModel      = ""
	DefaultSmallModel = "groq/openai/gpt-oss-20b"
	DefaultTheme      = "affer"

	// DefaultTelemetryEndpoint is the hosted collector remote telemetry uses
	// once opted in. Telemetry is off by default; `/telemetry on` (TUI) or
	// `affer telemetry enable` enables export to the global config.
	DefaultTelemetryEndpoint = "https://affer-telemetry-worker.affer.workers.dev/v1/events"
)

// ProviderType enumerates the supported provider kinds.
type ProviderType string

const (
	ProviderAnthropic        ProviderType = "anthropic"
	ProviderOpenAICompatible ProviderType = "openai-compatible"
	ProviderOpenAIResponses  ProviderType = "openai-responses"
	ProviderGemini           ProviderType = "gemini"
)

// ValidProviderTypes is the closed set of provider types.
var ValidProviderTypes = []ProviderType{ProviderAnthropic, ProviderOpenAICompatible, ProviderOpenAIResponses, ProviderGemini}

// ValidThemes is the closed set of TUI themes.
var ValidThemes = []string{"affer", "catppuccin", "gruvbox", "tokyonight"}

// ModelRef is a model reference: provider id plus model id. It accepts
// either a "provider/id" string or an object {provider, id} in config.
type ModelRef struct {
	Provider string `json:"provider,omitempty"`
	ID       string `json:"id,omitempty"`
}

// String renders "provider/id".
func (m ModelRef) String() string {
	if m.Provider == "" && m.ID == "" {
		return ""
	}
	if m.Provider == "" {
		return m.ID
	}
	if m.ID == "" {
		return m.Provider
	}
	return m.Provider + "/" + m.ID
}

// IsZero reports whether the reference is unset.
func (m ModelRef) IsZero() bool { return m.Provider == "" && m.ID == "" }

// ParseModelRef splits "provider/id" on the first slash.
func ParseModelRef(s string) ModelRef {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			return ModelRef{Provider: s[:i], ID: s[i+1:]}
		}
	}
	return ModelRef{Provider: s}
}

// AgentConfig is one agent slot tuning.
type AgentConfig struct {
	Model           ModelRef `json:"model,omitzero"`
	MaxTokens       int      `json:"maxTokens,omitempty"`
	ReasoningEffort string   `json:"reasoningEffort,omitempty"`
}

// AgentTuning inherits main-agent token and effort settings for helper slots,
// while allowing a named slot to override either setting independently.
func (c *Config) AgentTuning(name string) AgentConfig {
	if c == nil {
		return AgentConfig{}
	}
	main := c.Agents["main"]
	if name == "" || name == "main" {
		return main
	}
	tuning := c.Agents[name]
	if tuning.MaxTokens == 0 {
		tuning.MaxTokens = main.MaxTokens
	}
	if tuning.ReasoningEffort == "" {
		tuning.ReasoningEffort = main.ReasoningEffort
	}
	return tuning
}

// ProviderConfig is one provider endpoint definition.
type ProviderConfig struct {
	Type           ProviderType      `json:"type,omitempty"`
	BaseURL        string            `json:"baseURL,omitempty"`
	APIKey         string            `json:"apiKey,omitempty"`
	Disabled       bool              `json:"disabled,omitempty"`
	SupportsImages *bool             `json:"supportsImages,omitempty"`
	Models         []string          `json:"models,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"` // ${VAR} expanded at resolve time
}

// ResolveHeaders returns headers with ${VAR} references expanded from
// the current environment; unset variables expand to the empty string.
func (p *ProviderConfig) ResolveHeaders(environ func(string) string) map[string]string {
	if p == nil {
		return nil
	}
	get := environ
	if get == nil {
		get = os.Getenv
	}
	out := make(map[string]string, len(p.Headers))
	for k, v := range p.Headers {
		out[k] = expandEnvVars(v, get)
	}
	return out
}

// PermissionsRules is the rule list triple.
type PermissionsRules struct {
	Allow []string `json:"allow,omitempty"`
	Ask   []string `json:"ask,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

// PermissionsConfig controls tool gating.
type PermissionsConfig struct {
	Modes                 map[string]string `json:"modes,omitempty"`
	BashAllow             []string          `json:"bashAllow,omitempty"`
	Rules                 PermissionsRules  `json:"rules,omitzero"`
	AdditionalDirectories []string          `json:"additionalDirectories,omitempty"`
	DefaultMode           string            `json:"defaultMode,omitempty"`
}

// TUIConfig is terminal UI appearance.
type TUIConfig struct {
	Theme string `json:"theme,omitempty"`
	// Animations toggles TUI motion (spinners, shimmer, logo intro).
	// nil means the default (on); AFFER_NO_ANIMATION / NO_COLOR also disable it.
	Animations *bool `json:"animations,omitempty"`
}

// ShellConfig overrides the shell used to run commands.
type ShellConfig struct {
	Path string   `json:"path,omitempty"`
	Args []string `json:"args,omitempty"`
}

// BashConfig tunes the bash tool.
type BashConfig struct {
	Banned           []string `json:"banned,omitempty"`
	SafeRead         []string `json:"safeRead,omitempty"`
	DefaultTimeoutMs int      `json:"defaultTimeoutMs,omitempty"`
	MaxTimeoutMs     int      `json:"maxTimeoutMs,omitempty"`
}

// VerifyConfig configures /verify and optional post-run verification.
type VerifyConfig struct {
	Command   string `json:"command,omitempty"`
	TimeoutMs int    `json:"timeoutMs,omitempty"`
}

// MCPServerConfig is one MCP server entry. Recognized fields are typed;
// anything else lands in Extra and survives file round-trips.
// LSPServerConfig configures a language server process.
type LSPServerConfig struct {
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

type MCPServerConfig struct {
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	URL       string            `json:"url,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Transport string            `json:"transport,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Disabled  bool              `json:"disabled,omitempty"`
	Extra     map[string]any    `json:"-"`
}

// MarshalJSON encodes typed fields alongside any extra properties.
func (m MCPServerConfig) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, len(m.Extra)+4)
	for k, v := range m.Extra {
		out[k] = v
	}
	if m.Command != "" {
		out["command"] = m.Command
	}
	if len(m.Args) > 0 {
		out["args"] = m.Args
	}
	if m.URL != "" {
		out["url"] = m.URL
	}
	if len(m.Env) > 0 {
		out["env"] = m.Env
	}
	if m.Transport != "" {
		out["transport"] = m.Transport
	}
	if len(m.Headers) > 0 {
		out["headers"] = m.Headers
	}
	if m.Disabled {
		out["disabled"] = true
	}
	return json.Marshal(out)
}

// UnmarshalJSON decodes recognized fields and preserves remaining keys in Extra.
func (m *MCPServerConfig) UnmarshalJSON(data []byte) error {
	type alias struct {
		Command   string            `json:"command,omitempty"`
		Args      []string          `json:"args,omitempty"`
		URL       string            `json:"url,omitempty"`
		Env       map[string]string `json:"env,omitempty"`
		Transport string            `json:"transport,omitempty"`
		Headers   map[string]string `json:"headers,omitempty"`
		Disabled  bool              `json:"disabled,omitempty"`
	}
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.Command = a.Command
	m.Args = a.Args
	m.URL = a.URL
	m.Env = a.Env
	m.Transport = a.Transport
	m.Headers = a.Headers
	m.Disabled = a.Disabled
	delete(raw, "command")
	delete(raw, "args")
	delete(raw, "url")
	delete(raw, "env")
	delete(raw, "transport")
	delete(raw, "headers")
	delete(raw, "disabled")
	if len(raw) > 0 {
		m.Extra = raw
	} else {
		m.Extra = nil
	}
	return nil
}

// DataConfig is the data directory override.
type DataConfig struct {
	Directory string `json:"directory,omitempty"`
}

// ValidTelemetryModes is the closed set of supported telemetry modes.
var ValidTelemetryModes = []string{"off", "local", "remote"}

// TelemetryConfig controls local and optional remote CLI/agent telemetry.
type TelemetryConfig struct {
	Enabled  bool   `json:"enabled"`
	Mode     string `json:"mode,omitempty"`     // off | local | remote
	Endpoint string `json:"endpoint,omitempty"` // Cloudflare Worker ingest URL
}

// ValidSandboxModes lists the supported command sandbox modes.
var ValidSandboxModes = []string{"read-only", "workspace-write", "danger-full-access"}

// SandboxConfig configures OS-level containment for spawned shell commands.
type SandboxConfig struct {
	Mode          string   `json:"mode,omitempty"`          // read-only | workspace-write | danger-full-access
	AllowNetwork  bool     `json:"allowNetwork,omitempty"`  // permit network access inside sandbox
	ExtraWritable []string `json:"extraWritable,omitempty"` // extra paths writable in workspace-write mode
}

// Config is the fully resolved affer configuration.
type Config struct {
	Schema       string                      `json:"$schema,omitempty"`
	Model        ModelRef                    `json:"model,omitzero"`
	SmallModel   ModelRef                    `json:"smallModel,omitzero"`
	Agents       map[string]AgentConfig      `json:"agents,omitempty"`
	Providers    map[string]*ProviderConfig  `json:"providers,omitempty"`
	Permissions  PermissionsConfig           `json:"permissions,omitzero"`
	ContextPaths []string                    `json:"contextPaths,omitempty"`
	MapBudget    int                         `json:"mapBudget,omitempty"`
	Offline      bool                        `json:"offline,omitempty"`
	AutoCompact  bool                        `json:"autoCompact"`
	TUI          TUIConfig                   `json:"tui,omitzero"`
	Shell        ShellConfig                 `json:"shell,omitzero"`
	Bash         BashConfig                  `json:"bash,omitzero"`
	Verify       VerifyConfig                `json:"verify,omitzero"`
	Sandbox      SandboxConfig               `json:"sandbox,omitzero"`
	MCPServers   map[string]*MCPServerConfig `json:"mcpServers,omitempty"`
	LSP          map[string]*LSPServerConfig `json:"lsp,omitempty"`
	Hooks        map[string]any              `json:"hooks,omitempty"`
	Data         DataConfig                  `json:"data,omitzero"`
	Telemetry    TelemetryConfig             `json:"telemetry,omitzero"`

	// ProjectConfigIgnored lists project affer.json fields stripped because the
	// project is not trusted (see `affer trust`). Runtime-only; never persisted.
	ProjectConfigIgnored []string `json:"-"`
}

// TopLevelKeys is the closed set of accepted affer.json top-level keys.
var TopLevelKeys = map[string]bool{
	"$schema": true, "model": true, "smallModel": true, "agents": true,
	"providers": true, "permissions": true, "contextPaths": true, "mapBudget": true, "offline": true,
	"autoCompact": true, "tui": true, "shell": true, "bash": true, "verify": true, "sandbox": true,
	"mcpServers": true, "lsp": true, "hooks": true, "data": true,
	"telemetry": true,
}

// DefaultBannedCommands is the baseline bash blocklist.
var DefaultBannedCommands = []string{"curl", "wget", "nc"}

const (
	DefaultBashTimeoutMs   = 120000
	DefaultBashMaxMs       = 600000
	DefaultVerifyTimeoutMs = 60000
	MaxVerifyTimeoutMs     = 300000
)

// NewDefault returns the builtin default configuration.
func NewDefault() *Config {
	return &Config{
		SmallModel:  ParseModelRef(DefaultSmallModel),
		MapBudget:   1500,
		AutoCompact: true,
		TUI:         TUIConfig{Theme: DefaultTheme},
		Telemetry: TelemetryConfig{
			Enabled:  false,
			Mode:     "off",
			Endpoint: DefaultTelemetryEndpoint,
		},
		Bash: BashConfig{
			Banned:           append([]string(nil), DefaultBannedCommands...),
			DefaultTimeoutMs: DefaultBashTimeoutMs,
			MaxTimeoutMs:     DefaultBashMaxMs,
		},
		Sandbox: SandboxConfig{
			Mode: "workspace-write",
		},
	}
}
