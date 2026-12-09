package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyConfigValidationAndDecode(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	if err := os.WriteFile(good, []byte(`{"verify":{"command":"go test ./...","timeoutMs":45000}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(Options{ExtraPath: good})
	if err != nil {
		t.Fatalf("Load good verify config: %v", err)
	}
	if cfg.Verify.Command != "go test ./..." || cfg.Verify.TimeoutMs != 45000 {
		t.Fatalf("unexpected Verify config: %+v", cfg.Verify)
	}

	// Unknown property rejected (additionalProperties: false).
	badKey := filepath.Join(dir, "badkey.json")
	if err := os.WriteFile(badKey, []byte(`{"verify":{"command":"go test","extra":true}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Options{ExtraPath: badKey}); err == nil || !strings.Contains(err.Error(), "extra") {
		t.Fatalf("expected unknown key error for verify.extra, got %v", err)
	}

	// timeoutMs > MaxVerifyTimeoutMs rejected.
	badTimeout := filepath.Join(dir, "badtimeout.json")
	if err := os.WriteFile(badTimeout, []byte(`{"verify":{"command":"go test","timeoutMs":500000}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Options{ExtraPath: badTimeout}); err == nil || !strings.Contains(err.Error(), "timeoutMs") {
		t.Fatalf("expected timeoutMs cap error, got %v", err)
	}
}
