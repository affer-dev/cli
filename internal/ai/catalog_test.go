package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

func TestCatalogCurrentDefaultsAndVerifiedRates(t *testing.T) {
	for _, tc := range []struct {
		provider, model string
		input, output   float64
		context, tokens int
	}{
		{"anthropic", "claude-sonnet-5-5", 2, 10, 1000000, 32768},
		{"openai", "gpt-6.2-sol", 2, 10, 1050000, 32768},
		{"gemini", "gemini-4-hydrogen", 1.5, 7.5, 1048576, 65536},
		{"openrouter", "anthropic/claude-sonnet-5.5", 2, 10, 1000000, 32768},
	} {
		ref := tc.provider + "/" + tc.model
		if got := DefaultModelForProvider(tc.provider); got != ref {
			t.Errorf("%s default=%s, want %s", tc.provider, got, ref)
		}
		price := BuiltinCatalog(tc.provider)[ref]
		if price.Input != tc.input || price.Output != tc.output || price.ContextWindow != tc.context || price.DefaultMaxTokens != tc.tokens || !price.CanReason || !price.SupportsAttachments || price.PricingUnknown {
			t.Errorf("%s metadata=%+v", ref, price)
		}
	}
	for _, ref := range []string{"openai/gpt-4o", "openai/gpt-4.1", "openai/o3-mini", "anthropic/claude-haiku-4-5", "gemini/gemini-2.5-flash-lite", "openrouter/anthropic/claude-sonnet-4.5"} {
		if _, ok := AllBuiltinCatalog()[ref]; !ok {
			t.Errorf("older model ID removed: %s", ref)
		}
	}
	gemini := BuiltinCatalog("gemini")
	if gemini["gemini/gemini-2.5-pro"] != gemini["gemini/gemini-3.8-flash"] || gemini["gemini/gemini-2.5-flash"] != gemini["gemini/gemini-3.5-flash-lite"] {
		t.Fatal("deprecated Gemini aliases must bill as their documented replacements")
	}
}

func TestMergeCatalogPreservesMetadataAndExplicitPrices(t *testing.T) {
	ref := "openai/gpt-6.2-sol"
	base := BuiltinCatalog("openai")
	before := base[ref]
	merged := MergeCatalog(base, map[string]schema.ModelPrice{ref: {PricingUnknown: true}})
	if merged[ref] != before || base[ref] != before {
		t.Fatalf("partial model discovery damaged known metadata: %+v", merged[ref])
	}
	merged = MergeCatalog(base, map[string]schema.ModelPrice{ref: {Input: 3, Output: 12}})
	if got := merged[ref]; got.Input != 3 || got.Output != 12 || got.CacheIn != before.CacheIn || got.CacheOut != before.CacheOut || got.ContextWindow != before.ContextWindow || !got.CanReason || !got.SupportsAttachments {
		t.Fatalf("explicit rates or omitted metadata lost: %+v", got)
	}
	merged = MergeCatalog(base, map[string]schema.ModelPrice{ref: {}})
	if got := merged[ref]; got.PricingUnknown || got.Input != 0 || got.Output != 0 || got.CacheIn != 0 || got.CacheOut != 0 {
		t.Fatalf("explicit known free override lost: %+v", got)
	}
	merged = MergeCatalog(nil, map[string]schema.ModelPrice{"custom/future": {PricingUnknown: true}})
	if !merged["custom/future"].PricingUnknown {
		t.Fatal("unverified future model priced as free")
	}
}

func TestEffectiveCatalogMigratesLegacyPresetsAndPlaceholders(t *testing.T) {
	dir := t.TempDir()
	legacy := catalogFile{UpdatedAt: time.Now().Unix(), Prices: map[string]schema.ModelPrice{
		"anthropic/claude-sonnet-5-5": {Input: 3, Output: 15, ContextWindow: 200000, DefaultMaxTokens: 4096},
		"openai/gpt-6.2-sol":          {ContextWindow: 128000, DefaultMaxTokens: 4096},
		"custom/new":                  {ContextWindow: 64000},
		"custom/priced":               {Input: 9, Output: 18},
		"ollama/local":                {ContextWindow: 16384},
	}}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "model-catalog.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	got := EffectiveCatalog(dir)
	for _, ref := range []string{"anthropic/claude-sonnet-5-5", "openai/gpt-6.2-sol"} {
		if got[ref] != AllBuiltinCatalog()[ref] {
			t.Errorf("legacy cache downgraded %s: %+v", ref, got[ref])
		}
	}
	if !got["custom/new"].PricingUnknown || got["custom/new"].ContextWindow != 64000 || got["custom/priced"].Input != 9 || got["ollama/local"].PricingUnknown {
		t.Fatalf("custom discovery or price provenance lost: %+v", got)
	}
	if err := SaveCatalog(dir, map[string]schema.ModelPrice{"custom/free": {}, "openai/gpt-6.2-sol": {Input: 7, Output: 8}}); err != nil {
		t.Fatal(err)
	}
	got = EffectiveCatalog(dir)
	if got["custom/free"].PricingUnknown || got["openai/gpt-6.2-sol"].Input != 7 || !got["openai/gpt-6.2-sol"].CanReason {
		t.Fatal("versioned explicit overrides must survive metadata enrichment")
	}
}

