package paths

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/bmatcuk/doublestar/v4"
)

const (
	maxGitIgnoreBytes        = 256 << 10
	maxGitIgnoreCacheEntries = 512
	maxGitPointerBytes       = 4 << 10
)

type gitIgnoreMatchKind uint8

const (
	gitIgnoreMatchGlob gitIgnoreMatchKind = iota
	gitIgnoreMatchLiteral
	gitIgnoreMatchSuffix
)

type gitIgnoreRule struct {
	pattern       string
	suffix        string
	kind          gitIgnoreMatchKind
	negated       bool
	dirOnly       bool
	anchored      bool
	hasDoublestar bool
}

type gitIgnoreFile struct {
	baseRel string // slash-separated dir relative to walk root ("" for root or ancestor)
	rules   []gitIgnoreRule
}

type gitIgnoreCacheEntry struct {
	size  int64
	mtime int64
	rules []gitIgnoreRule
}

var (
	gitIgnoreMu    sync.Mutex
	gitIgnoreCache = map[string]gitIgnoreCacheEntry{}
)

// gitIgnoreStack holds the active .gitignore rule files from the repo root
// down to the current directory being walked.
type gitIgnoreStack struct {
	repoRoot    string
	walkRoot    string
	walkRel     string // walkRoot relative to repoRoot, slash-separated ("" if same)
	rootIgnored bool
	layers      []gitIgnoreFile
}

// newGitIgnoreStack initializes the .gitignore stack for walkRoot inside a git
// repository, loading .git/info/exclude (and worktree commondir info/exclude)
// and ancestor .gitignore files from the repo root down to walkRoot (exclusive
// of walkRoot itself, which is pushed when walking walkRoot).
func newGitIgnoreStack(walkRoot string) *gitIgnoreStack {
	absWalk, err := filepath.Abs(walkRoot)
	if err != nil {
		return nil
	}
	repoRoot, gitDir, commonDir := findGitWorktreeRoot(absWalk)
	if repoRoot == "" {
		return nil
	}
	rel, err := filepath.Rel(repoRoot, absWalk)
	if err != nil {
		return nil
	}
	walkRel := filepath.ToSlash(rel)
	if walkRel == "." {
		walkRel = ""
	}

	st := &gitIgnoreStack{
		repoRoot: repoRoot,
		walkRoot: absWalk,
		walkRel:  walkRel,
	}

	// Load shared worktree commondir info/exclude and per-worktree gitDir info/exclude.
	if commonDir != "" && commonDir != gitDir {
		if rules := loadGitIgnoreFile(filepath.Join(commonDir, "info", "exclude")); len(rules) > 0 {
			st.layers = append(st.layers, gitIgnoreFile{baseRel: "", rules: rules})
		}
	}
	if gitDir != "" {
		if rules := loadGitIgnoreFile(filepath.Join(gitDir, "info", "exclude")); len(rules) > 0 {
			st.layers = append(st.layers, gitIgnoreFile{baseRel: "", rules: rules})
		}
	}

	// Load ancestor .gitignore files from repoRoot down to parent of walkRoot,
	// checking whether any ancestor directory of walkRoot (or walkRoot itself)
	// is already ignored.
	if walkRel != "" {
		if rules := loadGitIgnoreFile(filepath.Join(repoRoot, ".gitignore")); len(rules) > 0 {
			st.layers = append(st.layers, gitIgnoreFile{baseRel: "", rules: rules})
		}
		parts := strings.Split(walkRel, "/")
		cur := repoRoot
		for i := 0; i < len(parts); i++ {
			ancRel := strings.Join(parts[:i+1], "/")
			if st.isRepoRelIgnored(ancRel, true) {
				st.rootIgnored = true
				return st
			}
			if i < len(parts)-1 {
				cur = filepath.Join(cur, parts[i])
				if rules := loadGitIgnoreFile(filepath.Join(cur, ".gitignore")); len(rules) > 0 {
					st.layers = append(st.layers, gitIgnoreFile{baseRel: ancRel, rules: rules})
				}
			}
		}
	}
	return st
}

