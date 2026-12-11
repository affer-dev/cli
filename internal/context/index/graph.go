package index

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/fsutil"
)

const (
	maxGitMetaBytes    = 64 << 10
	maxPackedRefsBytes = 8 << 20
	maxGoModBytes      = 1 << 20
	maxIndexSourceFile = 512 << 10
)

func readBoundedRegularFile(filePath string, maxBytes int64) ([]byte, error) {
	b, _, err := fsutil.ReadBoundedRegularFile(filePath, maxBytes)
	return b, err
}

func resolveContainedRefPath(baseDir, ref string) (string, bool) {
	if baseDir == "" || ref == "" || strings.ContainsRune(ref, 0) {
		return "", false
	}
	if strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, `\`) {
		return "", false
	}
	if len(ref) >= 2 && ref[1] == ':' && ((ref[0] >= 'a' && ref[0] <= 'z') || (ref[0] >= 'A' && ref[0] <= 'Z')) {
		return "", false
	}
	relPath := filepath.FromSlash(ref)
	if filepath.IsAbs(relPath) {
		return "", false
	}
	cleanBase := filepath.Clean(baseDir)
	joined := filepath.Clean(filepath.Join(cleanBase, relPath))
	rel, err := filepath.Rel(cleanBase, joined)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return joined, true
}

// findGitDir locates the .git directory for root by walking upward,
// resolving .git worktree/submodule pointer files without spawning git.
func findGitDir(root string) string {
	dir := filepath.Clean(root)
	for {
		dotGit := filepath.Join(dir, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			if info.IsDir() {
				return dotGit
			}
			data, rerr := readBoundedRegularFile(dotGit, maxGitMetaBytes)
			if rerr == nil {
				line := strings.TrimSpace(string(data))
				if strings.HasPrefix(line, "gitdir:") {
					target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
					if !filepath.IsAbs(target) {
						target = filepath.Join(dir, target)
					}
					return filepath.Clean(target)
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func resolveGitCommonDir(gitDir string) string {
	data, err := readBoundedRegularFile(filepath.Join(gitDir, "commondir"), maxGitMetaBytes)
	if err != nil {
		return gitDir
	}
	rel := strings.TrimSpace(string(data))
	if rel == "" {
		return gitDir
	}
	if filepath.IsAbs(rel) {
		return filepath.Clean(rel)
	}
	return filepath.Clean(filepath.Join(gitDir, rel))
}

func readPackedRef(gitDir, ref string) string {
	data, err := readBoundedRegularFile(filepath.Join(gitDir, "packed-refs"), maxPackedRefsBytes)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == ref {
			return fields[0]
		}
	}
	return ""
}

// readGitHead resolves HEAD directly from .git/HEAD (and its symbolic ref or
// packed-refs) without spawning a git subprocess.
func readGitHead(_ context.Context, root string) string {
	gitDir := findGitDir(root)
	if gitDir == "" {
		return ""
	}
	data, err := readBoundedRegularFile(filepath.Join(gitDir, "HEAD"), maxGitMetaBytes)
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(data))
	if head == "" {
		return ""
	}
	if !strings.HasPrefix(head, "ref:") {
		return head
	}
	ref := strings.TrimSpace(strings.TrimPrefix(head, "ref:"))
	if ref == "" {
		return ""
	}
	if refPath, ok := resolveContainedRefPath(gitDir, ref); ok {
		if b, err := readBoundedRegularFile(refPath, maxGitMetaBytes); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	commonDir := resolveGitCommonDir(gitDir)
	if commonDir != gitDir {
		if refPath, ok := resolveContainedRefPath(commonDir, ref); ok {
			if b, err := readBoundedRegularFile(refPath, maxGitMetaBytes); err == nil {
				return strings.TrimSpace(string(b))
			}
		}
	}
	if sha := readPackedRef(gitDir, ref); sha != "" {
		return sha
	}
	if commonDir != gitDir {
		return readPackedRef(commonDir, ref)
	}
	return ""
}

func readGitChurn(ctx context.Context, root string) map[string]int {
	if ctx == nil {
		ctx = context.Background()
	}
	churn := map[string]int{}
	gctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(gctx, "git", "-c", "core.quotepath=false", "log", "--numstat", "--pretty=format:", "-n", "60", "--", ".")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return churn
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(fields) != 3 {
			continue
		}
		rel := normalizeGitNumstatPath(fields[2])
		if rel == "" {
			continue
		}
		adds, _ := strconv.Atoi(fields[0])
		dels, _ := strconv.Atoi(fields[1])
		// Count commit touches primarily, plus a bounded line-change signal.
		weight := 1
		if adds+dels > 20 {
			weight = 2
		}
		churn[rel] += weight
	}
	return churn
}

func normalizeGitNumstatPath(raw string) string {
	p := filepath.ToSlash(strings.TrimSpace(raw))
	if p == "" {
		return ""
	}
	if open := strings.IndexByte(p, '{'); open >= 0 {
		if closeIdx := strings.LastIndexByte(p, '}'); closeIdx > open {
			inner := p[open+1 : closeIdx]
			if _, after, ok := strings.Cut(inner, "=>"); ok {
				p = p[:open] + strings.TrimSpace(after) + p[closeIdx+1:]
			}
		}
	} else if _, after, ok := strings.Cut(p, " => "); ok {
		p = strings.TrimSpace(after)
	}
	p = strings.TrimPrefix(path.Clean(p), "/")
	if p == "." || p == "" {
		return ""
	}
	return p
}

func readGoModulePath(root string) string {
	data, err := readBoundedRegularFile(filepath.Join(root, "go.mod"), maxGoModBytes)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			mod := fields[1]
			if strings.HasPrefix(mod, `"`) || strings.HasPrefix(mod, "`") {
				if unquoted, err := strconv.Unquote(mod); err == nil {
					return unquoted
				}
			}
			return mod
		}
	}
	return ""
}

func rankFiles(root string, entries []FileEntry, churn map[string]int, opts Options) []RankedFile {
	n := len(entries)
	if n == 0 {
		return nil
	}

	pathToIdx := make(map[string]int, n)
	dirToGoFiles := map[string][]int{}
	for i, e := range entries {
		pathToIdx[e.Path] = i
		if e.Language == "go" {
			dir := path.Dir(e.Path)
			dirToGoFiles[dir] = append(dirToGoFiles[dir], i)
		}
	}

	goModule := readGoModulePath(root)
	adj := make([]map[int]float64, n)
	for i := range adj {
		adj[i] = map[int]float64{}
	}
	addEdge := func(u, v int, w float64) {
		if u == v || w <= 0 {
			return
		}
		adj[u][v] += w
	}

	// 1. Explicit import / module dependency edges.
	for i, e := range entries {
		for _, imp := range e.Imports {
			switch e.Language {
			case "go":
				if goModule != "" && (imp == goModule || strings.HasPrefix(imp, goModule+"/")) {
					relPkg := "."
					if imp != goModule {
						relPkg = strings.TrimPrefix(imp, goModule+"/")
					}
					targets := dirToGoFiles[relPkg]
					if len(targets) > 0 {
						w := 2.0 / float64(len(targets))
						for _, t := range targets {
							addEdge(i, t, w)
						}
					}
				}
			case "ts", "js":
				if strings.HasPrefix(imp, ".") {
					base := path.Clean(path.Join(path.Dir(e.Path), imp))
					for _, cand := range tsImportCandidates(base) {
						if t, ok := pathToIdx[cand]; ok {
							addEdge(i, t, 2.0)
							break
						}
					}
				}
			case "py":
				resolvePythonImport(e.Path, imp, pathToIdx, func(t int) {
					addEdge(i, t, 2.0)
				})
			case "rs":
				resolveRustImport(e.Path, imp, pathToIdx, func(t int) {
					addEdge(i, t, 2.0)
				})
			}
		}
	}

	// 2. Cross-file symbol reference edges weighted by IDF across defining files.
	symDefs := map[string][]int{}
	for i, e := range entries {
		seen := map[string]bool{}
		for _, sym := range e.Symbols {
			name := sym.Name
			if idx := strings.LastIndex(name, "."); idx >= 0 {
				name = name[idx+1:]
			}
			if len(name) < 3 || commonGenericSyms[name] || seen[name] {
				continue
			}
			seen[name] = true
			symDefs[name] = append(symDefs[name], i)
		}
	}
	for i, e := range entries {
		for _, ref := range e.Refs {
			defs := symDefs[ref]
			if len(defs) == 0 || len(defs) > 6 {
				continue
			}
			w := 1.0 / float64(len(defs))
			for _, t := range defs {
				addEdge(i, t, w)
			}
		}
	}

	// 3. Prior weights combining git churn, mtime recency, recent session edits, and test dampening.
	recentSet := map[string]bool{}
	for _, rf := range opts.RecentFiles {
		rel := rf
		if filepath.IsAbs(rf) {
			if r, err := filepath.Rel(root, rf); err == nil {
				rel = r
			}
		}
		recentSet[filepath.ToSlash(rel)] = true
	}

	var maxMtime, minMtime int64
	for i, e := range entries {
		if i == 0 || e.ModTimeUnixNano > maxMtime {
			maxMtime = e.ModTimeUnixNano
		}
		if i == 0 || e.ModTimeUnixNano < minMtime {
			minMtime = e.ModTimeUnixNano
		}
	}

	queryTerms := splitQueryTerms(opts.Query)
	var queryMatched []bool
	if len(queryTerms) > 0 {
		queryMatched = make([]bool, n)
		for i, e := range entries {
			queryMatched[i] = matchesQuery(e, queryTerms)
		}
	}
	prior := make([]float64, n)
	var priorSum float64
	for i, e := range entries {
		w := 1.0 + math.Log1p(float64(churn[e.Path]))
		if maxMtime > minMtime {
			recency := float64(e.ModTimeUnixNano-minMtime) / float64(maxMtime-minMtime)
			w *= 1.0 + 0.5*recency
		}
		if recentSet[e.Path] {
			w *= 3.0
		} else if isTestPath(e.Path) {
			w *= 0.35
		}
		if len(queryMatched) > 0 && queryMatched[i] {
			w *= 3.5
		}
		prior[i] = w
		priorSum += w
	}
	for i := range prior {
		prior[i] /= priorSum
	}

	// 4. Damped Personalized PageRank (25 iterations, d = 0.85).
	const damping = 0.85
	rank := make([]float64, n)
	copy(rank, prior)
	outSum := make([]float64, n)
	for i := 0; i < n; i++ {
		for _, w := range adj[i] {
			outSum[i] += w
		}
	}
	next := make([]float64, n)
	for iter := 0; iter < 25; iter++ {
		for i := range next {
			next[i] = (1.0 - damping) * prior[i]
		}
		var dangling float64
		for u := 0; u < n; u++ {
			if outSum[u] == 0 {
				dangling += rank[u]
				continue
			}
			share := damping * rank[u] / outSum[u]
			for v, w := range adj[u] {
				next[v] += share * w
			}
		}
		if dangling > 0 {
			for v := 0; v < n; v++ {
				next[v] += damping * dangling * prior[v]
			}
		}
		copy(rank, next)
	}

	out := make([]RankedFile, n)
	for i, e := range entries {
		// Combine graph authority with normalized prior so isolated recent/high-churn
		// files still surface sensibly above stale utilities.
		score := rank[i]
		if len(queryMatched) > 0 && queryMatched[i] {
			score *= 2.0
		}
		out[i] = RankedFile{
			Entry: e,
			Score: score,
			Churn: churn[e.Path],
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if math.Abs(out[i].Score-out[j].Score) > 1e-12 {
			return out[i].Score > out[j].Score
		}
		return out[i].Entry.Path < out[j].Entry.Path
	})
	for i := range out {
		out[i].Rank = i + 1
	}
	return out
}

func resolveRustImport(srcPath, imp string, pathToIdx map[string]int, onTarget func(int)) {
	if strings.HasPrefix(imp, "mod::") {
		modName := strings.TrimPrefix(imp, "mod::")
		dir := path.Dir(srcPath)
		for _, cand := range []string{path.Join(dir, modName+".rs"), path.Join(dir, modName, "mod.rs")} {
			if t, ok := pathToIdx[cand]; ok {
				onTarget(t)
				return
			}
		}
		return
	}
	parts := strings.Split(imp, "::")
	if len(parts) < 2 {
		return
	}
	if parts[0] == "crate" {
		seg := parts[1]
		for _, cand := range []string{"src/" + seg + ".rs", "src/" + seg + "/mod.rs", seg + ".rs"} {
			if t, ok := pathToIdx[cand]; ok {
				onTarget(t)
				return
			}
		}
	}
	if parts[0] == "super" {
		parent := path.Dir(path.Dir(srcPath))
		seg := parts[1]
		for _, cand := range []string{path.Join(parent, seg+".rs"), path.Join(parent, seg, "mod.rs")} {
			if t, ok := pathToIdx[cand]; ok {
				onTarget(t)
				return
			}
		}
	}
}

func isTestPath(p string) bool {
	low := strings.ToLower(p)
	return strings.HasSuffix(low, "_test.go") ||
		strings.Contains(low, ".test.") ||
		strings.Contains(low, ".spec.") ||
		strings.HasPrefix(path.Base(low), "test_") ||
		strings.Contains(low, "/tests/")
}

func splitQueryTerms(q string) []string {
	var out []string
	for _, f := range strings.Fields(strings.ToLower(q)) {
		if len(f) >= 2 {
			out = append(out, f)
		}
	}
	return out
}

func resolvePythonImport(srcPath, imp string, pathToIdx map[string]int, onTarget func(int)) {
	trimmed := strings.TrimLeft(imp, ".")
	dots := len(imp) - len(trimmed)
	relMod := strings.ReplaceAll(trimmed, ".", "/")
	var candidates []string
	if dots > 0 {
		baseDir := path.Dir(srcPath)
		for up := 1; up < dots; up++ {
			if baseDir == "." || baseDir == "" || baseDir == "/" {
				return
			}
			baseDir = path.Dir(baseDir)
		}
		if relMod != "" {
			target := path.Join(baseDir, relMod)
			candidates = []string{target + ".py", target + "/__init__.py"}
		} else {
			candidates = []string{path.Join(baseDir, "__init__.py")}
		}
	} else if relMod != "" {
		candidates = []string{relMod + ".py", relMod + "/__init__.py"}
	}
	for _, cand := range candidates {
		if t, ok := pathToIdx[cand]; ok {
			onTarget(t)
			return
		}
	}
}

func matchesQuery(e FileEntry, terms []string) bool {
	if len(terms) == 0 {
		return false
	}
	lowPath := strings.ToLower(e.Path)
	for _, term := range terms {
		if strings.Contains(lowPath, term) {
			return true
		}
	}
	if e.Role != "" {
		lowRole := strings.ToLower(e.Role)
		for _, term := range terms {
			if strings.Contains(lowRole, term) {
				return true
			}
		}
	}
	for _, s := range e.Symbols {
		if s.Name == "" {
			continue
		}
		lowName := strings.ToLower(s.Name)
		for _, term := range terms {
			if strings.Contains(lowName, term) {
				return true
			}
		}
	}
	return false
}

func sortedSetKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var commonGenericSyms = map[string]bool{
	"New": true, "Run": true, "Get": true, "Set": true, "Add": true,
	"Close": true, "Open": true, "Init": true, "Name": true, "Error": true,
	"String": true, "Reset": true, "Clear": true, "main": true, "init": true,
}

func tsImportCandidates(base string) []string {
	cands := []string{base}
	switch path.Ext(base) {
	case ".js":
		stem := strings.TrimSuffix(base, ".js")
		cands = append(cands, stem+".ts", stem+".tsx")
	case ".jsx":
		stem := strings.TrimSuffix(base, ".jsx")
		cands = append(cands, stem+".tsx", stem+".ts")
	case ".mjs":
		stem := strings.TrimSuffix(base, ".mjs")
		cands = append(cands, stem+".mts")
	case ".cjs":
		stem := strings.TrimSuffix(base, ".cjs")
		cands = append(cands, stem+".cts")
	}
	cands = append(cands,
		base+".ts", base+".tsx", base+".js", base+".jsx", base+".mjs", base+".mts", base+".cjs", base+".cts",
		path.Join(base, "index.ts"), path.Join(base, "index.tsx"),
		path.Join(base, "index.js"), path.Join(base, "index.jsx"),
	)
	return cands
}
