package config

import (
	"reflect"
	"testing"
)

func TestDotpathExcludesJSONDashFields(t *testing.T) {
	type sample struct {
		Hidden  string `json:"-"`
		Visible string `json:"visible"`
	}
	v := reflect.ValueOf(sample{Hidden: "secret", Visible: "ok"})
	if _, ok := structFieldByJSONTag(v, "-"); ok {
		t.Fatal(`structFieldByJSONTag matched json:"-" field`)
	}
	if f, ok := structFieldByJSONTag(v, "visible"); !ok || f.String() != "ok" {
		t.Fatalf("structFieldByJSONTag(visible) = (%v, %v), want ok", f, ok)
	}

	cfg := &Config{}
	if got, ok := Get(cfg, "-"); ok || got != nil {
		t.Fatalf(`Get(cfg, "-") = (%v, %v), want (nil, false)`, got, ok)
	}
}

func TestDotpathNavigateStepNonStringMapKeyNoPanic(t *testing.T) {
	m := map[int]string{1: "one", 2: "two"}
	got := navigateStep(reflect.ValueOf(m), "1")
	if got.IsValid() {
		t.Fatalf("navigateStep on map[int]string returned valid value %v, want invalid", got)
	}
}

func TestDotpathValidNestedPaths(t *testing.T) {
	cfg := &Config{}
	cfg.Model = ModelRef{Provider: "anthropic", ID: "claude-sonnet-4-5"}
	cfg.Providers = map[string]*ProviderConfig{
		"foo": {BaseURL: "https://example.invalid"},
	}
	cfg.ContextPaths = []string{"AFFER.md", "docs/SPEC.md"}

	if got, ok := Get(cfg, "model.provider"); !ok || got != "anthropic" {
		t.Fatalf("Get(model.provider) = (%v, %v), want anthropic", got, ok)
	}
	if got, ok := Get(cfg, "providers.foo"); !ok {
		t.Fatalf("Get(providers.foo) = (%v, %v), want ok", got, ok)
	} else if pc, ok := got.(*ProviderConfig); !ok || pc.BaseURL != "https://example.invalid" {
		t.Fatalf("Get(providers.foo) = %#v, want ProviderConfig with BaseURL", got)
	}
	if got, ok := Get(cfg, "contextPaths.0"); !ok || got != "AFFER.md" {
		t.Fatalf("Get(contextPaths.0) = (%v, %v), want AFFER.md", got, ok)
	}
}
