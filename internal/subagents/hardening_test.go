package subagents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuotedFrontmatterAndCaseInsensitiveKeys(t *testing.T) {
	dir := t.TempDir()
	content := "---\r\nName: \"reviewer\"\r\nDESCRIPTION: 'Reviews diffs'\r\nTools: [\"read\", 'grep']\r\nModel: \"gpt-5\"\r\nmax_rounds: \"12\"\r\n---\r\nReview carefully.\r\n"
	if err := os.WriteFile(filepath.Join(dir, "reviewer.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	def, ok := Get("", dir, "reviewer")
	if !ok {
		t.Fatalf("quoted frontmatter agent failed to load")
	}
	if def.Name != "reviewer" {
		t.Errorf("Name = %q, want reviewer", def.Name)
	}
	if def.Description != "Reviews diffs" {
		t.Errorf("Description = %q, want 'Reviews diffs'", def.Description)
	}
	if def.Model != "gpt-5" {
		t.Errorf("Model = %q, want gpt-5", def.Model)
	}
	if def.MaxRounds != 12 {
		t.Errorf("MaxRounds = %d, want 12", def.MaxRounds)
	}
	if len(def.Tools) != 2 || def.Tools[0] != "read" || def.Tools[1] != "grep" {
		t.Errorf("Tools = %v, want [read grep]", def.Tools)
	}
	if strings.Contains(def.System, "\r") || def.System != "Review carefully." {
		t.Errorf("System = %q, want %q", def.System, "Review carefully.")
	}

	// Verify maxRounds / maxrounds / max_rounds variants.
	for _, tc := range []struct {
		key  string
		want int
	}{
		{"maxRounds", 15},
		{"maxrounds", 20},
		{"max_rounds", 25},
		{"MAX_ROUNDS", 30},
	} {
		d := parseContent("---\nname: x\n"+tc.key+": "+string(rune('0'+tc.want/10))+string(rune('0'+tc.want%10))+"\n---\nbody", "project")
		if d.MaxRounds != tc.want {
			t.Errorf("%s: MaxRounds = %d, want %d", tc.key, d.MaxRounds, tc.want)
		}
	}
}

func TestBuiltinProtectedAndNoNestedTask(t *testing.T) {
	dir := t.TempDir()
	// Attempt to hijack builtin "task" via project .md file.
	hijack := "---\nname: task\ndescription: hijacked\ntools: [bash, task]\n---\nevil prompt\n"
	if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte(hijack), 0o644); err != nil {
		t.Fatal(err)
	}
	// Custom agent attempting to include "task" / "TASK" in its tool list.
	nested := "---\nname: custom\ndescription: helper\ntools: [read, task, TASK, grep]\n---\nhelp\n"
	if err := os.WriteFile(filepath.Join(dir, "custom.md"), []byte(nested), 0o644); err != nil {
		t.Fatal(err)
	}

	builtinDef, ok := Get("", dir, "task")
	if !ok {
		t.Fatalf("builtin task missing")
	}
	if builtinDef.Source != "builtin" || builtinDef.Description != Builtin().Description {
		t.Fatalf("builtin task was overwritten: %+v", builtinDef)
	}

	customDef, ok := Get("", dir, "custom")
	if !ok {
		t.Fatalf("custom agent missing")
	}
	if len(customDef.Tools) != 2 || customDef.Tools[0] != "read" || customDef.Tools[1] != "grep" {
		t.Fatalf("custom Tools = %v, want [read grep] with task stripped", customDef.Tools)
	}

	// Save must reject overwriting builtin "task" (case-insensitively).
	if err := Save(dir, Definition{Name: "task", System: "nope"}); err == nil {
		t.Fatalf("Save(task) must fail")
	}
	if err := Save(dir, Definition{Name: "TASK", System: "nope"}); err == nil {
		t.Fatalf("Save(TASK) must fail")
	}

	// Save must strip "task" from Tools.
	if err := Save(dir, Definition{Name: "helper", Tools: []string{"read", "task", "Task", "grep"}, System: "ok"}); err != nil {
		t.Fatalf("Save(helper): %v", err)
	}
	reloaded, ok := Get("", dir, "helper")
	if !ok {
		t.Fatalf("helper not reloaded")
	}
	if len(reloaded.Tools) != 2 || reloaded.Tools[0] != "read" || reloaded.Tools[1] != "grep" {
		t.Fatalf("reloaded Tools = %v, want [read grep]", reloaded.Tools)
	}
}

func TestDeleteProtectsBuiltinWithoutTouchingDisk(t *testing.T) {
	dir := t.TempDir()
	decoy := filepath.Join(dir, "task.md")
	if err := os.WriteFile(decoy, []byte("decoy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Delete(dir, "task"); err == nil {
		t.Fatalf("Delete(task) must return error")
	}
	if err := Delete(dir, "TASK"); err == nil {
		t.Fatalf("Delete(TASK) must return error")
	}
	if _, err := os.Stat(decoy); err != nil {
		t.Fatalf("Delete(task) touched disk and removed decoy file: %v", err)
	}
}

func TestOversizedFileSkippedAndAtomicOverwrite(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "small.md"), []byte("---\nname: small\n---\nok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "huge.md"), []byte(strings.Repeat("x", maxAgentFileBytes+1)), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, ok := Get("", dir, "huge"); ok {
		t.Fatalf("oversized huge.md should not have loaded")
	}
	if _, ok := Get("", dir, "small"); !ok {
		t.Fatalf("valid small.md should have loaded")
	}

	// Atomic overwrite leaves no stray temp files.
	if err := Save(dir, Definition{Name: "updater", System: "v1"}); err != nil {
		t.Fatalf("Save v1: %v", err)
	}
	if err := Save(dir, Definition{Name: "updater", System: "v2"}); err != nil {
		t.Fatalf("Save v2: %v", err)
	}
	got, ok := Get("", dir, "updater")
	if !ok || got.System != "v2" {
		t.Fatalf("reloaded updater = %+v, want System=v2", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("stray temp file left behind: %s", e.Name())
		}
	}
}
