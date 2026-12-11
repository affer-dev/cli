package harness

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestDefaultSpecAndParity(t *testing.T) {
	def := DefaultSpec()
	if def.Version == "" || !strings.HasPrefix(def.Version, "hrn_") {
		t.Fatalf("expected hrn_ version hash, got %q", def.Version)
	}
	if def.Base != DefaultBasePrompt {
		t.Fatalf("unexpected default base: %q", def.Base)
	}
	if def.PlanMode != DefaultPlanModePrompt {
		t.Fatalf("unexpected default plan mode: %q", def.PlanMode)
	}

	got := def.Compose(ComposeOptions{Model: "gemini/gemini-2.5-pro", IncludeDefault: true})
	if got != DefaultBasePrompt {
		t.Fatalf("expected exact default prompt parity, got %q", got)
	}

	gotPlan := def.Compose(ComposeOptions{Model: "openrouter/model", PlanMode: true, IncludeDefault: true})
	wantPlan := DefaultBasePrompt + "\n\n" + DefaultPlanModePrompt
	if gotPlan != wantPlan {
		t.Fatalf("expected exact plan prompt parity, got:\n%s", gotPlan)
	}

	// Deterministic across repeated DefaultSpec / empty Load calls.
	loaded := Load(filepath.Join(t.TempDir(), "missing-global"), filepath.Join(t.TempDir(), "missing-proj"))
	if loaded.Version != def.Version {
		t.Fatalf("expected empty layer version %q to match default %q", loaded.Version, def.Version)
	}
}

func TestLayerPrecedenceAndModelHints(t *testing.T) {
	globalDir := filepath.Join(t.TempDir(), "global-harness")
	projDir := filepath.Join(t.TempDir(), "proj-harness")
	if err := os.MkdirAll(filepath.Join(globalDir, "models"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, "models"), 0o755); err != nil {
		t.Fatal(err)
	}

	_ = os.WriteFile(filepath.Join(globalDir, "tools.md"), []byte("GLOBAL TOOLS"), 0o644)
	_ = os.WriteFile(filepath.Join(globalDir, "models", "gemini.md"), []byte("GLOBAL GEMINI HINT"), 0o644)
	_ = os.WriteFile(filepath.Join(globalDir, "models", "openrouter.md"), []byte("GLOBAL OPENROUTER HINT"), 0o644)

	// Project overrides base.md and models/gemini.md while inheriting tools.md and models/openrouter.md.
	_ = os.WriteFile(filepath.Join(projDir, "base.md"), []byte("PROJECT BASE"), 0o644)
	_ = os.WriteFile(filepath.Join(projDir, "models", "gemini.md"), []byte("PROJECT GEMINI HINT"), 0o644)

	spec := Load(globalDir, projDir)
	if spec.Version == DefaultSpec().Version {
		t.Fatalf("expected customized harness version to differ from default %q", spec.Version)
	}

	gemPrompt := spec.Compose(ComposeOptions{Model: "gemini/gemini-2.5-flash", IncludeDefault: true})
	if !strings.Contains(gemPrompt, "PROJECT BASE") || !strings.Contains(gemPrompt, "GLOBAL TOOLS") || !strings.Contains(gemPrompt, "PROJECT GEMINI HINT") {
		t.Fatalf("unexpected gemini composed prompt:\n%s", gemPrompt)
	}
	if strings.Contains(gemPrompt, "GLOBAL GEMINI HINT") || strings.Contains(gemPrompt, "OPENROUTER") {
		t.Fatalf("gemini prompt leaked overridden or foreign hints:\n%s", gemPrompt)
	}

	orPrompt := spec.Compose(ComposeOptions{Model: "openrouter/qwen/qwen3-coder:free", IncludeDefault: true})
	if !strings.Contains(orPrompt, "GLOBAL OPENROUTER HINT") || strings.Contains(orPrompt, "GEMINI") {
		t.Fatalf("unexpected openrouter prompt:\n%s", orPrompt)
	}

	// Empty project file cleanly suppresses inherited global tools.md.
	_ = os.WriteFile(filepath.Join(projDir, "tools.md"), []byte("<!-- suppressed -->\n"), 0o644)
	spec2 := Load(globalDir, projDir)
	if spec2.Version == spec.Version {
		t.Fatalf("expected suppressing tools.md to change version hash")
	}
	gem2 := spec2.Compose(ComposeOptions{Model: "gemini/gemini-2.5-flash", IncludeDefault: true})
	if strings.Contains(gem2, "GLOBAL TOOLS") {
		t.Fatalf("expected empty project tools.md to clear global tools, got:\n%s", gem2)
	}
}

