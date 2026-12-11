package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProviderSupportsImagesValidationAndDecode(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "affer.json")
	raw := `{
		"providers": {
			"coarena": {
				"type": "openai-compatible",
				"baseURL": "https://coarena.example/v1",
				"supportsImages": false,
				"models": ["deepseek-v4-1-flash-1017"]
			},
			"visionbox": {
				"type": "openai-compatible",
				"baseURL": "https://vision.example/v1",
				"supportsImages": true
			},
			"unset": {
				"type": "openai-compatible",
				"baseURL": "https://unset.example/v1"
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(Options{Dir: dir})
	if err != nil {
		t.Fatalf("Load valid supportsImages config: %v", err)
	}
	if p := cfg.Providers["coarena"]; p == nil || p.SupportsImages == nil || *p.SupportsImages {
		t.Fatalf("coarena SupportsImages = %v, want *false", p)
	}
	if p := cfg.Providers["visionbox"]; p == nil || p.SupportsImages == nil || !*p.SupportsImages {
		t.Fatalf("visionbox SupportsImages = %v, want *true", p)
	}
	if p := cfg.Providers["unset"]; p == nil || p.SupportsImages != nil {
		t.Fatalf("unset SupportsImages = %v, want nil", p)
	}

	// Non-boolean supportsImages must fail validation.
	badDir := t.TempDir()
	badRaw := `{"providers":{"bad":{"type":"openai-compatible","baseURL":"https://x.example/v1","supportsImages":"yes"}}}`
	if err := os.WriteFile(filepath.Join(badDir, "affer.json"), []byte(badRaw), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Options{Dir: badDir}); err == nil || !strings.Contains(err.Error(), "supportsImages") {
		t.Fatalf("expected validation error for non-boolean supportsImages, got %v", err)
	}
}
