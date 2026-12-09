package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMCPAndSubagentHugeOutputsCappedAndSpilled(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "tool-output")
	huge := strings.Repeat("line of structured output with unicode — café\n", 800)

	reg := NewRegistry()
	reg.Add(Def{
		Name:        "mcp__demo__dump",
		Description: "simulated huge MCP tool",
		Params:      objSchema(map[string]any{}),
	}, func(_ *Context, _ map[string]any) Result {
		return Result{Output: huge}
	})

	ctx := &Context{
		Root:      t.TempDir(),
		OutputDir: outDir,
		Task: func(_, _, _ string) (string, error) {
			return huge, nil
		},
	}

	// 1. Huge MCP tool output goes through ReplaySafeBytes cap + spill.
	mcpRes := reg.Run(ctx, "mcp__demo__dump", `{}`)
	if mcpRes.IsErr {
		t.Fatalf("mcp tool failed: %s", mcpRes.Output)
	}
	if len(mcpRes.Output) > ReplaySafeBytes {
		t.Fatalf("mcp output exceeded ReplaySafeBytes: %d > %d", len(mcpRes.Output), ReplaySafeBytes)
	}
	if !utf8.ValidString(mcpRes.Output) {
		t.Fatal("mcp capped output is not valid UTF-8")
	}
	if !strings.Contains(mcpRes.Output, "saved to ") {
		t.Fatalf("expected spill file pointer in mcp output:\n%s", mcpRes.Output)
	}

	// 2. Huge task subagent output goes through ReplaySafeBytes cap + spill.
	taskRes := reg.Run(ctx, "task", `{"prompt":"summarize everything"}`)
	if taskRes.IsErr {
		t.Fatalf("task tool failed: %s", taskRes.Output)
	}
	if len(taskRes.Output) > ReplaySafeBytes {
		t.Fatalf("task output exceeded ReplaySafeBytes: %d > %d", len(taskRes.Output), ReplaySafeBytes)
	}
	if !strings.Contains(taskRes.Output, "saved to ") {
		t.Fatalf("expected spill file pointer in task output:\n%s", taskRes.Output)
	}

	entries, err := os.ReadDir(outDir)
	if err != nil || len(entries) < 2 {
		t.Fatalf("expected >= 2 spill files in %s, got %d (err=%v)", outDir, len(entries), err)
	}
	for _, ent := range entries {
		p := filepath.Join(outDir, ent.Name())
		if !IsToolOutputFile(p) {
			t.Errorf("expected spill file %s to be registered in IsToolOutputFile", p)
		}
	}
}
