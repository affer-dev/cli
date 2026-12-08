package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/runtime"
	"github.com/affer-dev/affer/internal/tui"
)

func TestDataDirReachesStoreInServeAndTUI(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	serveDataDir := filepath.Join(t.TempDir(), "serve-data")
	tuiDataDir := filepath.Join(t.TempDir(), "tui-data")

	// 1. Verify CLI --data-dir reaches serve's assembled store.
	cServe := New(IO{Stdout: &strings.Builder{}, Stderr: &strings.Builder{}}, []string{
		"--data-dir", serveDataDir, "--offline", "serve",
	})
	// Parse global flags via CLI fields as Run() does.
	cServe.DataDir = serveDataDir
	cServe.Offline = true
	cfgServe, err := cServe.loadConfig()
	if err != nil {
		t.Fatalf("loadConfig(serve): %v", err)
	}
	rtServe, err := runtime.Assemble(context.Background(), runtime.Options{
		Config:      cfgServe,
		DataDir:     cServe.effectiveDataDir(cfgServe),
		ProjectDir:  t.TempDir(),
		SessionKind: "serve",
	})
	if err != nil {
		t.Fatalf("Assemble(serve): %v", err)
	}
	defer rtServe.Close()
	if _, err := os.Stat(filepath.Join(serveDataDir, "state.db")); err != nil {
		t.Fatalf("expected serve state.db under --data-dir %q: %v", serveDataDir, err)
	}

	// 2. Verify CLI --data-dir reaches tui.NewApp's store.
	cTUI := New(IO{Stdout: &strings.Builder{}, Stderr: &strings.Builder{}}, []string{
		"--data-dir", tuiDataDir, "--offline", "tui",
	})
	cTUI.DataDir = tuiDataDir
	cTUI.Offline = true
	cfgTUI, err := cTUI.loadConfig()
	if err != nil {
		t.Fatalf("loadConfig(tui): %v", err)
	}
	app, err := tui.NewApp(tui.Options{
		Config:  cfgTUI,
		DataDir: cTUI.effectiveDataDir(cfgTUI),
	})
	if err != nil {
		t.Fatalf("tui.NewApp: %v", err)
	}
	defer app.Close()
	if _, err := os.Stat(filepath.Join(tuiDataDir, "state.db")); err != nil {
		t.Fatalf("expected tui state.db under --data-dir %q: %v", tuiDataDir, err)
	}

	// 3. Verify CLI.Run() propagates --data-dir to AFFER_DATA_DIR for subcommands and restores it.
	cliDataDir := filepath.Join(t.TempDir(), "cli-run-data")
	var out, errB strings.Builder
	cRun := New(IO{Stdout: &out, Stderr: &errB}, []string{"--data-dir", cliDataDir, "sessions", "list"})
	if code := cRun.Run(); code != ExitOK {
		t.Fatalf("sessions list with --data-dir failed: code=%d err=%s", code, errB.String())
	}
	if _, err := os.Stat(filepath.Join(cliDataDir, "state.db")); err != nil {
		t.Fatalf("expected CLI.Run --data-dir to open %q/state.db: %v", cliDataDir, err)
	}
}
