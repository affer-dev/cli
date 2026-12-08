// Package local implements first-class local inference runtime probing
// (Ollama, llama.cpp, vLLM), capability profiles, and strict offline/zero-telemetry
// enforcement for truly local-first workflows.
package local

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/affer-dev/affer/internal/paths"
)

// Default local inference OpenAI-compatible base URLs.
const (
	DefaultOllamaBaseURL   = "http://localhost:11434/v1"
	DefaultLlamaCppBaseURL = "http://localhost:8080/v1"
	DefaultVLLMBaseURL     = "http://localhost:8000/v1"
)

// IsCloudPreset reports whether name identifies one of the built-in remote cloud
// API presets (which may still be pointed at a local proxy in tests/dev, so they
// should keep their configured wire protocol rather than local runtime probing).
func IsCloudPreset(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "anthropic", "openai", "gemini", "groq", "deepseek", "openrouter":
		return true
	}
	return false
}

// IsLocalProvider reports whether provider name or baseURL represents a local or
// private-LAN inference runtime eligible for runtime capability probing.
func IsLocalProvider(name, baseURL string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	switch low {
	case "ollama", "llamacpp", "llama.cpp", "vllm", "local":
		return strings.TrimSpace(baseURL) == "" || CheckEndpointAllowed(baseURL, true) == nil
	}
	if IsCloudPreset(low) {
		return false
	}
	return strings.TrimSpace(baseURL) != "" && CheckEndpointAllowed(baseURL, true) == nil
}

// CheckEndpointAllowed enforces offline-mode egress rules. When offline is true,
// only localhost, loopback, or private/LAN addresses (paths.IsLocalHost) pass.
func CheckEndpointAllowed(rawURL string, offline bool) error {
	if !offline {
		return nil
	}
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return fmt.Errorf("offline mode: empty endpoint URL blocked")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("offline mode: invalid endpoint URL %q", rawURL)
	}
	if !paths.IsLocalHost(u.Hostname()) {
		return fmt.Errorf("offline mode blocks remote host %q (only localhost/LAN inference endpoints allowed)", u.Hostname())
	}
	return nil
}

// EndpointRoot strips OpenAI-compatible /v1 or /v1beta suffixes so runtime
// metadata endpoints (/api/show, /api/tags, /props) target the server root.
func EndpointRoot(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	for _, suf := range []string{"/v1beta", "/v1"} {
		if strings.HasSuffix(u, suf) {
			u = strings.TrimSuffix(u, suf)
			break
		}
	}
	return strings.TrimRight(u, "/")
}

// NormalizeBaseURL returns the canonical OpenAI-compatible /v1 base URL for kind.
func NormalizeBaseURL(kind, raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		switch strings.ToLower(strings.TrimSpace(kind)) {
		case "llamacpp", "llama.cpp":
			return DefaultLlamaCppBaseURL
		case "vllm":
			return DefaultVLLMBaseURL
		default:
			return DefaultOllamaBaseURL
		}
	}
	if strings.HasSuffix(trimmed, "/v1") {
		return trimmed
	}
	if u, err := url.Parse(trimmed); err == nil && (u.Path == "" || u.Path == "/") {
		return trimmed + "/v1"
	}
	return trimmed
}