func TestFetchCatalogEnrichesSparseModelsAndFlagsUnknowns(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key" || r.URL.Path != "/models" {
			t.Errorf("unexpected model request: %s %s", r.URL, r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-6.2-sol"},{"id":"gpt-4.1-2025-04-14"},{"id":"gpt-future"},{"id":"new-free:free"}]}`))
	}))
	defer server.Close()
	got := FetchCatalog(context.Background(), ProviderConfig{Name: "openai", Type: "openai-compatible", BaseURL: server.URL, APIKey: "key"})
	if got["openai/gpt-6.2-sol"] != BuiltinCatalog("openai")["openai/gpt-6.2-sol"] {
		t.Fatalf("sparse discovery erased known metadata: %+v", got)
	}
	if got["openai/gpt-4.1-2025-04-14"] != BuiltinCatalog("openai")["openai/gpt-4.1"] {
		t.Fatal("documented snapshot lost the model family's metadata")
	}
	unknown := got["openai/gpt-future"]
	if !unknown.PricingUnknown || unknown.ContextWindow != 0 || unknown.SupportsAttachments {
		t.Fatalf("unknown metadata was fabricated: %+v", unknown)
	}
	if !got["openai/new-free:free"].PricingUnknown {
		t.Fatal("a suffix cannot verify pricing outside the router's documented convention")
	}
}

func TestFetchCatalogAnthropicEndpointAndHeaders(t *testing.T) {
	for _, suffix := range []string{"", "/v1"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" || r.Header.Get("X-Api-Key") != "custom-key" || r.Header.Get("Anthropic-Version") == "" {
				t.Errorf("unexpected Anthropic catalog request: %s %+v", r.URL, r.Header)
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-5-5"}]}`))
		}))
		got := FetchCatalog(context.Background(), ProviderConfig{Name: "anthropic", Type: "anthropic", BaseURL: server.URL + suffix, APIKey: "key", Headers: map[string]string{"X-Api-Key": "custom-key"}})
		server.Close()
		if got["anthropic/claude-sonnet-5-5"] != BuiltinCatalog("anthropic")["anthropic/claude-sonnet-5-5"] {
			t.Fatalf("Anthropic catalog metadata missing: %+v", got)
		}
	}
}

