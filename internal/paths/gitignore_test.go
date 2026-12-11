package paths

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestTrimUnescapedTrailingSpaces(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: `foo\ `, want: "foo "},
		{in: `foo\\ `, want: `foo\\`},
		{in: `foo\   `, want: "foo "},
		{in: `foo\\\ `, want: `foo\\ `},
		{in: `bar   `, want: "bar"},
	}
	for _, tc := range cases {
		if got := trimUnescapedTrailingSpaces(tc.in); got != tc.want {
			t.Errorf("trimUnescapedTrailingSpaces(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseGitIgnoreNegatedEscapedPrefix(t *testing.T) {
	rules := parseGitIgnore("\\#*\n!\\#note\n!\\!important\n")
	st := &gitIgnoreStack{
		layers: []gitIgnoreFile{{baseRel: "", rules: rules}},
	}
	if !st.isIgnored("#other", false) {
		t.Fatalf("expected #other to be ignored")
	}
	if st.isIgnored("#note", false) {
		t.Fatalf("expected !\\#note to negate #note")
	}
	if len(rules) != 3 || !rules[2].negated || rules[2].pattern != "!important" {
		t.Fatalf("expected negated !important rule, got %+v", rules)
	}
}

func TestGitWorktreeCommonDirExclude(t *testing.T) {
	root := t.TempDir()
	mainGit := filepath.Join(root, "repo", ".git")
	wtGit := filepath.Join(mainGit, "worktrees", "wt1")
	wtDir := filepath.Join(root, "wt1")

	for _, d := range []string{
		filepath.Join(mainGit, "info"),
		wtGit,
		wtDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(mainGit, "info", "exclude"), []byte("*.secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGit, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st := newGitIgnoreStack(wtDir)
	if st == nil {
		t.Fatalf("expected non-nil gitIgnoreStack for worktree")
	}
	if !st.isIgnored("keys.secret", false) {
		t.Fatalf("expected commondir info/exclude rule *.secret to ignore keys.secret")
	}
	if st.isIgnored("main.go", false) {
		t.Fatalf("expected main.go not to be ignored")
	}
}

func TestGitIgnoreCacheBoundedAndOversizedSkipped(t *testing.T) {
	dir := t.TempDir()

	// Oversized .gitignore (> 256 KiB) must be skipped safely.
	oversized := filepath.Join(dir, "huge.gitignore")
	if err := os.WriteFile(oversized, []byte(strings.Repeat("*.tmp\n", (maxGitIgnoreBytes/6)+100)), 0o644); err != nil {
		t.Fatal(err)
	}
	if rules := loadGitIgnoreFile(oversized); rules != nil {
		t.Fatalf("expected oversized .gitignore to be skipped, got %d rules", len(rules))
	}

	// Concurrent loads exceeding maxGitIgnoreCacheEntries must keep cache bounded.
	totalFiles := maxGitIgnoreCacheEntries + 80
	paths := make([]string, totalFiles)
	for i := 0; i < totalFiles; i++ {
		p := filepath.Join(dir, fmt.Sprintf("ig_%04d", i))
		if err := os.WriteFile(p, []byte("*.log\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		paths[i] = p
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := worker; i < totalFiles; i += 8 {
				rules := loadGitIgnoreFile(paths[i])
				if len(rules) != 1 || rules[0].pattern != "*.log" {
					t.Errorf("unexpected rules for %s: %+v", paths[i], rules)
				}
			}
		}(g)
	}
	wg.Wait()

	gitIgnoreMu.Lock()
	cacheLen := len(gitIgnoreCache)
	gitIgnoreMu.Unlock()
	if cacheLen > maxGitIgnoreCacheEntries {
		t.Fatalf("gitIgnoreCache len = %d, exceeds max %d", cacheLen, maxGitIgnoreCacheEntries)
	}
}

func TestParseAndMatchGitIgnoreFastPathsBOMAndInvalid(t *testing.T) {
	content := "\xef\xbb\xbf# BOM comment on line 1\n" +
		"node_modules/\n" +
		"dist\n" +
		"*.log\n" +
		"!keep.log\n" +
		"/root-only.txt\n" +
		"a/**/b.txt\n" +
		"[unclosed\n"

	rules := parseGitIgnore(content)
	for _, r := range rules {
		if r.pattern == "[unclosed" {
			t.Fatal("malformed [unclosed pattern should have been skipped at parse time")
		}
		if strings.HasPrefix(r.pattern, "\xef\xbb\xbf") {
			t.Fatalf("BOM leaked into rule pattern: %q", r.pattern)
		}
	}

	// Verify fast-path classification.
	kinds := map[string]gitIgnoreMatchKind{}
	for _, r := range rules {
		kinds[r.pattern] = r.kind
	}
	if kinds["node_modules"] != gitIgnoreMatchLiteral || kinds["dist"] != gitIgnoreMatchLiteral || kinds["root-only.txt"] != gitIgnoreMatchLiteral {
		t.Fatalf("expected literal classification, got %+v", kinds)
	}
	if kinds["*.log"] != gitIgnoreMatchSuffix || kinds["keep.log"] != gitIgnoreMatchLiteral {
		t.Fatalf("expected suffix/literal classification, got %+v", kinds)
	}
	if kinds["a/**/b.txt"] != gitIgnoreMatchGlob {
		t.Fatalf("expected glob classification for doublestar, got %+v", kinds)
	}

	st := &gitIgnoreStack{
		layers: []gitIgnoreFile{{baseRel: "", rules: rules}},
	}
	cases := []struct {
		rel   string
		isDir bool
		want  bool
	}{
		{"node_modules", true, true},
		{"node_modules", false, false}, // dirOnly
		{"pkg/node_modules", true, true},
		{"dist", false, true},
		{"sub/dist", true, true},
		{"app.log", false, true},
		{"sub/debug.log", false, true},
		{"keep.log", false, false}, // negated
		{"sub/keep.log", false, false},
		{"root-only.txt", false, true},
		{"sub/root-only.txt", false, false}, // anchored
		{"a/x/y/b.txt", false, true},
		{"a/b.txt", false, true},
		{"c/b.txt", false, false},
		{"src/main.go", false, false},
	}
	for _, tc := range cases {
		if got := st.isIgnored(tc.rel, tc.isDir); got != tc.want {
			t.Errorf("isIgnored(%q, isDir=%v) = %v, want %v", tc.rel, tc.isDir, got, tc.want)
		}
	}

	// BOM directly before a real rule on line 1 (not a comment).
	bomRules := parseGitIgnore("\xef\xbb\xbf*.tmp\n")
	if len(bomRules) != 1 || bomRules[0].pattern != "*.tmp" || bomRules[0].kind != gitIgnoreMatchSuffix {
		t.Fatalf("BOM-prefixed rule failed: %+v", bomRules)
	}
}

func TestFindGitWorktreeRootOversizedPointerFile(t *testing.T) {
	dir := t.TempDir()
	dotGit := filepath.Join(dir, ".git")
	oversized := "gitdir: " + strings.Repeat("a", maxGitPointerBytes+100)
	if err := os.WriteFile(dotGit, []byte(oversized), 0o600); err != nil {
		t.Fatal(err)
	}
	repoRoot, gitDir, commonDir := findGitWorktreeRoot(dir)
	if repoRoot != filepath.Clean(dir) || gitDir != "" || commonDir != "" {
		t.Fatalf("findGitWorktreeRoot(oversized .git) = (%q, %q, %q), want (%q, \"\", \"\")", repoRoot, gitDir, commonDir, filepath.Clean(dir))
	}
}

func BenchmarkGitIgnoreMatch(b *testing.B) {
	rules := parseGitIgnore(strings.Join([]string{
		"node_modules/",
		"dist/",
		"build/",
		"vendor/",
		"*.log",
		"*.pyc",
		"*.o",
		"*.tmp",
		"package-lock.json",
		"/coverage/",
		"**/__pycache__/**",
		"!important.log",
	}, "\n"))
	st := &gitIgnoreStack{
		layers: []gitIgnoreFile{{baseRel: "", rules: rules}},
	}
	samples := []struct {
		rel   string
		isDir bool
	}{
		{"src/app/main.go", false},
		{"src/app/handler_test.go", false},
		{"pkg/ui/components/button.tsx", false},
		{"logs/server.log", false},
		{"important.log", false},
		{"web/node_modules", true},
		{"internal/cache/data.tmp", false},
		{"docs/architecture/overview.md", false},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, s := range samples {
			_ = st.isIgnored(s.rel, s.isDir)
		}
	}
}

func TestLoadGitIgnoreFileSkipsOversizedAndDirectory(t *testing.T) {
	dir := t.TempDir()

	// Directory named .gitignore is skipped.
	dirIgnore := filepath.Join(dir, "subdir")
	if err := os.Mkdir(dirIgnore, 0o755); err != nil {
		t.Fatal(err)
	}
	if rules := loadGitIgnoreFile(dirIgnore); rules != nil {
		t.Fatalf("expected nil rules for directory, got %+v", rules)
	}

	// Oversized .gitignore (> maxGitIgnoreBytes) is skipped.
	bigIgnore := filepath.Join(dir, ".gitignore")
	f, err := os.Create(bigIgnore)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxGitIgnoreBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	if rules := loadGitIgnoreFile(bigIgnore); rules != nil {
		t.Fatalf("expected nil rules for oversized .gitignore, got %+v", rules)
	}
}
