package skills

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuiltinSkillAvailableWithoutDirectories(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	sk, ok := Find(Load(missing, missing), "frontend-design-skill")
	if !ok || !IsBuiltin(sk) || sk.DisableModelInvocation || sk.Description == "" || sk.Body == "" {
		t.Fatalf("expected a loadable built-in frontend design skill, got %+v", sk)
	}
}

func TestBuiltinSkillOverridePrecedence(t *testing.T) {
	user, project := t.TempDir(), t.TempDir()
	write := func(dir, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "frontend-design-skill.md"), []byte("---\nname: frontend-design-skill\n---\n"+body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(user, "User design guidance.")
	userSkill, ok := Find(Load(user, project), "frontend-design-skill")
	if !ok || userSkill.Source != "user" || userSkill.Body != "User design guidance." {
		t.Fatalf("user skill did not override the built-in: %+v", userSkill)
	}
	write(project, "Project design guidance.")
	loaded := Load(user, project)
	projectSkill, ok := Find(loaded, "FRONTEND-DESIGN-SKILL")
	if !ok || projectSkill.Source != "project" || projectSkill.Body != "Project design guidance." {
		t.Fatalf("project skill did not override other sources: %+v", projectSkill)
	}
	count := 0
	for _, sk := range loaded {
		if sk.Name == "frontend-design-skill" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected one effective design skill, got %d", count)
	}
}
