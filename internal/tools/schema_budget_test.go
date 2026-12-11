package tools

import (
	"encoding/json"
	"testing"
)

// TestToolSchemaOrderingAndSizeBudget enforces two invariants critical to
// Round-1 latency and prompt-cache prefix stability:
//  1. Default tool definitions serialize in deterministic sorted order across runs.
//  2. Total serialized JSON tool schema payload stays <= 10,000 bytes.
func TestToolSchemaOrderingAndSizeBudget(t *testing.T) {
	const maxSchemaBytes = 10_000

	r1 := NewRegistry()
	r2 := NewRegistry()
	d1 := r1.Defs()
	d2 := r2.Defs()

	if len(d1) == 0 || len(d1) != len(d2) {
		t.Fatalf("unexpected tool def counts: %d vs %d", len(d1), len(d2))
	}

	// Verify sorted deterministic order.
	for i := range d1 {
		if d1[i].Name != d2[i].Name {
			t.Fatalf("non-deterministic tool order at %d: %q vs %q", i, d1[i].Name, d2[i].Name)
		}
		if i > 0 && d1[i-1].Name >= d1[i].Name {
			t.Fatalf("tool defs not strictly sorted: %q before %q", d1[i-1].Name, d1[i].Name)
		}
	}

	// Measure OpenAI-compatible wire representation (matching internal/ai/openai.go).
	type wireFn struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	}
	type wireTool struct {
		Type     string `json:"type"`
		Function wireFn `json:"function"`
	}
	wire := make([]wireTool, len(d1))
	for i, d := range d1 {
		wire[i] = wireTool{
			Type: "function",
			Function: wireFn{
				Name:        d.Name,
				Description: d.Description,
				Parameters:  d.Params,
			},
		}
	}
	b1, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal wire tools: %v", err)
	}
	// Re-marshal second registry to verify byte-identical JSON.
	wire2 := make([]wireTool, len(d2))
	for i, d := range d2 {
		wire2[i] = wireTool{
			Type: "function",
			Function: wireFn{
				Name:        d.Name,
				Description: d.Description,
				Parameters:  d.Params,
			},
		}
	}
	b2, err := json.Marshal(wire2)
	if err != nil {
		t.Fatalf("marshal wire2 tools: %v", err)
	}
	if string(b1) != string(b2) {
		t.Fatalf("serialized tool schemas are not byte-identical across registries")
	}

	t.Logf("serialized %d default tools = %d bytes (budget <= %d)", len(d1), len(b1), maxSchemaBytes)
	if len(b1) > maxSchemaBytes {
		t.Fatalf("serialized tool schema size %d bytes exceeds budget %d bytes", len(b1), maxSchemaBytes)
	}
}
