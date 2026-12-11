package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func auditRun(t *testing.T, ctx *Context, name string, args map[string]any) Result {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return run(t, ctx, name, string(raw))
}

func TestReadPaginatesWholeLargeFile(t *testing.T) {
	ctx, dir := newTestCtx(t)
	var content strings.Builder
	for i := 1; i <= 3000; i++ {
		fmt.Fprintf(&content, "line-%04d %s\n", i, strings.Repeat("界", 40))
	}
	if err := os.WriteFile(filepath.Join(dir, "large.txt"), []byte(content.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	nextPattern := regexp.MustCompile(`Continue with read offset=(\d+)`)
	offset := 1
	seen := 0
	for page := 0; page < 100; page++ {
		res := auditRun(t, ctx, "read", map[string]any{"path": "large.txt", "offset": offset})
		if res.IsErr || len(res.Output) > 12000 || !utf8.ValidString(res.Output) {
			t.Fatalf("invalid page at offset %d: err=%v, bytes=%d", offset, res.IsErr, len(res.Output))
		}
		for _, line := range strings.Split(res.Output, "\n") {
			number, _, ok := strings.Cut(line, "\t")
			if !ok {
				continue
			}
			n, err := strconv.Atoi(strings.TrimSpace(number))
			if err != nil || n != seen+1 {
				t.Fatalf("missing or duplicate line after %d: %q", seen, line)
			}
			seen++
		}
		match := nextPattern.FindStringSubmatch(res.Output)
		if match == nil {
			break
		}
		next, _ := strconv.Atoi(match[1])
		if next <= offset || next != seen+1 {
			t.Fatalf("invalid continuation: %d -> %d, seen=%d", offset, next, seen)
		}
		offset = next
	}
	if seen != 3001 { // includes the final empty line, matching read's existing line convention
		t.Fatalf("read %d lines, want 3001", seen)
	}
	res := auditRun(t, ctx, "read", map[string]any{"path": "large.txt", "offset": 2900, "limit": 1})
	if res.IsErr || !strings.Contains(res.Output, "line-2900") {
		t.Fatalf("content past the old 250 KiB cap is inaccessible: %q", res.Output)
	}
	eof := auditRun(t, ctx, "read", map[string]any{"path": "large.txt", "offset": 4000})
	if !strings.Contains(eof.Output, "(3001 lines)") {
		t.Fatalf("incorrect EOF metadata: %q", eof.Output)
	}
}

func TestEditMixedLineEndingsAndAmbiguity(t *testing.T) {
	for _, old := range []string{"alpha\nbeta", "alpha\r\nbeta"} {
		t.Run(fmt.Sprintf("%q", old), func(t *testing.T) {
			ctx, dir := newTestCtx(t)
			path := filepath.Join(dir, "mixed.txt")
			original := "head\r\nalpha\nbeta\r\ntail\n"
			if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
				t.Fatal(err)
			}
			run(t, ctx, "read", `{"path":"mixed.txt"}`)
			res := auditRun(t, ctx, "edit", map[string]any{
				"path": "mixed.txt", "oldText": old, "newText": "one\ntwo",
			})
			if res.IsErr {
				t.Fatal(res.Output)
			}
			data, _ := os.ReadFile(path)
			if want := "head\r\none\ntwo\r\ntail\n"; string(data) != want {
				t.Fatalf("outside bytes or local endings changed: got %q, want %q", data, want)
			}
		})
	}
	ctx, dir := newTestCtx(t)
	path := filepath.Join(dir, "duplicates.txt")
	original := "a\r\nb\r\n---\na\nb\n"
	_ = os.WriteFile(path, []byte(original), 0o644)
	run(t, ctx, "read", `{"path":"duplicates.txt"}`)
	args := map[string]any{"path": "duplicates.txt", "oldText": "a\nb", "newText": "x\ny"}
	if res := auditRun(t, ctx, "edit", args); !res.IsErr || !strings.Contains(res.Output, "2 times") {
		t.Fatalf("newline variants must remain ambiguous: %+v", res)
	}
	data, _ := os.ReadFile(path)
	if string(data) != original {
		t.Fatal("ambiguous edit wrote to disk")
	}
	args["replaceAll"] = true
	if res := auditRun(t, ctx, "edit", args); res.IsErr {
		t.Fatal(res.Output)
	}
	data, _ = os.ReadFile(path)
	if string(data) != "x\r\ny\r\n---\nx\ny\n" {
		t.Fatalf("replaceAll lost per-match endings: %q", data)
	}
}

func TestPatchMixedLineEndings(t *testing.T) {
	ctx, dir := newTestCtx(t)
	path := filepath.Join(dir, "mixed.txt")
	_ = os.WriteFile(path, []byte("head\r\nalpha\nbeta\r\ntail\n"), 0o644)
	markFileRead(t, ctx, path)
	_, err := ApplyPatch(ctx, "*** Begin Patch\n*** Update File: mixed.txt\n@@\n-alpha\n-beta\n+one\n+two\n*** End Patch")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "head\r\none\ntwo\r\ntail\n" {
		t.Fatalf("mixed patch changed unrelated endings: %q", data)
	}
}

func TestGrepCountsBeyondDisplayLimit(t *testing.T) {
	ctx, dir := newTestCtx(t)
	ctx.OutputDir = t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte(strings.Repeat("hit\n", 250)), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "b.txt"), []byte(strings.Repeat("hit\n", 75)), 0o644)
	count := run(t, ctx, "grep", `{"pattern":"hit","output_mode":"count","head_limit":1}`)
	if count.IsErr || count.Output != "325 matches" {
		t.Fatalf("count must scan beyond the head limit and across files: %+v", count)
	}
	content := run(t, ctx, "grep", `{"pattern":"hit"}`)
	contentText := content.Output
	if strings.Contains(contentText, "saved to ") {
		entries, err := os.ReadDir(ctx.OutputDir)
		if err != nil || len(entries) != 1 {
			t.Fatalf("expected one recoverable grep result, entries=%d err=%v", len(entries), err)
		}
		full, err := os.ReadFile(filepath.Join(ctx.OutputDir, entries[0].Name()))
		if err != nil {
			t.Fatal(err)
		}
		contentText = string(full)
	}
	if content.IsErr || len(content.Output) > ReplaySafeBytes || strings.Count(contentText, ":hit\n") != 200 ||
		!strings.Contains(contentText, "first 200 of 325 matching lines") || !strings.Contains(content.Output, "325 matching lines") {
		t.Fatalf("incorrect content truncation: %+v", content)
	}
	files := run(t, ctx, "grep", `{"pattern":"hit","output_mode":"files","head_limit":1}`)
	if files.IsErr || !strings.Contains(files.Output, "first 1 of 2 matching files") {
		t.Fatalf("incorrect files truncation: %+v", files)
	}
	exact := run(t, ctx, "grep", `{"pattern":"hit","path":"b.txt","head_limit":75}`)
	if exact.IsErr || strings.Contains(exact.Output, "showing first") {
		t.Fatalf("exactly-full output must not claim truncation: %+v", exact)
	}
}

