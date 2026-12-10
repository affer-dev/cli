package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDoctorHelpFlags(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		var out, errOut bytes.Buffer
		c := New(IO{Stdout: &out, Stderr: &errOut}, []string{"doctor", flag})
		if code := c.Run(); code != ExitOK {
			t.Fatalf("afference doctor %s: code=%d want ExitOK (out=%q err=%q)", flag, code, out.String(), errOut.String())
		}
		if !strings.Contains(out.String(), "usage: afference doctor") {
			t.Fatalf("afference doctor %s: stdout=%q, want usage text", flag, out.String())
		}
		if errOut.Len() != 0 {
			t.Fatalf("afference doctor %s: unexpected stderr=%q", flag, errOut.String())
		}
	}
}

func TestDoctorNullProviderDoesNotPanic(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cfgPath := filepath.Join(tmp, "cfg.json")
	if err := os.WriteFile(cfgPath, []byte(`{"providers":{"nullprov":null}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(tmp)

	var out, errOut bytes.Buffer
	c := New(IO{Stdout: &out, Stderr: &errOut}, []string{
		"--data-dir", dataDir,
		"--config", cfgPath,
		"doctor", "--offline", "--json",
	})
	_ = c.Run()

	var checks []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(out.Bytes(), &checks); err != nil {
		t.Fatalf("doctor --json output invalid JSON: %v\nraw=%q", err, out.String())
	}
	if len(checks) == 0 {
		t.Fatalf("expected non-empty doctor JSON checks, got %+v", checks)
	}
}

func TestDoctorDataDirFlagRespectedWhenConfigFails(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "isolated-data")
	badCfg := filepath.Join(tmp, "bad.json")
	if err := os.WriteFile(badCfg, []byte(`{not valid json`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(tmp)

	var out, errOut bytes.Buffer
	c := New(IO{Stdout: &out, Stderr: &errOut}, []string{
		"--data-dir", dataDir,
		"--config", badCfg,
		"doctor", "--offline", "--json",
	})
	_ = c.Run()

	var checks []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(out.Bytes(), &checks); err != nil {
		t.Fatalf("doctor --json output invalid JSON: %v\nraw=%q", err, out.String())
	}
	found := false
	for _, chk := range checks {
		if chk.Name == "data-dir" {
			found = true
			if chk.Status != "PASS" || chk.Detail != dataDir {
				t.Fatalf("data-dir check = %+v, want PASS with detail %q", chk, dataDir)
			}
		}
	}
	if !found {
		t.Fatalf("missing data-dir check in %+v", checks)
	}
}
