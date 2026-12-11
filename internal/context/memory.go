// Package context builds the AFFER.md memory hierarchy and token budget.
package context

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/fsutil"
)

const maxMemoryFileBytes = 512 << 10 // 512 KiB

var (
	errMemoryNotRegular = errors.New("not a regular file")
	errMemoryTooLarge   = errors.New("exceeds 512 KiB size limit")
)

func readBoundedMemoryFile(path string, maxBytes int64) ([]byte, error) {
	data, _, err := fsutil.ReadBoundedRegularFile(path, maxBytes)
	if err != nil {
		if errors.Is(err, fsutil.ErrNotRegularFile) {
			return nil, errMemoryNotRegular
		}
		if errors.Is(err, fsutil.ErrFileTooLarge) {
			return nil, errMemoryTooLarge
		}
		return nil, err
	}
	return data, nil
}

// DefaultContextPaths are checked at the project root.
var DefaultContextPaths = []string{
	"AFFER.md", "CLAUDE.md", "AGENTS.md", ".cursorrules", ".github/copilot-instructions.md",
}

// MemoryFile is one loaded memory document.
type MemoryFile struct {
	Path    string
	Content string
	Source  string // "user" | "parent" | "project" | "additional" | "subtree"
}

// Options configure loading.
type Options struct {
	Root           string
	Home           string // user config dir (e.g. ~/.config/affer)
	DataDir        string // persistent data dir for project-scoped cross-session memory
	AdditionalDirs []string
	ContextPaths   []string
	MaxImportDepth int
}

// Load builds the memory hierarchy deduplicated by resolved path.
func Load(opts Options) ([]MemoryFile, error) {
	if opts.MaxImportDepth == 0 {
		opts.MaxImportDepth = 5
	}
	paths := opts.ContextPaths
	if len(paths) == 0 {
		paths = DefaultContextPaths
	}
	seen := map[string]bool{}
	var out []MemoryFile

	add := func(p, source string) {
		resolved, err := filepath.Abs(p)
		if err != nil {
			return
		}
		dedupeKey := resolveThroughExistingSymlinks(resolved)
		if runtime.GOOS == "windows" {
			dedupeKey = strings.ToLower(dedupeKey)
		}
		if seen[dedupeKey] {
			return
		}
		seen[dedupeKey] = true
		content, err := readBoundedMemoryFile(resolved, maxMemoryFileBytes)
		if err != nil {
			return
		}
		expanded, _ := ExpandImports(string(content), filepath.Dir(resolved), opts.MaxImportDepth)
		out = append(out, MemoryFile{Path: resolved, Content: expanded, Source: source})
	}

	// 1. user-level
	if opts.Home != "" {
		add(filepath.Join(opts.Home, "AFFER.md"), "user")
	}
	// 2. parents up to .git root
	if opts.Root != "" {
		rootAbs, err := filepath.Abs(opts.Root)
		if err == nil {
			if _, gerr := os.Stat(filepath.Join(rootAbs, ".git")); gerr != nil {
				var parents []string
				dir := filepath.Dir(rootAbs)
				for dir != rootAbs {
					parents = append(parents, dir)
					if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
						break
					}
					next := filepath.Dir(dir)
					if next == dir {
						break
					}
					dir = next
				}
				// closest-first ordering is more useful; reverse so root-most first
				for i := len(parents) - 1; i >= 0; i-- {
					add(filepath.Join(parents[i], "AFFER.md"), "parent")
					add(filepath.Join(parents[i], "CLAUDE.md"), "parent")
				}
			}
			// 3. project root
			for _, p := range paths {
				add(filepath.Join(rootAbs, p), "project")
			}
		}
	}
	// 4. additional dirs
	for _, d := range opts.AdditionalDirs {
		add(filepath.Join(d, "AFFER.md"), "additional")
	}
	// 5. persistent cross-session project memory (stored under DataDir so git status stays clean)
	if opts.Root != "" && strings.TrimSpace(opts.DataDir) != "" {
		pm := NewProjectMemoryStore(opts.DataDir, opts.Root)
		if rendered := pm.Render(); rendered != "" {
			out = append(out, MemoryFile{
				Path:    pm.Path(),
				Content: rendered,
				Source:  "project-memory",
			})
		}
	}
	return out, nil
}

// LoadSubtree loads AFFER.md/CLAUDE.md for a touched path's directory chain
// between the project root and the file.
func LoadSubtree(root, touchedPath string) []MemoryFile {
	var out []MemoryFile
	if root == "" || touchedPath == "" {
		return out
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return out
	}
	target := touchedPath
	if !filepath.IsAbs(target) {
		target = filepath.Join(rootAbs, target)
	}
	dir, err := filepath.Abs(filepath.Dir(target))
	if err != nil {
		return out
	}
	for {
		if !isWithinBoundary(rootAbs, dir) || sameResolvedPath(dir, rootAbs) {
			break
		}
		for _, name := range []string{"AFFER.md", "CLAUDE.md"} {
			p := filepath.Join(dir, name)
			if data, err := readBoundedMemoryFile(p, maxMemoryFileBytes); err == nil {
				expanded, _ := ExpandImports(string(data), dir, 5)
				out = append(out, MemoryFile{Path: p, Content: expanded, Source: "subtree"})
			}
		}
		next := filepath.Dir(dir)
		if next == dir {
			break
		}
		dir = next
	}
	// closest to root first
	sort.SliceStable(out, func(i, j int) bool { return len(out[i].Path) < len(out[j].Path) })
	return out
}