func TestGrepByteLimitKeepsAPrefixAndStillCounts(t *testing.T) {
	_, dir := newTestCtx(t)
	path := filepath.Join(dir, "budget.txt")
	_ = os.WriteFile(path, []byte("hit"+strings.Repeat("x", 300)+"\nhit\n"), 0o644)
	var out strings.Builder
	out.WriteString(strings.Repeat("x", maxReadBytes-20))
	before := out.Len()
	count, lines := 0, 0
	full := false
	scanFile(path, regexp.MustCompile("hit"), "content", &out, &count, &lines, 200, "x", map[string]bool{}, &full)
	if count != 2 || lines != 0 || out.Len() != before || !full {
		t.Fatalf("byte-limited content must not skip ahead to later short lines: count=%d, shown=%d, bytes=%d", count, lines, out.Len())
	}
}

func TestSearchHonorsGitIgnoreRules(t *testing.T) {
	ctx, dir := newTestCtx(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	cmd := exec.Command("git", "init", "--quiet", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	fixtures := map[string]string{
		".gitignore":  "*.log\ncache/\n!keep.log\n",
		"visible.txt": "needle", "ignored.log": "needle", "keep.log": "needle",
		"tracked.log": "needle", "cache/hidden.txt": "needle",
		"node_modules/hidden.txt": "needle", "nested/.gitignore": "ignored.txt\n",
		"nested/ignored.txt": "needle", "nested/keep.txt": "needle",
	}
	for path, body := range fixtures {
		absolute := filepath.Join(dir, path)
		_ = os.MkdirAll(filepath.Dir(absolute), 0o755)
		if err := os.WriteFile(absolute, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd = exec.Command("git", "-C", dir, "add", "-f", "tracked.log")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v: %s", err, out)
	}
	count := run(t, ctx, "grep", `{"pattern":"needle","output_mode":"count"}`)
	if count.IsErr || count.Output != "4 matches" {
		t.Fatalf("ignore rules, negation, or tracked-file handling failed: %+v", count)
	}
	glob := run(t, ctx, "glob", `{"pattern":"**/*"}`)
	for _, ignored := range []string{"ignored.log", "cache/hidden.txt", "node_modules", "nested/ignored.txt"} {
		if strings.Contains(glob.Output, ignored) {
			t.Errorf("glob included ignored path %s", ignored)
		}
	}
	for _, visible := range []string{"visible.txt", "keep.log", "tracked.log", "nested/keep.txt"} {
		if !strings.Contains(glob.Output, visible) {
			t.Errorf("glob omitted visible path %s: %+v", visible, glob)
		}
	}
}

func TestSearchFallbackWithoutGit(t *testing.T) {
	t.Setenv("PATH", "")
	ctx, dir := newTestCtx(t)
	_ = os.WriteFile(filepath.Join(dir, "visible.txt"), []byte("needle"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "node_modules"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "node_modules", "hidden.txt"), []byte("needle"), 0o644)
	res := run(t, ctx, "grep", `{"pattern":"needle","output_mode":"count"}`)
	if res.IsErr || res.Output != "1 matches" {
		t.Fatalf("pruned fallback failed: %+v", res)
	}
}

func TestRegistryBoundsExternalToolOutput(t *testing.T) {
	registry := NewRegistry()
	registry.Add(Def{Name: "external"}, func(*Context, map[string]any) Result {
		return Result{Output: "HEAD " + strings.Repeat("界", 2*1024*1024) + " TAIL", IsErr: true}
	})
	ctx := &Context{OutputDir: t.TempDir()}
	res := registry.Run(ctx, "external", "{}")
	if !res.IsErr || len(res.Output) > MaxOutputBytes || !utf8.ValidString(res.Output) {
		t.Fatalf("unbounded or invalid external result: err=%v, bytes=%d", res.IsErr, len(res.Output))
	}
	if !strings.HasPrefix(res.Output, "HEAD ") || !strings.HasSuffix(res.Output, " TAIL") ||
		!strings.Contains(res.Output, "omitted") || !strings.Contains(res.Output, "saved to ") {
		t.Fatal("truncation must retain useful head/tail, report omitted bytes, and name recoverable full output")
	}
	entries, err := os.ReadDir(ctx.OutputDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected saved full output, entries=%d err=%v", len(entries), err)
	}
	full, err := os.ReadFile(filepath.Join(ctx.OutputDir, entries[0].Name()))
	if err != nil || strings.ReplaceAll(string(full), "\n", "") != "HEAD "+strings.Repeat("界", 2*1024*1024)+" TAIL" {
		t.Fatalf("saved result lost output: bytes=%d err=%v", len(full), err)
	}
}

func TestTaskToolPreservesPartialFindingsOnFailure(t *testing.T) {
	ctx, _ := newTestCtx(t)
	ctx.Task = func(TaskRequest) (string, error) {
		return "Found the parser in internal/parser.go.", fmt.Errorf("helper stopped (max_rounds)")
	}
	res := run(t, ctx, "task", `{"description":"investigate","prompt":"find the parser"}`)
	if !res.IsErr || !strings.Contains(res.Output, "max_rounds") ||
		!strings.Contains(res.Output, "Partial findings:") || !strings.Contains(res.Output, "internal/parser.go") {
		t.Fatalf("incomplete helper result was hidden: %+v", res)
	}
}

func TestWriteAtomicPreservesExistingMode(t *testing.T) {
	ctx, dir := newTestCtx(t)
	path := filepath.Join(dir, "protected.txt")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	markFileRead(t, ctx, path)
	res := auditRun(t, ctx, "write", map[string]any{"path": "protected.txt", "content": "new"})
	if res.IsErr {
		t.Fatal(res.Output)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("atomic write changed mode to %o", info.Mode().Perm())
	}
	data, _ := os.ReadFile(path)
	if string(data) != "new" {
		t.Fatalf("content mismatch: %q", data)
	}
}

func TestReadRefusesOversizedFileBeforeLoading(t *testing.T) {
	ctx, dir := newTestCtx(t)
	path := filepath.Join(dir, "huge.bin")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxToolFileBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	res := auditRun(t, ctx, "read", map[string]any{"path": "huge.bin"})
	if !res.IsErr || !strings.Contains(res.Output, "safety limit") {
		t.Fatalf("oversized file was not refused before loading: %+v", res)
	}
}

func TestImageAttachmentUsesImmutableContentAddressedCopy(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "image.png")
	original := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("original-image-bytes")...)
	if err := os.WriteFile(source, original, 0o600); err != nil {
		t.Fatal(err)
	}
	blobDir := filepath.Join(t.TempDir(), "attachments")
	atts, err := ResolveAttachmentsWithOptions(root, "@image.png", nil, ResolveAttachmentOptions{BlobDir: blobDir})
	if err != nil || len(atts) != 1 {
		t.Fatalf("resolve image: %+v %v", atts, err)
	}
	if atts[0].Path == source || filepath.Dir(atts[0].Path) != blobDir {
		t.Fatalf("image was not copied to managed immutable storage: %q", atts[0].Path)
	}
	if err := os.WriteFile(source, []byte("mutated"), 0o600); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(atts[0].Path)
	if err != nil || string(stored) != string(original) {
		t.Fatalf("stored attachment changed or unreadable: %q err=%v", stored, err)
	}
}

func TestPatchRollbackRestoresSymlinkTargetContents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions and symlinks are required for this rollback test")
	}
	ctx, dir := newTestCtx(t)
	target := filepath.Join(dir, "target.txt")
	link := filepath.Join(dir, "linked.txt")
	readonlyDir := filepath.Join(dir, "readonly")
	second := filepath.Join(readonlyDir, "second.txt")
	_ = os.Mkdir(readonlyDir, 0o755)
	_ = os.WriteFile(target, []byte("one\n"), 0o644)
	if err := os.Symlink("target.txt", link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	_ = os.WriteFile(second, []byte("two\n"), 0o644)
	markFileRead(t, ctx, link)
	markFileRead(t, ctx, second)
	if err := os.Chmod(readonlyDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(readonlyDir, 0o755)
	_, err := ApplyPatch(ctx, "*** Begin Patch\n*** Update File: linked.txt\n-one\n+ONE\n*** Update File: readonly/second.txt\n-two\n+TWO\n*** End Patch")
	if err == nil {
		t.Fatal("patch unexpectedly succeeded in a read-only directory")
	}
	info, statErr := os.Lstat(link)
	if statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("rollback did not restore symlink entry: info=%v err=%v", info, statErr)
	}
	data, _ := os.ReadFile(target)
	if string(data) != "one\n" {
		t.Fatalf("rollback left symlink target edited: %q", data)
	}
}

