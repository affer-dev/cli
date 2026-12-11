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

func TestSkillBalancedQuoteStripping(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "preserves inner and trailing quotes in unquoted description",
			raw:  "---\ndescription: Use \"go test\"\n---\nBody",
			want: `Use "go test"`,
		},
		{
			name: "strips matched double quotes",
			raw:  "---\ndescription: \"Run unit tests\"\n---\nBody",
			want: "Run unit tests",
		},
		{
			name: "strips matched single quotes",
			raw:  "---\ndescription: 'Check lints'\n---\nBody",
			want: "Check lints",
		},
		{
			name: "does not strip mismatched quotes",
			raw:  "---\ndescription: \"mismatched'\n---\nBody",
			want: `"mismatched'`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sk := parseSkillContent("demo", tc.raw, "", "project")
			if sk.Description != tc.want {
				t.Fatalf("Description = %q, want %q", sk.Description, tc.want)
			}
		})
	}
}

func TestSkillOversizedFileSkipped(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "huge"), 0o755); err != nil {
		t.Fatal(err)
	}
	hugeBody := "---\nname: huge-skill\ndescription: Too large\n---\n" + strings.Repeat("a", maxSkillFileBytes+1024)
	if err := os.WriteFile(filepath.Join(dir, "huge", "SKILL.md"), []byte(hugeBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ok.md"), []byte("---\nname: ok-skill\ndescription: Small\n---\nHello"), 0o644); err != nil {
		t.Fatal(err)
	}

	loaded := Load("", dir)
	if _, ok := Find(loaded, "huge-skill"); ok {
		t.Fatal("oversized SKILL.md should have been skipped")
	}
	if _, ok := Find(loaded, "ok-skill"); !ok {
		t.Fatal("normal skill should still load when another file is oversized")
	}
}

func TestSkillFrontmatterDisableKeyVariantsAndLineEndings(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "kebab-case LF",
			raw:  "---\nname: s1\ndisable-model-invocation: true\n---\nBody 1",
		},
		{
			name: "camelCase CRLF",
			raw:  "---\r\nname: s2\r\ndisableModelInvocation: TRUE\r\n---\r\nBody 2\r\nLine 2",
		},
		{
			name: "snake_case CR-only",
			raw:  "---\rname: s3\rdisable_model_invocation: true\r---\rBody 3\rLine 2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sk := parseSkillContent("id", tc.raw, "", "project")
			if !sk.DisableModelInvocation {
				t.Fatalf("expected DisableModelInvocation=true for %s, got %+v", tc.name, sk)
			}
			if strings.Contains(sk.Body, "\r") {
				t.Fatalf("body still contains CR: %q", sk.Body)
			}
		})
	}
}

func TestSplitFrontmatterStripsUTF8BOM(t *testing.T) {
	raw := "\xef\xbb\xbf---\r\nname: bom-skill\r\ndescription: Saved on Windows\r\ndisable-model-invocation: true\r\n---\r\nFollow steps."
	sk := parseSkillContent("fallback-id", raw, "", "project")
	if sk.Name != "bom-skill" || sk.Description != "Saved on Windows" || !sk.DisableModelInvocation || sk.Body != "Follow steps." {
		t.Fatalf("BOM skill frontmatter parsed incorrectly: %+v", sk)
	}
}

func TestParseSkillFileSkipsOversizedAndDirectory(t *testing.T) {
	dir := t.TempDir()

	sub := filepath.Join(dir, "SKILL.md")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := parseSkillFile(dir, sub, "project"); ok {
		t.Fatalf("expected directory SKILL.md to be skipped")
	}

	big := filepath.Join(dir, "big.md")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxSkillFileBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	if _, ok := parseSkillFile(dir, big, "project"); ok {
		t.Fatalf("expected oversized skill file to be skipped")
	}
}
