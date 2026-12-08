package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAndFindSkills(t *testing.T) {
	user := t.TempDir()
	proj := t.TempDir()

	// Nested SKILL.md under user dir
	if err := os.MkdirAll(filepath.Join(user, "review"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(user, "review", "SKILL.md"), []byte(`---
name: code-review
description: Deep PR review helper
disable-model-invocation: true
---
Check edge cases carefully.`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Project skill overriding user skill with same name, plus top-level .md skill
	if err := os.MkdirAll(filepath.Join(proj, "override"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "override", "SKILL.md"), []byte(`---
name: code-review
description: Project specific reviewer
---
Project review guide.`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "quick.md"), []byte("---\ndescription: Quick checklist\n---\nCheck tests."), 0o644); err != nil {
		t.Fatal(err)
	}

	// Hidden directories must be ignored
	if err := os.MkdirAll(filepath.Join(proj, ".hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".hidden", "SKILL.md"), []byte("hidden"), 0o644); err != nil {
		t.Fatal(err)
	}

	loaded := Load(user, proj)
	// 2 discovered (hidden dir excluded; the project code-review overrides the
	// user code-review and dedupe drops the shadowed copy) plus the compiled-in
	// frontend-design-skill.
	discovered := 0
	for _, sk := range loaded {
		if sk.Source != builtinSource {
			discovered++
		}
	}
	if discovered != 2 || len(loaded) != discovered+len(Builtin()) {
		t.Fatalf("expected 2 discovered skills plus %d built-in, got %d: %+v", len(Builtin()), len(loaded), loaded)
	}
	if _, ok := Find(loaded, "frontend-design-skill"); !ok {
		t.Fatal("expected the built-in frontend-design-skill to be installed")
	}

	sk, ok := Find(loaded, "code-review")
	if !ok {
		t.Fatal("expected to find code-review skill")
	}
	if sk.Source != "project" || !strings.Contains(sk.Body, "Project review guide.") {
		t.Fatalf("expected project skill to override user skill, got %+v", sk)
	}

	qk, ok := Find(loaded, "quick")
	if !ok || qk.Description != "Quick checklist" {
		t.Fatalf("expected top-level .md skill, got %+v ok=%v", qk, ok)
	}
}