func TestPatchCommitFailureRollsBackEarlierWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions are required for this rollback test")
	}
	ctx, dir := newTestCtx(t)
	first := filepath.Join(dir, "first.txt")
	readonlyDir := filepath.Join(dir, "readonly")
	second := filepath.Join(readonlyDir, "second.txt")
	_ = os.Mkdir(readonlyDir, 0o755)
	_ = os.WriteFile(first, []byte("one\n"), 0o755)
	_ = os.Chmod(first, 0o755)
	_ = os.WriteFile(second, []byte("two\n"), 0o644)
	markFileRead(t, ctx, first)
	markFileRead(t, ctx, second)
	if err := os.Chmod(readonlyDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(readonlyDir, 0o755)
	_, err := ApplyPatch(ctx, "*** Begin Patch\n*** Update File: first.txt\n-one\n+ONE\n*** Update File: readonly/second.txt\n-two\n+TWO\n*** End Patch")
	if err == nil {
		t.Fatal("patch unexpectedly succeeded in a read-only directory")
	}
	data, _ := os.ReadFile(first)
	if string(data) != "one\n" {
		t.Fatalf("failed patch was not rolled back: %q", data)
	}
	if info, statErr := os.Stat(first); statErr != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("rollback lost executable mode: info=%v err=%v", info, statErr)
	}
}
