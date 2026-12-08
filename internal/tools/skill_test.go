package tools

import (
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/skills"
)

func TestSkillLoadsBuiltinGuidance(t *testing.T) {
	list := skills.Builtin()
	sk, ok := skills.Find(list, "frontend-design-skill")
	if !ok {
		t.Fatal("built-in design skill missing")
	}
	ctx := &Context{Root: t.TempDir(), Skills: func() []skills.Skill { return list }}
	reg := NewRegistry()
	listing := reg.Run(ctx, "skill", `{}`)
	if listing.IsErr || !strings.Contains(listing.Output, sk.Name) || !strings.Contains(listing.Output, sk.Description) {
		t.Fatalf("model cannot discover the design skill: %+v", listing)
	}
	result := reg.Run(ctx, "skill", `{"name":"frontend-design-skill"}`)
	if result.IsErr || !strings.HasSuffix(result.Output, sk.Body) {
		t.Fatalf("design guidance was not returned intact: %+v", result)
	}
}

func TestSkillHonorsExplicitOnlyOverride(t *testing.T) {
	// The project explicitly disables automatic invocation of a built-in.
	// Loading by name must not fall back to the lower-priority built-in.
	list := append(skills.Builtin(), skills.Skill{
		ID: "private", Name: "frontend-design-skill", Source: "project",
		Body: "Private guidance", DisableModelInvocation: true,
	})
	ctx := &Context{Root: t.TempDir(), Skills: func() []skills.Skill { return list }}
	reg := NewRegistry()
	listing := reg.Run(ctx, "skill", `{}`)
	if listing.IsErr || strings.Contains(listing.Output, "frontend-design-skill") {
		t.Fatalf("explicit-only override did not hide the built-in: %+v", listing)
	}
	result := reg.Run(ctx, "skill", `{"name":"frontend-design-skill"}`)
	if !result.IsErr || strings.Contains(result.Output, "Private guidance") {
		t.Fatalf("explicit-only override was invoked by the model: %+v", result)
	}
}

func TestSkillHidesExplicitOnlySkills(t *testing.T) {
	list := []skills.Skill{
		{ID: "private", Name: "private-guidance", Description: "Explicit only", Body: "Private body", DisableModelInvocation: true},
		{ID: "public", Name: "public-guidance", Description: "Automatic guidance", Body: "Public body"},
	}
	ctx := &Context{Root: t.TempDir(), Skills: func() []skills.Skill { return list }}
	reg := NewRegistry()
	listing := reg.Run(ctx, "skill", `{}`)
	if listing.IsErr || strings.Contains(listing.Output, "private") || !strings.Contains(listing.Output, "public-guidance") {
		t.Fatalf("model skill listing leaked explicit-only skills: %+v", listing)
	}
	result := reg.Run(ctx, "skill", `{"name":"private"}`)
	if !result.IsErr || strings.Contains(result.Output, "Private body") {
		t.Fatalf("model loaded an explicit-only skill by ID: %+v", result)
	}
	unknown := reg.Run(ctx, "skill", `{"name":"missing"}`)
	if !unknown.IsErr || strings.Contains(unknown.Output, "private") || !strings.Contains(unknown.Output, "public-guidance") {
		t.Fatalf("unknown-skill suggestions leaked explicit-only skills: %+v", unknown)
	}
}
