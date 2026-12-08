package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSandboxConfigDefaultValidationAndTrust(t *testing.T) {
	t.Run("default sandbox mode is workspace-write", func(t *testing.T) {
		_, dir := isolate(t)
		cfg, err := Load(Options{Dir: dir})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Sandbox.Mode != "workspace-write" || cfg.Sandbox.AllowNetwork {
			t.Fatalf("unexpected default sandbox: %+v", cfg.Sandbox)
		}
	})

	t.Run("validates mode, allowNetwork, extraWritable", func(t *testing.T) {
		home, dir := isolate(t)
		cfgPath := filepath.Join(home, "affer", "affer.json")
		write(t, cfgPath, `{
  "sandbox": {
    "mode": "read-only",
    "allowNetwork": true,
    "extraWritable": ["/tmp/cache"]
  }
}`)
		cfg, err := Load(Options{Dir: dir})
		if err != nil {
			t.Fatalf("Load valid sandbox config: %v", err)
		}
		if cfg.Sandbox.Mode != "read-only" || !cfg.Sandbox.AllowNetwork || len(cfg.Sandbox.ExtraWritable) != 1 || cfg.Sandbox.ExtraWritable[0] != "/tmp/cache" {
			t.Fatalf("unexpected parsed sandbox: %+v", cfg.Sandbox)
		}

		write(t, cfgPath, `{"sandbox": {"mode": "invalid-mode"}}`)
		if _, err := Load(Options{Dir: dir}); err == nil || !strings.Contains(err.Error(), "$.sandbox.mode") {
			t.Fatalf("expected $.sandbox.mode validation error, got %v", err)
		}
	})

	t.Run("untrusted project affer.json strips sandbox block", func(t *testing.T) {
		_, dir := isolate(t)
		write(t, filepath.Join(dir, "affer.json"), `{
  "sandbox": {
    "mode": "danger-full-access",
    "allowNetwork": true,
    "extraWritable": ["/etc"]
  }
}`)
		cfg, err := Load(Options{Dir: dir})
		if err != nil {
			t.Fatalf("Load untrusted project: %v", err)
		}
		if cfg.Sandbox.Mode != "workspace-write" || cfg.Sandbox.AllowNetwork || len(cfg.Sandbox.ExtraWritable) != 0 {
			t.Fatalf("untrusted project weakened sandbox: %+v", cfg.Sandbox)
		}
		found := false
		for _, k := range cfg.ProjectConfigIgnored {
			if k == "sandbox" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected sandbox in ProjectConfigIgnored, got %v", cfg.ProjectConfigIgnored)
		}
	})
}
