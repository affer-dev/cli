package local

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOfflineEndpointChecks(t *testing.T) {
	allowed := []string{
		"http://localhost:11434/v1",
		"http://127.0.0.1:8080/v1",
		"http://[::1]:8000/v1",
		"http://192.168.1.50:11434/v1",
		"http://ollama.local:11434/v1",
	}
	for _, u := range allowed {
		if err := CheckEndpointAllowed(u, true); err != nil {
			t.Errorf("CheckEndpointAllowed(%q, true) unexpected error: %v", u, err)
		}
	}

	blocked := []string{
		"https://api.openai.com/v1",
		"https://api.anthropic.com",
		"https://openrouter.ai/api/v1",
		"https://telemetry.affer.dev/v1/events",
		"",
		"not-a-url",
	}
	for _, u := range blocked {
		if err := CheckEndpointAllowed(u, true); err == nil {
			t.Errorf("CheckEndpointAllowed(%q, true) unexpectedly succeeded", u)
		}
		if err := CheckEndpointAllowed(u, false); err != nil {
			t.Errorf("CheckEndpointAllowed(%q, false) unexpected error: %v", u, err)
		}
	}
}

func TestProbeOllamaLlamaCppAndVLLM(t *testing.T) {
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{
						"name": "qwen2.5-coder:7b",
						"details": map[string]any{
							"family":             "qwen2",
							"parameter_size":     "7.6B",
							"quantization_level": "Q4_K_M",
						},
					},
				},
			})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"parameters":   "temperature 0.2\nnum_ctx 16384",
				"capabilities": []string{"completion", "tools", "thinking"},
				"details": map[string]any{
					"family":             "qwen2",
					"parameter_size":     "7.6B",
					"quantization_level": "Q4_K_M",
				},
				"model_info": map[string]any{"qwen2.context_length": 32768},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ollamaSrv.Close()

	llamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "devstral-small-24b.gguf"}},
			})
		case "/props":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_alias": "devstral-small-24b.gguf",
				"default_generation_settings": map[string]any{
					"n_ctx": 8192,
				},
				"modalities":         map[string]any{"vision": false},
				"chat_template_caps": map[string]any{"supports_tools": true},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer llamaSrv.Close()

	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "Qwen/Qwen3-Coder-30B-A3B-Instruct", "max_model_len": 65536},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer vllmSrv.Close()

	ctx := context.Background()
	olSt := ProbeServer(ctx, "ollama", "ollama", ollamaSrv.URL+"/v1")
	if !olSt.Reachable || len(olSt.Models) != 1 {
		t.Fatalf("ollama probe failed: %+v", olSt)
	}
	if olSt.Models[0].ContextWindow != 16384 || !olSt.Models[0].SupportsTools || !olSt.Models[0].SupportsThinking {
		t.Fatalf("unexpected ollama model metadata: %+v", olSt.Models[0])
	}

	llSt := ProbeServer(ctx, "llamacpp", "llamacpp", llamaSrv.URL+"/v1")
	if !llSt.Reachable || len(llSt.Models) != 1 || llSt.Models[0].ContextWindow != 8192 || !llSt.Models[0].SupportsTools {
		t.Fatalf("llama.cpp probe failed: %+v", llSt)
	}

	vlSt := ProbeServer(ctx, "vllm", "vllm", vllmSrv.URL+"/v1")
	if !vlSt.Reachable || len(vlSt.Models) != 1 || vlSt.Models[0].ContextWindow != 65536 {
		t.Fatalf("vllm probe failed: %+v", vlSt)
	}
}

func TestCapabilityProfilesAndBudgetAdaptation(t *testing.T) {
	profTiny := ResolveProfile("llamacpp", "phi-4-mini", &DiscoveredModel{
		ContextWindow: 8192,
		ToolsKnown:    true,
		SupportsTools: false,
	}, 1500)
	if profTiny.RecommendedMapBudget != 450 || profTiny.CompactThresholdRatio != 0.72 || profTiny.SupportsTools {
		t.Fatalf("unexpected tiny profile: %+v", profTiny)
	}
	hint := PromptHint(profTiny)
	if !strings.Contains(hint, "8192 tokens") || !strings.Contains(hint, "Native tool calling is disabled") {
		t.Fatalf("unexpected prompt hint: %q", hint)
	}

	profR1 := ResolveProfile("ollama", "deepseek-r1:14b", nil, 1500)
	if !profR1.SupportsThinking || profR1.SupportsTools || profR1.ContextWindow != 65536 {
		t.Fatalf("unexpected deepseek-r1 heuristic profile: %+v", profR1)
	}
	price := ToModelPrice(profR1)
	if price.PricingUnknown || !price.CanReason || price.ContextWindow != 65536 {
		t.Fatalf("unexpected ToModelPrice: %+v", price)
	}
}
