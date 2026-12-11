package ai

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func TestFetchCatalogNilContextDoesNotPanic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"demo-model-1"}]}`))
	}))
	defer srv.Close()

	got := FetchCatalog(nil, ProviderConfig{
		Name:    "openai",
		Type:    "openai-compatible",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	if len(got) == 0 {
		t.Fatalf("FetchCatalog(nil, ...) returned empty catalog")
	}
	if _, ok := got["openai/demo-model-1"]; !ok {
		t.Fatalf("FetchCatalog(nil, ...) missing openai/demo-model-1: %+v", got)
	}
}

func TestOpenAIChatNilContextDoesNotPanic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	prov, err := NewProvider(ProviderConfig{
		Name:    "openai",
		Type:    "openai-compatible",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	defer prov.Close()

	ch, err := prov.Chat(nil, ChatRequest{
		Model: "gpt-4o-mini",
		Messages: []schema.Message{{
			Role:  schema.RoleUser,
			Parts: []schema.Part{{Type: schema.PartText, Text: "hi"}},
		}},
	})
	if err != nil {
		t.Fatalf("Chat(nil, ...): %v", err)
	}
	var gotText strings.Builder
	var gotEnd bool
	for ev := range ch {
		if ev.Type == "text_delta" {
			gotText.WriteString(ev.Text)
		}
		if ev.Type == "end" {
			gotEnd = true
		}
		if ev.Type == "error" {
			t.Fatalf("unexpected stream error: %+v", ev)
		}
	}
	if !gotEnd || gotText.String() != "hello" {
		t.Fatalf("Chat(nil, ...) got text=%q end=%v, want hello/true", gotText.String(), gotEnd)
	}
}