// pushDir returns a child stack with any .gitignore inside dir appended.
// If dir has no .gitignore, returns s directly (zero allocation).
func (s *gitIgnoreStack) pushDir(dir, relFromWalk string) *gitIgnoreStack {
	if s == nil {
		return nil
	}
	rules := loadGitIgnoreFile(filepath.Join(dir, ".gitignore"))
	if len(rules) == 0 {
		return s
	}
	baseRel := s.toRepoRel(relFromWalk)
	childLayers := make([]gitIgnoreFile, len(s.layers)+1)
	copy(childLayers, s.layers)
	childLayers[len(s.layers)] = gitIgnoreFile{baseRel: baseRel, rules: rules}
	return &gitIgnoreStack{
		repoRoot: s.repoRoot,
		walkRoot: s.walkRoot,
		walkRel:  s.walkRel,
		layers:   childLayers,
	}
}

func (s *gitIgnoreStack) toRepoRel(relFromWalk string) string {
	if s.walkRel == "" {
		return relFromWalk
	}
	if relFromWalk == "" {
		return s.walkRel
	}
	return s.walkRel + "/" + relFromWalk
}

// isIgnored reports whether relFromWalk (slash-separated path relative to
// walkRoot) is ignored by the stacked .gitignore rules.
func (s *gitIgnoreStack) isIgnored(relFromWalk string, isDir bool) bool {
	if s == nil {
		return false
	}
	if s.rootIgnored {
		return true
	}
	if len(s.layers) == 0 {
		return false
	}
	return s.isRepoRelIgnored(s.toRepoRel(relFromWalk), isDir)
}

func (s *gitIgnoreStack) isRepoRelIgnored(repoRel string, isDir bool) bool {
	ignored := false
	for _, layer := range s.layers {
		subRel := repoRel
		if layer.baseRel != "" {
			prefix := layer.baseRel + "/"
			if !strings.HasPrefix(repoRel, prefix) {
				continue
			}
			subRel = repoRel[len(prefix):]
		}
		baseName := subRel
		if idx := strings.LastIndexByte(subRel, '/'); idx >= 0 {
			baseName = subRel[idx+1:]
		}
		for _, rule := range layer.rules {
			if rule.dirOnly && !isDir {
				continue
			}
			if matchGitIgnoreRule(rule, subRel, baseName) {
				ignored = !rule.negated
			}
		}
	}
	return ignored
}

func matchGitIgnoreRule(r gitIgnoreRule, subRel, baseName string) bool {
	switch r.kind {
	case gitIgnoreMatchLiteral:
		if r.anchored {
			return subRel == r.pattern
		}
		return baseName == r.pattern
	case gitIgnoreMatchSuffix:
		return strings.HasSuffix(baseName, r.suffix)
	}
	if !r.anchored {
		ok, _ := doublestar.Match(r.pattern, baseName)
		if ok {
			return true
		}
		if r.hasDoublestar {
			ok, _ = doublestar.Match(r.pattern, subRel)
			return ok
		}
		return false
	}
	ok, _ := doublestar.Match(r.pattern, subRel)
	return ok
}

func loadGitIgnoreFile(path string) []gitIgnoreRule {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil
	}
	size := info.Size()
	if size > maxGitIgnoreBytes {
		return nil
	}
	mtime := info.ModTime().UnixNano()

	gitIgnoreMu.Lock()
	if entry, ok := gitIgnoreCache[path]; ok && entry.size == size && entry.mtime == mtime {
		gitIgnoreMu.Unlock()
		return entry.rules
	}
	gitIgnoreMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxGitIgnoreBytes+1))
	_ = f.Close()
	if err != nil || len(raw) > maxGitIgnoreBytes {
		return nil
	}
	rules := parseGitIgnore(string(raw))

	gitIgnoreMu.Lock()
	if len(gitIgnoreCache) >= maxGitIgnoreCacheEntries {
		if _, exists := gitIgnoreCache[path]; !exists {
			gitIgnoreCache = make(map[string]gitIgnoreCacheEntry, maxGitIgnoreCacheEntries/2)
		}
	}
	gitIgnoreCache[path] = gitIgnoreCacheEntry{size: size, mtime: mtime, rules: rules}
	gitIgnoreMu.Unlock()
	return rules
}

