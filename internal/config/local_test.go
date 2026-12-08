package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestOfflineConfigValidationAndEnvOverride(t *testing.T) {
	t.Run("offline true in affer.json forces telemetry off", func(t *testing.T) {
		home, dir := isolate(t)
		write(t, filepath.Join(home, "affer", "affer.json"), `{
  "offline": true,
  "telemetry": {
    "enabled": true,
    "mode": "remote",
    "endpoint": "https://example.com/events"
  }
}`)
		cfg, err := Load(Options{Dir: dir})
		if err != nil {
			t.Fatalf("Load offline config: %v", err)
		}
		if !cfg.Offline {
			t.Fatal("expected cfg.Offline == true")
		}
		if cfg.Telemetry.Enabled || cfg.Telemetry.Mode != "off" || cfg.Telemetry.Endpoint != "" {
			t.Fatalf("offline mode must disable telemetry completely: %+v", cfg.Telemetry)
		}
	})

	t.Run("AFFER_OFFLINE=1 overrides config and disables telemetry", func(t *testing.T) {
		home, dir := isolate(t)
		write(t, filepath.Join(home, "affer", "affer.json"), `{
  "telemetry": {
    "enabled": true,
    "mode": "remote",
    "endpoint": "https://example.com/events"
  }
}`)
		t.Setenv("AFFER_OFFLINE", "1")
		cfg, err := Load(Options{Dir: dir})
		if err != nil {
			t.Fatalf("Load with AFFER_OFFLINE: %v", err)
		}
		if !cfg.Offline {
			t.Fatal("expected cfg.Offline == true from AFFER_OFFLINE")
		}
		if cfg.Telemetry.Enabled || cfg.Telemetry.Mode != "off" || cfg.Telemetry.Endpoint != "" {
			t.Fatalf("AFFER_OFFLINE must disable telemetry completely: %+v", cfg.Telemetry)
		}
	})

	t.Run("rejects non-boolean offline key", func(t *testing.T) {
		home, dir := isolate(t)
		write(t, filepath.Join(home, "affer", "affer.json"), `{"offline": "yes"}`)
		if _, err := Load(Options{Dir: dir}); err == nil || !strings.Contains(err.Error(), "$.offline") {
			t.Fatalf("expected $.offline validation error, got %v", err)
		}
	})
}