func TestFetchCatalogProviderMetadata(t *testing.T) {
	for _, tc := range []struct{ name, typ, response string }{
		{"gemini", "gemini", `{"models":[{"name":"models/gemini-4-hydrogen","supportedGenerationMethods":["generateContent"],"inputTokenLimit":1048576,"outputTokenLimit":1048576},{"name":"models/new-model","thinking":true,"inputTokenLimit":50000,"outputTokenLimit":20000},{"name":"models/embedding","supportedGenerationMethods":["embedContent"]}]}`},
		{"openrouter", "openai-compatible", `{"data":[{"id":"openai/gpt-6.2-sol"},{"id":"custom/reasoner","context_length":64000,"pricing":{"prompt":"0.000003","completion":"0.000012","input_cache_read":"0.0000003","input_cache_write":"0.00000375"},"supported_parameters":["reasoning"],"architecture":{"input_modalities":["text","image"]}},{"id":"custom/invalid","pricing":{"prompt":"NaN","completion":"-1"}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(tc.response)) }))
			defer server.Close()
			got := FetchCatalog(context.Background(), ProviderConfig{Name: tc.name, Type: tc.typ, BaseURL: server.URL})
			if tc.name == "gemini" {
				if got["gemini/gemini-4-hydrogen"] != BuiltinCatalog("gemini")["gemini/gemini-4-hydrogen"] {
					t.Fatalf("known Gemini defaults damaged: %+v", got)
				}
				if model := got["gemini/new-model"]; !model.PricingUnknown || !model.CanReason || model.SupportsAttachments || model.ContextWindow != 50000 || model.DefaultMaxTokens != 20000 {
					t.Fatalf("unknown Gemini metadata mishandled: %+v", model)
				}
				if _, ok := got["gemini/embedding"]; ok {
					t.Fatal("non-chat model included")
				}
			} else {
				if got["openrouter/openai/gpt-6.2-sol"] != BuiltinCatalog("openrouter")["openrouter/openai/gpt-6.2-sol"] {
					t.Fatal("sparse router model damaged known rates")
				}
				price := got["openrouter/custom/reasoner"]
				if price.PricingUnknown || price.Input != 3 || price.Output != 12 || price.CacheOut != 0.3 || price.CacheIn != 3.75 || !price.CanReason || !price.SupportsAttachments {
					t.Fatalf("router metadata not parsed: %+v", price)
				}
				if !got["openrouter/custom/invalid"].PricingUnknown {
					t.Fatal("invalid rates accepted")
				}
			}
		})
	}
}

func TestSaveAndLoadCatalogOverwriteAndNoTempLeak(t *testing.T) {
	dir := t.TempDir()
	first := map[string]schema.ModelPrice{
		"openai/gpt-test-1": {Input: 1.0, Output: 2.0, ContextWindow: 128000},
	}
	if err := SaveCatalog(dir, first); err != nil {
		t.Fatalf("first SaveCatalog: %v", err)
	}
	second := map[string]schema.ModelPrice{
		"openai/gpt-test-2": {Input: 3.0, Output: 6.0, ContextWindow: 256000},
	}
	if err := SaveCatalog(dir, second); err != nil {
		t.Fatalf("second SaveCatalog: %v", err)
	}
	loaded := LoadCatalog(dir)
	if len(loaded) != 1 || loaded["openai/gpt-test-2"].Input != 3.0 {
		t.Fatalf("LoadCatalog after overwrite = %+v", loaded)
	}
	matches, err := filepath.Glob(filepath.Join(dir, "model-catalog-*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("leftover temp files: %v", matches)
	}
}

func TestLoadCatalogRejectsOversizedAndDirectory(t *testing.T) {
	dir := t.TempDir()
	catPath := filepath.Join(dir, "model-catalog.json")

	// Directory at catalog path returns nil cleanly.
	if err := os.Mkdir(catPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := LoadCatalog(dir); got != nil {
		t.Fatalf("LoadCatalog on directory = %+v, want nil", got)
	}
	if err := os.Remove(catPath); err != nil {
		t.Fatal(err)
	}

	// Oversized regular file (> maxCatalogBytes) returns nil cleanly.
	f, err := os.Create(catPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxCatalogBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := LoadCatalog(dir); got != nil {
		t.Fatalf("LoadCatalog on oversized file = %+v, want nil", got)
	}
}

func TestSaveCatalogCleansUpTempOnRenameFailure(t *testing.T) {
	dir := t.TempDir()
	// Make destination a directory so os.Rename fails.
	if err := os.Mkdir(filepath.Join(dir, "model-catalog.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := SaveCatalog(dir, map[string]schema.ModelPrice{
		"openai/gpt-test": {Input: 1.0, Output: 2.0},
	})
	if err == nil {
		t.Fatal("expected SaveCatalog to fail when destination is a directory")
	}
	matches, globErr := filepath.Glob(filepath.Join(dir, "model-catalog-*.tmp"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(matches) != 0 {
		t.Fatalf("SaveCatalog leaked temp files after rename failure: %v", matches)
	}
}

func TestFetchCatalogNormalizesMultipleTrailingSlashes(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"demo-model"}]}`))
	}))
	defer srv.Close()

	got := FetchCatalog(context.Background(), ProviderConfig{
		Name:    "custom",
		Type:    "openai-compatible",
		BaseURL: srv.URL + "///",
	})
	if gotPath != "/models" {
		t.Fatalf("request path = %q, want /models", gotPath)
	}
	if _, ok := got["custom/demo-model"]; !ok {
		t.Fatalf("FetchCatalog missing custom/demo-model: %+v", got)
	}
}

func TestFetchCatalogOutputTokenLimitsAndUserOverrides(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"data": [
				{"id":"m-max-out","context_length":128000,"max_output_tokens":32768},
				{"id":"m-max-comp","context_length":128000,"max_completion_tokens":16384},
				{"id":"m-top-prov","context_length":200000,"top_provider":{"max_completion_tokens":49152}},
				{"id":"m-overridden","context_length":128000,"max_output_tokens":32768}
			]
		}`))
	}))
	defer server.Close()

	got := FetchCatalog(context.Background(), ProviderConfig{
		Name:    "custom",
		Type:    "openai-compatible",
		BaseURL: server.URL,
		Models: map[string]schema.ModelPrice{
			"m-overridden": {DefaultMaxTokens: 12000},
		},
	})
	if got["custom/m-max-out"].DefaultMaxTokens != 32768 {
		t.Fatalf("m-max-out DefaultMaxTokens = %d, want 32768", got["custom/m-max-out"].DefaultMaxTokens)
	}
	if got["custom/m-max-comp"].DefaultMaxTokens != 16384 {
		t.Fatalf("m-max-comp DefaultMaxTokens = %d, want 16384", got["custom/m-max-comp"].DefaultMaxTokens)
	}
	if got["custom/m-top-prov"].DefaultMaxTokens != 49152 {
		t.Fatalf("m-top-prov DefaultMaxTokens = %d, want 49152", got["custom/m-top-prov"].DefaultMaxTokens)
	}
	if got["custom/m-overridden"].DefaultMaxTokens != 12000 {
		t.Fatalf("user override DefaultMaxTokens = %d, want 12000", got["custom/m-overridden"].DefaultMaxTokens)
	}
}
