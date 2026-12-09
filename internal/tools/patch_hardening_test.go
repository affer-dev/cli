package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPatchPreservesExecutableModeOnUpdateAndMove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable mode bits are not preserved on Windows")
	}
	dir := t.TempDir()
	ctx := &Context{Root: dir, Shells: newShellTable()}

	script := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(script); err != nil {
		t.Fatal(err)
	} else {
		ctx.noteRead(script, info.ModTime().UnixNano())
	}

	// Update in place should preserve 0755.
	updatePatch := "*** Begin Patch\n*** Update File: run.sh\n@@\n #!/bin/sh\n-echo old\n+echo new\n*** End Patch\n"
	if _, err := ApplyPatch(ctx, updatePatch); err != nil {
		t.Fatalf("update patch failed: %v", err)
	}
	info, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("updated script mode = %o, want 0755", got)
	}

	// Update + Move to a new path should also preserve 0755.
	movePatch := "*** Begin Patch\n*** Update File: run.sh\n*** Move to: bin/run.sh\n@@\n #!/bin/sh\n-echo new\n+echo moved\n*** End Patch\n"
	if _, err := ApplyPatch(ctx, movePatch); err != nil {
		t.Fatalf("move patch failed: %v", err)
	}
	moved := filepath.Join(dir, "bin", "run.sh")
	info, err = os.Stat(moved)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("moved script mode = %o, want 0755", got)
	}
}

func TestPatchAmbiguousMatchReportsLineNumbers(t *testing.T) {
	dir := t.TempDir()
	ctx := &Context{Root: dir, Shells: newShellTable()}

	var lines []string
	for i := 1; i <= 7; i++ {
		lines = append(lines, "target_line()", "other()")
	}
	file := filepath.Join(dir, "dup.go")
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(file); err == nil {
		ctx.noteRead(file, info.ModTime().UnixNano())
	}

	patch := "*** Begin Patch\n*** Update File: dup.go\n@@\n-target_line()\n+replaced()\n*** End Patch\n"
	_, err := ApplyPatch(ctx, patch)
	if err == nil {
		t.Fatal("expected ambiguous match error")
	}
	msg := err.Error()
	for _, want := range []string{"hunk 1", "7 times", "lines 1, 3, 5, 7, 9, ...", "@@ <anchor>"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q missing %q", msg, want)
		}
	}
}

func TestPatchMismatchDiagnosticIncludesHunkAndNearestRegion(t *testing.T) {
	dir := t.TempDir()
	ctx := &Context{Root: dir, Shells: newShellTable()}

	content := strings.Join([]string{
		"package demo",
		"",
		"func alpha() int {",
		"	return 1",
		"}",
		"",
		"func computeTotal(items []int) int {",
		"	sum := 0",
		"	for _, v := range items {",
		"		sum += v",
		"	}",
		"	return sum",
		"}",
		"",
	}, "\n")
	file := filepath.Join(dir, "demo.go")
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(file); err == nil {
		ctx.noteRead(file, info.ModTime().UnixNano())
	}

	// Hunk 1 succeeds, hunk 2 fails with a close line mismatch.
	patch := "*** Begin Patch\n*** Update File: demo.go\n" +
		"@@\n func alpha() int {\n-\treturn 1\n+\treturn 2\n }\n" +
		"@@\n func computeTotal(items []int, tax int) int {\n-\tsum := 0\n+\tsum := tax\n*** End Patch\n"
	_, err := ApplyPatch(ctx, patch)
	if err == nil {
		t.Fatal("expected mismatch error")
	}
	msg := err.Error()
	for _, want := range []string{
		"hunk 2",
		"demo.go",
		"func computeTotal(items []int, tax int) int {",
		"nearest region",
		"7: func computeTotal(items []int) int {",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q missing %q", msg, want)
		}
	}
}

func TestParsePatchTextHeaderValidation(t *testing.T) {
	cases := []struct {
		name  string
		patch string
		want  string
	}{
		{
			name:  "empty update path",
			patch: "*** Begin Patch\n*** Update File:   \n@@\n-a\n+b\n*** End Patch\n",
			want:  "empty path in *** Update File:",
		},
		{
			name:  "empty add path",
			patch: "*** Begin Patch\n*** Add File:\n+hello\n*** End Patch\n",
			want:  "empty path in *** Add File:",
		},
		{
			name:  "empty delete path",
			patch: "*** Begin Patch\n*** Delete File: \n*** End Patch\n",
			want:  "empty path in *** Delete File:",
		},
		{
			name:  "empty move-to path",
			patch: "*** Begin Patch\n*** Update File: a.txt\n*** Move to:   \n@@\n-a\n+b\n*** End Patch\n",
			want:  "empty path in *** Move to:",
		},
		{
			name:  "move-to after add",
			patch: "*** Begin Patch\n*** Add File: a.txt\n*** Move to: b.txt\n+hi\n*** End Patch\n",
			want:  "move-to is only valid after *** Update File:",
		},
		{
			name:  "move-to after delete",
			patch: "*** Begin Patch\n*** Delete File: a.txt\n*** Move to: b.txt\n*** End Patch\n",
			want:  "move-to is only valid after *** Update File:",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParsePatchText(tc.patch)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}
