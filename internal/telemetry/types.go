// Package telemetry implements privacy-safe, toggleable local JSONL and
// remote Cloudflare Worker telemetry for CLI workflows, provider reliability,
// and cross-project spend analytics.
package telemetry

const (
	// SchemaVersion identifies the wire batch payload version sent to the collector.
	SchemaVersion = 1

	ModeOff    = "off"
	ModeLocal  = "local"
	ModeRemote = "remote"
)

// Supported structured event types.
const (
	EventCLICommand    = "cli_command"
	EventSlashCommand  = "slash_command"
	EventProviderCall  = "provider_call"
	EventTurnUsage     = "turn_usage"
	EventFailureSignal = "failure_signal"
)

// Policy captures the resolved runtime telemetry state after config and env overrides.
type Policy struct {
	Enabled    bool   `json:"enabled"`
	Mode       string `json:"mode"`
	Endpoint   string `json:"endpoint,omitempty"`
	DisabledBy string `json:"disabledBy,omitempty"` // "" | config | DO_NOT_TRACK | AFFER_TELEMETRY
}

// Event is one privacy-safe structured telemetry record stored locally as JSONL
// and optionally exported in batches to a Cloudflare Worker collector.
type Event struct {
	ID         string `json:"id"`
	InstallID  string `json:"installId"`
	Timestamp  int64  `json:"ts"`
	Type       string `json:"type"`
	CLIVersion string `json:"cliVersion"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	Terminal   string `json:"terminal,omitempty"`

	// CLI & slash command usage (no arguments, prompts, or file paths).
	Command      string `json:"command,omitempty"`
	SlashCommand string `json:"slashCommand,omitempty"`
	Surface      string `json:"surface,omitempty"`
	ExitCode     *int   `json:"exitCode,omitempty"`
	Headless     bool   `json:"headless,omitempty"`
	DurationMs   int64  `json:"durationMs,omitempty"`

	// Provider reliability, turn cost/usage, and harness version tracking.
	Provider       string  `json:"provider,omitempty"`
	ModelFamily    string  `json:"modelFamily,omitempty"`
	ModelID        string  `json:"modelId,omitempty"`
	HTTPStatus     int     `json:"httpStatus,omitempty"`
	ErrorKind      string  `json:"errorKind,omitempty"`
	RetryCount     int     `json:"retryCount,omitempty"`
	LatencyMs      int64   `json:"latencyMs,omitempty"`
	SessionKind    string  `json:"sessionKind,omitempty"`
	Ephemeral      bool    `json:"ephemeral,omitempty"`
	HarnessVersion string  `json:"harnessVersion,omitempty"`
	PermissionMode string  `json:"permissionMode,omitempty"`
	InputTokens    int64   `json:"inputTokens,omitempty"`
	OutputTokens   int64   `json:"outputTokens,omitempty"`
	CacheTokens    int64   `json:"cacheTokens,omitempty"`
	CostUSD        float64 `json:"costUsd,omitempty"`
	Rounds         int     `json:"rounds,omitempty"`
	ToolCalls      int     `json:"toolCalls,omitempty"`
	ToolErrors     int     `json:"toolErrors,omitempty"`
	TurnStatus     string  `json:"turnStatus,omitempty"`

	// Aggregated failure signal classification.
	FailureClass string `json:"failureClass,omitempty"`
	Tool         string `json:"tool,omitempty"`
	Signature    string `json:"signature,omitempty"`
}

// BatchEnvelope is the wire payload sent to the Cloudflare Worker collector.
type BatchEnvelope struct {
	Schema int     `json:"schema"`
	Events []Event `json:"events"`
}

// ProviderCallInput records one LLM HTTP round completion or error.
type ProviderCallInput struct {
	ModelRef   string
	HTTPStatus int
	ErrorKind  string
	RetryCount int
	LatencyMs  int64
}

// TurnUsageInput records usage and outcome metrics for one completed turn.
type TurnUsageInput struct {
	SessionKind    string
	Ephemeral      bool
	ModelRef       string
	HarnessVersion string
	PermissionMode string
	InputTokens    int64
	OutputTokens   int64
	CacheTokens    int64
	CostUSD        float64
	DurationMs     int64
	Rounds         int
	ToolCalls      int
	ToolErrors     int
	TurnStatus     string
}

// FailureSignalInput records one sanitized harness/tool failure hotspot event.
type FailureSignalInput struct {
	FailureClass   string
	ModelRef       string
	Tool           string
	HarnessVersion string
	PermissionMode string
	Signature      string
}
