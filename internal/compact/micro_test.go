package compact

import (
	"math"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func makeUserMsg(id, text string) schema.Message {
	return schema.Message{
		ID:    id,
		Role:  schema.RoleUser,
		Parts: []schema.Part{{ID: id + "-p", Type: schema.PartText, Text: text}},
	}
}

func makeToolCallMsg(id, callID, tool string, args map[string]any) schema.Message {
	return schema.Message{
		ID:   id,
		Role: schema.RoleAssistant,
		Parts: []schema.Part{{
			ID:     id + "-tc",
			Type:   schema.PartToolCall,
			CallID: callID,
			Tool:   tool,
			Args:   args,
		}},
	}
}

func makeToolResultMsg(id, callID, tool, output string, isErr bool) schema.Message {
	return schema.Message{
		ID:   id,
		Role: schema.RoleUser,
		Parts: []schema.Part{{
			ID:      id + "-tr",
			Type:    schema.PartToolResult,
			CallID:  callID,
			Tool:    tool,
			Output:  output,
			IsError: isErr,
		}},
	}
}

func TestMicroCompact_PreservesRecentTurnsAndImmutability(t *testing.T) {
	bigRead := strings.Repeat("func foo() {}\n", 150) // ~2100 bytes
	bigGrep := strings.Repeat("match line\n", 200)    // ~2200 bytes
	errOut := strings.Repeat("compile error: undefined x\n", 100)
	recentBig := strings.Repeat("recent output\n", 200)

	orig := []schema.Message{
		// Turn 1 (old): oversized read_file + error tool result
		makeUserMsg("u1", "inspect main.go"),
		{
			ID:   "a1",
			Role: schema.RoleAssistant,
			Parts: []schema.Part{
				{ID: "tc1", Type: schema.PartToolCall, CallID: "c1", Tool: "read_file", Args: map[string]any{"path": "main.go"}},
				{ID: "tc2", Type: schema.PartToolCall, CallID: "c2", Tool: "shell", Args: map[string]any{"command": "go test ./..."}},
			},
		},
		{
			ID:   "t1",
			Role: schema.RoleUser,
			Parts: []schema.Part{
				{ID: "tr1", Type: schema.PartToolResult, CallID: "c1", Tool: "read_file", Output: bigRead},
				{ID: "tr2", Type: schema.PartToolResult, CallID: "c2", Tool: "shell", Output: errOut, IsError: true},
			},
		},
		// Turn 2 (old): oversized grep + small superseded read of dup.go
		makeUserMsg("u2", "search and read dup.go"),
		{
			ID:   "a2",
			Role: schema.RoleAssistant,
			Parts: []schema.Part{
				{ID: "tc3", Type: schema.PartToolCall, CallID: "c3", Tool: "grep", Args: map[string]any{"pattern": "TODO"}},
				{ID: "tc4", Type: schema.PartToolCall, CallID: "c4", Tool: "read_file", Args: map[string]any{"path": "dup.go"}},
			},
		},
		{
			ID:   "t2",
			Role: schema.RoleUser,
			Parts: []schema.Part{
				{ID: "tr3", Type: schema.PartToolResult, CallID: "c3", Tool: "grep", Output: bigGrep},
				{ID: "tr4", Type: schema.PartToolResult, CallID: "c4", Tool: "read_file", Output: strings.Repeat("old dup content\n", 20)}, // 320 bytes < MinResultBytes, but superseded below
			},
		},
		// Turn 3 (recent #1 of 2): edits dup.go and has large shell output
		makeUserMsg("u3", "edit dup.go"),
		makeToolCallMsg("a3", "c5", "edit_file", map[string]any{"path": "dup.go"}),
		makeToolResultMsg("t3", "c5", "edit_file", recentBig, false),
		// Turn 4 (recent #2 of 2)
		makeUserMsg("u4", "verify"),
	}

	got, stats := MicroCompact(orig, MicroCompactOptions{KeepRecentTurns: 2, MinResultBytes: 1024})

	// Input must never be mutated.
	if orig[2].Parts[0].Output != bigRead {
		t.Fatalf("input message mutated in place")
	}
	if orig[5].Parts[0].Output != bigGrep {
		t.Fatalf("input grep message mutated in place")
	}

	// Verify CallID pairings preserved and error result untouched.
	if got[2].Parts[0].CallID != "c1" || got[2].Parts[1].CallID != "c2" {
		t.Fatalf("CallIDs altered: %+v", got[2].Parts)
	}
	if !strings.Contains(got[2].Parts[0].Output, "[compacted read_file output (main.go,") {
		t.Fatalf("expected compacted read_file stub, got %q", got[2].Parts[0].Output)
	}
	if got[2].Parts[1].Output != errOut || !got[2].Parts[1].IsError {
		t.Fatalf("error tool result must remain untouched")
	}

	// Verify oversized grep compacted AND superseded small read of dup.go compacted.
	if !strings.Contains(got[5].Parts[0].Output, "[compacted grep output (TODO,") {
		t.Fatalf("expected compacted grep stub, got %q", got[5].Parts[0].Output)
	}
	if !strings.Contains(got[5].Parts[1].Output, "[compacted read_file output (dup.go,") {
		t.Fatalf("expected superseded read_file stub for dup.go, got %q", got[5].Parts[1].Output)
	}

	// Recent turn 3 output must remain untouched verbatim.
	if got[8].Parts[0].Output != recentBig {
		t.Fatalf("recent turn output was compacted unexpectedly")
	}

	// Stats accuracy.
	if stats.CompactedParts != 3 {
		t.Fatalf("CompactedParts = %d, want 3", stats.CompactedParts)
	}
	if stats.BytesSaved <= 4000 || stats.EstimatedTokensSaved <= 1000 {
		t.Fatalf("unexpectedly small savings: %+v", stats)
	}
}

func TestTokenCalibrator(t *testing.T) {
	var cal TokenCalibrator

	// Default ratio is 4.0 before observations.
	if got := cal.CharsPerToken(); got != 4.0 {
		t.Fatalf("default CharsPerToken = %v, want 4.0", got)
	}
	if got := cal.EstimateTokens("12345678"); got != 2 {
		t.Fatalf("default EstimateTokens = %d, want 2", got)
	}

	// Tiny (<1000 chars) and non-positive token samples are ignored.
	cal.Observe(500, 100)
	cal.Observe(5000, 0)
	cal.Observe(5000, -10)
	if got := cal.CharsPerToken(); got != 4.0 {
		t.Fatalf("ignored samples altered CharsPerToken to %v", got)
	}

	// Converges smoothly on code-heavy ~2.8 chars/token samples.
	for i := 0; i < 10; i++ {
		cal.Observe(2800, 1000)
	}
	if got := cal.CharsPerToken(); math.Abs(got-2.8) > 0.05 {
		t.Fatalf("converged CharsPerToken = %v, want ~2.8", got)
	}
	if est := cal.EstimateChars(2800); est < 980 || est > 1020 {
		t.Fatalf("calibrated EstimateChars(2800) = %d, want ~1000", est)
	}

	// Clamps out-of-range ratios to [2.0, 6.0].
	var lowCal TokenCalibrator
	lowCal.Observe(2000, 5000) // raw ratio 0.4 -> clamped to 2.0
	if got := lowCal.CharsPerToken(); got != 2.0 {
		t.Fatalf("low clamp = %v, want 2.0", got)
	}

	var highCal TokenCalibrator
	highCal.Observe(20000, 1000) // raw ratio 20.0 -> clamped to 6.0
	if got := highCal.CharsPerToken(); got != 6.0 {
		t.Fatalf("high clamp = %v, want 6.0", got)
	}
}