func TestScaffoldPreservesDefaultVersionUntilEdited(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "harness")
	written, err := Scaffold(dir, false)
	if err != nil {
		t.Fatalf("Scaffold: %v", err)
	}
	if len(written) != 6 {
		t.Fatalf("expected 6 starter files, got %d (%v)", len(written), written)
	}

	spec := Load(dir, "")
	if spec.Version != DefaultSpec().Version {
		t.Fatalf("unmodified scaffold should preserve default version %q, got %q", DefaultSpec().Version, spec.Version)
	}

	// Running Scaffold without overwrite should not touch existing files.
	_ = os.WriteFile(filepath.Join(dir, "tools.md"), []byte("CUSTOM TOOLS"), 0o644)
	written2, err := Scaffold(dir, false)
	if err != nil {
		t.Fatalf("Scaffold no-overwrite: %v", err)
	}
	if len(written2) != 0 {
		t.Fatalf("expected 0 overwritten files, got %v", written2)
	}
	spec2 := Load(dir, "")
	if spec2.Version == DefaultSpec().Version {
		t.Fatalf("expected custom tools.md to change harness version")
	}
}

func TestDefaultBasePromptCompactTokenBudget(t *testing.T) {
	// Keep DefaultBasePrompt tight and high-signal (<= 1000 est tokens / <= 4000 chars).
	estTokens := len(DefaultBasePrompt) / 4
	if len(DefaultBasePrompt) > 4000 || estTokens > 1000 {
		t.Fatalf("DefaultBasePrompt bloated: %d chars (~%d est tokens), want <= 4000 chars (~1000 tokens)", len(DefaultBasePrompt), estTokens)
	}
	for _, want := range []string{
		"Core workflow:",
		"Tools & efficiency:",
		"Repository safety & specialized work:",
		"Communication:",
		"root cause",
		"parallel",
		"smallest correct change",
		"Verify",
		"Implemented:",
		"Verification:",
	} {
		if !strings.Contains(strings.ToLower(DefaultBasePrompt), strings.ToLower(want)) {
			t.Errorf("DefaultBasePrompt missing core guidance %q", want)
		}
	}
}

func TestLoadIgnoresOversizedHarnessFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "harness")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	oversized := strings.Repeat("A", maxHarnessFileBytes+1024)
	if err := os.WriteFile(filepath.Join(dir, "base.md"), []byte(oversized), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := Load(dir, "")
	if spec.Base != DefaultBasePrompt {
		t.Fatalf("expected oversized base.md to be ignored and fall back to DefaultBasePrompt")
	}
}

func TestScaffoldNoOverwriteConcurrentPreservesExisting(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "harness")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	custom := "CUSTOM BASE CONTENT\n"
	if err := os.WriteFile(filepath.Join(dir, "base.md"), []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Scaffold(dir, false); err != nil {
				t.Errorf("concurrent Scaffold failed: %v", err)
			}
		}()
	}
	wg.Wait()

	got, err := os.ReadFile(filepath.Join(dir, "base.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != custom {
		t.Fatalf("existing base.md was overwritten: got %q, want %q", string(got), custom)
	}
}

func TestReadHarnessFileSkipsOversizedAndDirectory(t *testing.T) {
	dir := t.TempDir()

	sub := filepath.Join(dir, "dir.md")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := readHarnessFile(sub); ok {
		t.Fatalf("expected directory to be skipped by readHarnessFile")
	}

	big := filepath.Join(dir, "big.md")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxHarnessFileBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	if _, ok := readHarnessFile(big); ok {
		t.Fatalf("expected oversized file to be skipped by readHarnessFile")
	}
}
