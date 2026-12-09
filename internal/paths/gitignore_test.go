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