// LoadSubtreeWithProjectMemory loads subtree AFFER.md/CLAUDE.md files plus any
// [path:<prefix>] scoped project memories matching touchedPath.
func LoadSubtreeWithProjectMemory(root, dataDir, touchedPath string) []MemoryFile {
	out := LoadSubtree(root, touchedPath)
	if root == "" || strings.TrimSpace(dataDir) == "" || touchedPath == "" {
		return out
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return out
	}
	target := touchedPath
	if !filepath.IsAbs(target) {
		target = filepath.Join(rootAbs, target)
	}
	rel, err := filepath.Rel(rootAbs, target)
	if err != nil {
		return out
	}
	normRel := normalizeScopePath(rel)
	if normRel == "" {
		return out
	}
	pm := NewProjectMemoryStore(dataDir, root)
	matched, prefixes := pm.matchedScopedEntries(normRel)
	if len(matched) == 0 {
		return out
	}
	if rendered := pm.RenderForPath(normRel); rendered != "" {
		sort.Strings(prefixes)
		out = append(out, MemoryFile{
			Path:    pm.Path() + "#scope:" + strings.Join(prefixes, ","),
			Content: rendered,
			Source:  "subtree",
		})
	}
	return out
}

func normalizeWindowsDrive(p string) string {
	if runtime.GOOS == "windows" && len(p) >= 2 && p[1] == ':' && p[0] >= 'a' && p[0] <= 'z' {
		return string(p[0]-('a'-'A')) + p[1:]
	}
	return p
}

func sameResolvedPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if ra, err := filepath.EvalSymlinks(ca); err == nil {
		ca = ra
	}
	if rb, err := filepath.EvalSymlinks(cb); err == nil {
		cb = rb
	}
	ca = normalizeWindowsDrive(ca)
	cb = normalizeWindowsDrive(cb)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// resolveThroughExistingSymlinks resolves symlinks on the longest existing
// ancestor so non-existent targets inside symlinked dirs still fail boundary checks.
func resolveThroughExistingSymlinks(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	cur := abs
	var tail []string
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return r
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// isWithinBoundary guards @import against path escapes (including symlinks and Unix root paths).
func isWithinBoundary(baseDir, target string) bool {
	baseAbs := normalizeWindowsDrive(resolveThroughExistingSymlinks(baseDir))
	targetAbs := normalizeWindowsDrive(resolveThroughExistingSymlinks(target))
	rel, err := filepath.Rel(baseAbs, targetAbs)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// ExpandImports expands @path imports recursively (depth-bounded), strictly
// inside the originating memory file's directory.
func ExpandImports(content, baseDir string, maxDepth int) (string, error) {
	return expandImports(content, baseDir, maxDepth, map[string]bool{})
}

// expandImports tracks the files on the current import chain so a self- or
// mutual import is skipped instead of being re-expanded at every depth
// level (which grows the prompt as branching^depth).
func expandImports(content, baseDir string, maxDepth int, chain map[string]bool) (string, error) {
	if maxDepth <= 0 {
		return content, nil
	}
	var b strings.Builder
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) > 1 && strings.HasPrefix(trimmed, "@") && !strings.ContainsAny(trimmed, " \t") {
			target := strings.TrimPrefix(trimmed, "@")
			full := target
			if strings.HasPrefix(target, "/") || strings.HasPrefix(target, `\`) {
				full, _ = filepath.Abs(target)
			} else if !filepath.IsAbs(target) {
				full = filepath.Join(baseDir, target)
			}
			if !isWithinBoundary(baseDir, full) {
				b.WriteString("[import refused: " + target + " escapes " + baseDir + "]\n")
				continue
			}
			data, err := readBoundedMemoryFile(full, maxMemoryFileBytes)
			if err != nil {
				if errors.Is(err, errMemoryTooLarge) || errors.Is(err, errMemoryNotRegular) {
					b.WriteString("[import refused: " + target + " (" + err.Error() + ")]\n")
				} else {
					b.WriteString(line + "\n")
				}
				continue
			}
			key := resolveThroughExistingSymlinks(full)
			if runtime.GOOS == "windows" {
				key = strings.ToLower(key)
			}
			if chain[key] {
				b.WriteString("[import skipped: " + target + " (circular import)]\n")
				continue
			}
			chain[key] = true
			nested, _ := expandImports(string(data), filepath.Dir(full), maxDepth-1, chain)
			delete(chain, key)
			b.WriteString(nested)
			if !strings.HasSuffix(nested, "\n") {
				b.WriteString("\n")
			}
			continue
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// ComputeContextBudget returns remaining tokens for memory injection.
// Guards contextWindow <= 0.
func ComputeContextBudget(contextWindow int, reservedOutput int) int {
	if contextWindow <= 0 {
		return 0
	}
	budget := contextWindow - reservedOutput
	if budget < 0 {
		return 0
	}
	return budget
}

// Render joins memory files into a system-prompt section, respecting a
// character budget (approx 4 chars/token).
func Render(files []MemoryFile, tokenBudget int) string {
	if len(files) == 0 {
		return ""
	}
	maxChars := tokenBudget * 4
	if maxChars <= 0 {
		maxChars = 8000
	}
	var b strings.Builder
	for _, f := range files {
		section := "<!-- " + f.Source + ": " + f.Path + " -->\n" + f.Content + "\n\n"
		if b.Len()+len(section) > maxChars {
			remaining := maxChars - b.Len()
			if remaining > 200 {
				for remaining > 0 && !utf8.RuneStart(section[remaining]) {
					remaining--
				}
				b.WriteString(section[:remaining] + "\n[... memory truncated at budget ...]\n")
			}
			break
		}
		b.WriteString(section)
	}
	return strings.TrimSpace(b.String())
}
