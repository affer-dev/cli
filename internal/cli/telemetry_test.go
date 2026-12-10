package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/telemetry"
)

func TestFormatTelemetryDoctorDetailNilConfig(t *testing.T) {
	status, detail := formatTelemetryDoctorDetail(nil, t.TempDir(), false)
	if status == "" || detail == "" {
		t.Fatalf("expected non-empty doctor detail for nil cfg, got status=%q detail=%q", status, detail)
	}
}

func TestCmdTelemetryHelpAndUnexpectedPositional(t *testing.T) {
	for _, flag := range []string{"--help", "-h", "help"} {
		t.Run(flag, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			c := &CLI{Stdout: &out, Stderr: &errBuf}
			code, _ := c.cmdTelemetry([]string{flag})
			if code != ExitOK {
				t.Fatalf("flag %q: exit=%d, want %d (stderr=%q)", flag, code, ExitOK, errBuf.String())
			}
			if !strings.Contains(out.String(), "usage: afference telemetry") {
				t.Fatalf("flag %q: expected usage on stdout, got %q", flag, out.String())
			}
		})
	}

	var out, errBuf bytes.Buffer
	c := &CLI{Stdout: &out, Stderr: &errBuf}
	code, _ := c.cmdTelemetry([]string{"status", "unexpected"})
	if code != ExitUsage {
		t.Fatalf("expected ExitUsage (%d), got %d", ExitUsage, code)
	}
	if !strings.Contains(errBuf.String(), `unexpected argument "unexpected"`) {
		t.Fatalf("expected unexpected argument error on stderr, got %q", errBuf.String())
	}
}

func TestCmdTelemetryEndpointValidationAndAtomicConfig(t *testing.T) {
	for _, bad := range []string{"not-a-url", "ftp://example.com/ingest", "https://"} {
		t.Run("invalid_"+bad, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			globalPath := paths.GlobalConfigPath()
			var out, errBuf bytes.Buffer
			c := &CLI{Stdout: &out, Stderr: &errBuf}
			code, _ := c.cmdTelemetry([]string{"enable", "--global", "--endpoint", bad})
			if code != ExitUsage {
				t.Fatalf("endpoint %q: exit=%d, want %d (stderr=%q)", bad, code, ExitUsage, errBuf.String())
			}
			if _, err := os.Stat(globalPath); !os.IsNotExist(err) {
				t.Fatalf("endpoint %q: expected config file not to be created, stat err=%v", bad, err)
			}
		})
	}

	// Valid enable --mode remote --endpoint https://example.com/ingest and disable update config atomically.
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("AFFER_TELEMETRY", "")
	t.Setenv("AFFER_TELEMETRY_ENDPOINT", "")
	cfgPath := filepath.Join(t.TempDir(), "affer.json")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	c := &CLI{Config: cfgPath, Stdout: &out, Stderr: &errBuf}
	code, _ := c.cmdTelemetry([]string{"enable", "--mode", "remote", "--endpoint", "https://example.com/ingest"})
	if code != ExitOK {
		t.Fatalf("enable failed: exit=%d stderr=%q", code, errBuf.String())
	}
	cfg, err := config.Load(config.Options{ExtraPath: cfgPath})
	if err != nil {
		t.Fatalf("load enabled config: %v", err)
	}
	if !cfg.Telemetry.Enabled || cfg.Telemetry.Mode != telemetry.ModeRemote || cfg.Telemetry.Endpoint != "https://example.com/ingest" {
		t.Fatalf("unexpected enabled telemetry config: %+v", cfg.Telemetry)
	}

	out.Reset()
	errBuf.Reset()
	code, _ = c.cmdTelemetry([]string{"disable"})
	if code != ExitOK {
		t.Fatalf("disable failed: exit=%d stderr=%q", code, errBuf.String())
	}
	cfg, err = config.Load(config.Options{ExtraPath: cfgPath})
	if err != nil {
		t.Fatalf("load disabled config: %v", err)
	}
	if cfg.Telemetry.Enabled || cfg.Telemetry.Mode != telemetry.ModeOff {
		t.Fatalf("unexpected disabled telemetry config: %+v", cfg.Telemetry)
	}
}

func TestWriteConfigKeysRollsBackAllKeysOnValidationError(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "affer.json")
	orig := "{\n  \"autoCompact\": true\n}\n"
	if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &CLI{Config: cfgPath}
	err := c.writeConfigKeys(cfgPath,
		configKeyUpdate{Key: "telemetry.enabled", Value: true},
		configKeyUpdate{Key: "autoCompact", Value: "not-a-bool"},
	)
	if err == nil {
		t.Fatal("expected validation error when second key has wrong type")
	}
	got, rerr := os.ReadFile(cfgPath)
	if rerr != nil {
		t.Fatalf("read config after rollback: %v", rerr)
	}
	if string(got) != orig {
		t.Fatalf("config was not rolled back cleanly:\ngot:\n%s\nwant:\n%s", string(got), orig)
	}

	// Also verify rollback deletes a newly created file when validation fails.
	newPath := filepath.Join(t.TempDir(), "new-affer.json")
	if err := c.writeConfigKeys(newPath,
		configKeyUpdate{Key: "telemetry.enabled", Value: true},
		configKeyUpdate{Key: "autoCompact", Value: "not-a-bool"},
	); err == nil {
		t.Fatal("expected validation error on new config file")
	}
	if _, statErr := os.Stat(newPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected newly created invalid config to be removed on rollback, stat err=%v", statErr)
	}
}
