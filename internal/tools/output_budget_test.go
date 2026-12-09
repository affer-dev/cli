package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestReplaySafeWithLimitSmallAndLargeSuffix(t *testing.T) {
	c := &Context{OutputDir: t.TempDir()}
	body := strings.Repeat("alpha beta gamma\n", 100)
	suffix := "\n[exit: 1 — café status details that exceed the small limit]"

	for _, limit := range []int{10, len(suffix), len(suffix) + 1, 200} {
		out := c.replaySafeWithLimit("bash", body, suffix, limit)
		if len(out) > limit {
			t.Fatalf("limit=%d: output len %d exceeded limit", limit, len(out))
		}
		if !utf8.ValidString(out) {
			t.Fatalf("limit=%d: output is not valid UTF-8", limit)
		}
	}

	// Newline-prefixed suffix produces the same saved full output as concatenating before spillText.
	outDir := t.TempDir()
	c2 := &Context{OutputDir: outDir}
	longLine := strings.Repeat("x", maxLineChars+50)
	nlSuffix := "\n[exit: 0]"
	got := c2.replaySafeWithLimit("bash", longLine, nlSuffix, 500)
	if len(got) > 500 || !strings.HasSuffix(got, nlSuffix) {
		t.Fatalf("unexpected capped output: len=%d out=%q", len(got), got)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 spilled file, got %d err=%v", len(entries), err)
	}
	saved, err := os.ReadFile(filepath.Join(outDir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	wantFull, _ := spillText(longLine + nlSuffix)
	if string(saved) != wantFull {
		t.Fatalf("saved spill content diverged from spillText(body+suffix)")
	}
}

func TestExcerptShrinksWhenMarkerExceedsTail(t *testing.T) {
	full := strings.Repeat("0123456789\n", 40)
	// First call inside excerpt estimates budget with a tiny marker;
	// subsequent calls return a much larger marker so len(out)-limit > len(tail).
	calls := 0
	out := excerpt(full, 120, 0.7, func(first, last, bytes int) string {
		calls++
		if calls == 1 {
			return "[...]"
		}
		return "[" + strings.Repeat("M", 95) + "]"
	})
	if len(out) > 120 {
		t.Fatalf("excerpt exceeded limit: %d > 120", len(out))
	}
	if !utf8.ValidString(out) {
		t.Fatal("excerpt output is not valid UTF-8")
	}
}

func TestPruneToolOutputUnregistersDeletedFiles(t *testing.T) {
	dir := t.TempDir()
	oldFile := filepath.Join(dir, "bash-20200101-000000-abcdef.txt")
	if err := os.WriteFile(oldFile, []byte("stale output"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleTime := time.Now().Add(-spillMaxAge - time.Hour)
	if err := os.Chtimes(oldFile, staleTime, staleTime); err != nil {
		t.Fatal(err)
	}
	registerSpill(oldFile)
	if !IsToolOutputFile(oldFile) {
		t.Fatal("expected oldFile to be registered before prune")
	}

	pruneToolOutput(dir, "", true)

	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected oldFile to be removed, stat err=%v", err)
	}
	if IsToolOutputFile(oldFile) {
		t.Fatal("expected pruned spill file to be removed from IsToolOutputFile")
	}
}

func TestClosestContextASCIIAndUTF8(t *testing.T) {
	asciiText := strings.Join([]string{
		"package demo",
		"",
		"func computeTotalPrice(items []int) int {",
		"\treturn 0",
		"}",
	}, "\n")
	gotASCII := closestContext(asciiText, "func computeTotalPrise(items []int) int {")
	if !strings.Contains(gotASCII, "Closest context near line 3") {
		t.Fatalf("expected ASCII closest match near line 3, got:\n%s", gotASCII)
	}

	utf8Text := strings.Join([]string{
		"// 注释第一行",
		"const greeting = \"こんにちは世界\"",
		"const caféMenu = \"espresso résumé naïve\"",
		"const footer = \"end\"",
	}, "\n")
	gotUTF8 := closestContext(utf8Text, "const caféMneu = \"espresso résumé naïve\"")
	if !strings.Contains(gotUTF8, "Closest context near line 3") {
		t.Fatalf("expected UTF-8 closest match near line 3, got:\n%s", gotUTF8)
	}
}

func BenchmarkClosestContext(b *testing.B) {
	var sb strings.Builder
	for i := 0; i < 2000; i++ {
		if i == 1337 {
			sb.WriteString("func reconcileWorkspaceInventory(ctx context.Context, root string) error {\n")
		} else {
			fmt.Fprintf(&sb, "func handlerFunction_%04d(arg int) string { return \"value-%04d\" }\n", i, i)
		}
	}
	text := sb.String()
	needle := "func reconcileWorkspaseInventory(ctx context.Context, root string) error {"

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := closestContext(text, needle); !strings.Contains(got, "line 1338") {
			b.Fatalf("unexpected closestContext result: %s", got)
		}
	}
}