func parseGitIgnore(content string) []gitIgnoreRule {
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")
	var rules []gitIgnoreRule
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		// Trim unescaped trailing spaces.
		line = trimUnescapedTrailingSpaces(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		negated := false
		if strings.HasPrefix(line, "!") {
			negated = true
			line = line[1:]
		}
		if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
			line = line[1:]
		}
		if line == "" {
			continue
		}
		dirOnly := false
		if strings.HasSuffix(line, "/") {
			dirOnly = true
			line = strings.TrimRight(line, "/")
			if line == "" {
				continue
			}
		}
		anchored := false
		if strings.HasPrefix(line, "/") {
			anchored = true
			line = strings.TrimLeft(line, "/")
		} else if strings.Contains(line, "/") {
			anchored = true
		}
		if line == "" || !doublestar.ValidatePattern(line) {
			continue
		}
		rule := gitIgnoreRule{
			pattern:  line,
			negated:  negated,
			dirOnly:  dirOnly,
			anchored: anchored,
		}
		if !strings.ContainsAny(line, "*?[\\{") {
			rule.kind = gitIgnoreMatchLiteral
		} else if !anchored && strings.HasPrefix(line, "*") && !strings.ContainsAny(line[1:], "*?[\\{/") {
			rule.kind = gitIgnoreMatchSuffix
			rule.suffix = line[1:]
		} else {
			rule.kind = gitIgnoreMatchGlob
			rule.hasDoublestar = strings.Contains(line, "**")
		}
		rules = append(rules, rule)
	}
	return rules
}

func trimUnescapedTrailingSpaces(s string) string {
	end := len(s)
	for end > 0 && (s[end-1] == ' ' || s[end-1] == '\t') {
		bs := 0
		for i := end - 2; i >= 0 && s[i] == '\\'; i-- {
			bs++
		}
		if bs%2 == 1 {
			// Odd number of backslashes: the final backslash escapes this space.
			return s[:end-2] + s[end-1:end]
		}
		end--
	}
	return s[:end]
}

// findGitWorktreeRoot walks upward from absDir to locate the repo root, its
// resolved .git directory (handling worktree .git pointer files), and any
// shared commondir referenced by <gitDir>/commondir.
func findGitWorktreeRoot(absDir string) (repoRoot, gitDir, commonDir string) {
	dir := filepath.Clean(absDir)
	for {
		dotGit := filepath.Join(dir, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			if info.IsDir() {
				return dir, dotGit, ""
			}
			if data, rerr := readBoundedSmallFile(dotGit, maxGitPointerBytes); rerr == nil {
				line := strings.TrimSpace(string(data))
				if strings.HasPrefix(line, "gitdir:") {
					target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
					if !filepath.IsAbs(target) {
						target = filepath.Join(dir, target)
					}
					resolvedGitDir := filepath.Clean(target)
					var resolvedCommon string
					if cdRaw, cerr := readBoundedSmallFile(filepath.Join(resolvedGitDir, "commondir"), maxGitPointerBytes); cerr == nil {
						cd := strings.TrimSpace(string(cdRaw))
						if cd != "" {
							if !filepath.IsAbs(cd) {
								cd = filepath.Join(resolvedGitDir, cd)
							}
							resolvedCommon = filepath.Clean(cd)
						}
					}
					return dir, resolvedGitDir, resolvedCommon
				}
			}
			return dir, "", ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", ""
		}
		dir = parent
	}
}

func readBoundedSmallFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, statErr := f.Stat(); statErr == nil && info.Size() > maxBytes {
		return nil, os.ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, os.ErrInvalid
	}
	return data, nil
}
