package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/bmatcuk/doublestar/v4"
)

// Pruned walks skip generated/dependency directories, while keeping dotfiles.
var skipDirs = paths.DefaultSkipDirs

func registerGlob(r *Registry) {
	r.add(Def{
		Name:        "glob",
		Description: "Find files by glob pattern (supports **). Respects .gitignore; sorted, max 100 results.",
		Params: objSchema(map[string]any{
			"pattern":         strP("Glob pattern (e.g. **/*.go)"),
			"path":            strP("Base directory (default project root)"),
			"include_ignored": map[string]any{"type": "boolean", "description": "Include ignored/dependency dirs (default false)"},
		}, "pattern"),
	}, func(ctx *Context, args map[string]any) Result {
		pattern := argStr(args, "pattern")
		base := absPath(ctx, argStr(args, "path"))
		if pattern == "" {
			return Result{IsErr: true, Output: "empty pattern"}
		}
		pattern = filepath.ToSlash(pattern)
		if absoluteBase, relative := SplitAbsoluteGlob(pattern); absoluteBase != "" {
			base, pattern = absoluteBase, relative
		}
		if err := ctx.CheckWorkspace(base); err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		if _, err := doublestar.Match(pattern, ""); err != nil {
			return Result{IsErr: true, Output: "invalid glob pattern: " + err.Error()}
		}
		all := argBool(args, "include_ignored")
		searchRoot, searchPattern, depth := globSearchRoot(base, pattern, all)
		if err := ctx.CheckWorkspace(searchRoot); err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		if searchRoot != base {
			if info, err := os.Stat(searchRoot); os.IsNotExist(err) || err == nil && !info.IsDir() {
				return Result{}
			}
		}

		broadRoot := paths.IsBroadRoot(searchRoot)
		timeBudget := walkTimeBudget
		entryBudget := maxWalkEntries
		breadthFirst := false
		if broadRoot && !all {
			timeBudget = homeWalkTimeBudget
			entryBudget = maxHomeWalkEntries
			breadthFirst = true
			if depth == 0 {
				depth = homeWalkMaxDepth
			}
		}

		walkCtx, cancel := context.WithTimeout(ctx.GoContext(), timeBudget)
		defer cancel()

		var matches []string
		hitCap := false
		depthCapped := false
		err := ctx.walker().Walk(walkCtx, paths.WalkRequest{
			Root:           searchRoot,
			Policy:         ctx.compilePathPolicy(),
			Pattern:        searchPattern,
			IncludeIgnored: all,
			MaxDepth:       depth,
			MaxEntries:     entryBudget,
			MaxMatches:     maxGlobMatches,
			BroadRoot:      broadRoot,
			BreadthFirst:   breadthFirst,
			DepthCapped:    &depthCapped,
		}, func(e paths.WalkEntry) error {
			if e.DirEntry.IsDir() {
				return nil
			}
			matches = append(matches, filepath.ToSlash(e.Abs))
			return nil
		})
		if errors.Is(err, paths.ErrWalkMatchCap) {
			hitCap = true
			err = nil
		}
		if err != nil {
			// Budget, deadline, and cancel are partial results, not failures.
			if !walkPartial(err) {
				return Result{IsErr: true, Output: strings.Join(matches, "\n") + walkNote(err)}
			}
		}
		sort.Strings(matches)
		note := walkNote(err)
		if hitCap || len(matches) > 100 {
			shown := min(len(matches), 100)
			if hitCap {
				note = fmt.Sprintf("\n[showing first %d of %d+ matches; narrow pattern or path to see more]", shown, len(matches)) + note
			} else {
				note = fmt.Sprintf("\n[showing first %d of %d matches; narrow pattern or path to see more]", shown, len(matches)) + note
			}
			matches = matches[:shown]
		}
		if broadRoot && !all && (depthCapped || hitCap || walkPartial(err)) {
			note += fmt.Sprintf("\n[$HOME/broad-root safety caps applied (skipped system/cache folders, depth capped at %d); pass a narrower path such as path=\"Documents/project\" for full results]", depth)
		}
		return Result{Output: strings.Join(matches, "\n") + note}
	})
}

// globSearchRoot avoids reading unrelated subtrees when a pattern starts with
// literal directories. A pattern without ** can also bound the walk's depth.
func globSearchRoot(base, pattern string, includeIgnored bool) (root, relative string, depth int) {
	root, relative = base, pattern
	cut := strings.IndexAny(pattern, "*?[{\\")
	if cut < 0 {
		cut = len(pattern)
	}
	if slash := strings.LastIndex(pattern[:cut], "/"); slash >= 0 {
		prefix := pattern[:slash]
		canNarrow := true
		for _, part := range strings.Split(prefix, "/") {
			if part == ".git" || !includeIgnored && skipDirs[part] {
				canNarrow = false
				break
			}
		}
		if canNarrow {
			root = filepath.Join(base, filepath.FromSlash(prefix))
			relative = pattern[slash+1:]
		}
	}
	if !strings.Contains(relative, "**") {
		depth = strings.Count(relative, "/") + 1
	}
	return root, relative, depth
}

// SplitAbsoluteGlob extracts the search root from an absolute pattern. The
// permission engine uses the same resolver as glob to check its actual root.
func SplitAbsoluteGlob(pattern string) (base, relative string) {
	pattern = filepath.ToSlash(pattern)
	if runtime.GOOS == "windows" {
		pattern = filepath.ToSlash(normalizeMSYSDrive(pattern))
	}
	if !filepath.IsAbs(filepath.FromSlash(pattern)) {
		return "", pattern
	}
	cut := strings.IndexAny(pattern, "*?[{")
	if cut < 0 {
		cut = len(pattern)
	}
	if separator := strings.LastIndex(pattern[:cut], "/"); separator >= 0 {
		return filepath.Clean(filepath.FromSlash(pattern[:separator+1])), pattern[separator+1:]
	}
	return "", pattern
}

// pruneWalk keeps dotfiles and applies Git ignores when available; its fallback
// skips common generated/dependency directories.
func pruneWalk(ctx context.Context, root string, fn func(p string, d os.DirEntry) error, includeIgnored ...bool) error {
	all := len(includeIgnored) > 0 && includeIgnored[0]
	return pruneWalkOptions(ctx, root, paths.WalkOptions{IncludeIgnored: all}, fn)
}

func pruneWalkOptions(ctx context.Context, root string, opts paths.WalkOptions, fn func(string, os.DirEntry) error) error {
	wctx, cancel := context.WithTimeout(ctx, walkTimeBudget)
	defer cancel()
	opts.Context = wctx
	opts.MaxEntries = maxWalkEntries
	return paths.WalkProjectFiles(root, opts, fn)
}

const (
	// walkTimeBudget bounds one tool-driven directory walk.
	walkTimeBudget = 8 * time.Second
	// maxWalkEntries bounds how many paths a single walk visits.
	maxWalkEntries = 250_000
	// Broad-root ($HOME / filesystem root) safety caps for glob.
	homeWalkTimeBudget = 5 * time.Second
	maxHomeWalkEntries = 40_000
	homeWalkMaxDepth   = 5
	// maxGlobMatches is an intentional early-exit cap for glob: it preserves exact
	// match counts up to 500 (e.g. "showing first 100 of 105 matches") while
	// stopping large-tree walks early in deterministic lexicographical order and
	// reporting "500+" once exceeded. grep uses head_limit (default 200) for
	// display truncation without dropping count-mode totals, bounded by maxWalkEntries.
	maxGlobMatches = 500
)

// walkPartial reports whether err represents a partial walk outcome rather than
// a hard failure.
func walkPartial(err error) bool {
	return errors.Is(err, paths.ErrWalkBudget) || errors.Is(err, paths.ErrWalkMatchCap) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

func walkNote(err error) string {
	switch {
	case errors.Is(err, paths.ErrWalkBudget):
		return fmt.Sprintf("\n[walk stopped after %d entries or %s; narrow the path or pattern to see the rest]", maxWalkEntries, walkTimeBudget)
	case errors.Is(err, paths.ErrWalkMatchCap):
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("\n[walk stopped after %s; narrow the path or pattern to see the rest]", walkTimeBudget)
	case errors.Is(err, context.Canceled):
		return "\n[walk canceled]"
	case err != nil:
		return "\nSearch incomplete: " + err.Error()
	}
	return ""
}

func registerGrep(r *Registry) {
	r.add(Def{
		Name:        "grep",
		Description: "Search files with RE2 regex (or literal). Respects .gitignore and skips binaries.",
		Params: objSchema(map[string]any{
			"pattern":          strP("RE2 regex, or literal when literal=true"),
			"path":             strP("File or dir (default project root)"),
			"include":          strP("Glob filter (e.g. *.go)"),
			"literal":          map[string]any{"type": "boolean", "description": "Literal match (default false)"},
			"case_insensitive": map[string]any{"type": "boolean", "description": "Case-insensitive (default false)"},
			"output_mode":      map[string]any{"type": "string", "enum": []any{"content", "files", "count"}, "description": "content (default), files, or count"},
			"head_limit":       map[string]any{"type": "integer", "description": "Max lines/files (default 200)"},
			"context":          map[string]any{"type": "integer", "description": "Context lines before+after, 0..50"},
			"before_context":   map[string]any{"type": "integer", "description": "Lines before match, 0..50"},
			"after_context":    map[string]any{"type": "integer", "description": "Lines after match, 0..50"},
			"include_ignored":  map[string]any{"type": "boolean", "description": "Include ignored dirs (default false)"},
		}, "pattern"),
	}, func(ctx *Context, args map[string]any) Result {
		searchCtx, cancel := context.WithTimeout(ctx.GoContext(), walkTimeBudget)
		defer cancel()
		pattern := argStr(args, "pattern")
		if pattern == "" {
			return Result{IsErr: true, Output: "empty pattern"}
		}
		rawPattern := pattern
		caseIns := argBool(args, "case_insensitive")
		if strings.HasPrefix(pattern, "(?i)") {
			caseIns = true
			pattern = strings.TrimPrefix(pattern, "(?i)")
		}
		if argBool(args, "literal") {
			pattern = regexp.QuoteMeta(pattern)
		}
		if caseIns {
			pattern = "(?i)" + pattern
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return Result{IsErr: true, Output: "bad regex: " + err.Error()}
		}
		root := absPath(ctx, argStr(args, "path"))
		if err := ctx.CheckWorkspace(root); err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		include := argStr(args, "include")
		if include != "" {
			if _, err := doublestar.Match(filepath.ToSlash(include), ""); err != nil {
				return Result{IsErr: true, Output: "invalid include glob: " + err.Error()}
			}
		}
		mode := argStr(args, "output_mode")
		if mode == "" {
			mode = "content"
		}
		switch mode {
		case "content", "files", "count":
		default:
			return Result{IsErr: true, Output: fmt.Sprintf("invalid output_mode %q (want content, files, or count)", mode)}
		}
		headLimit := 200
		if v, ok := argInt(args, "head_limit"); ok && v > 0 {
			headLimit = v
		}
		before, after := 0, 0
		if v, ok := argInt(args, "context", "C"); ok {
			before, after = min(50, max(0, v)), min(50, max(0, v))
		}
		if v, ok := argInt(args, "before_context", "before", "B"); ok {
			before = min(50, max(0, v))
		}
		if v, ok := argInt(args, "after_context", "after", "A"); ok {
			after = min(50, max(0, v))
		}

		info, statErr := os.Stat(root)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				return Result{IsErr: true, Output: statErr.Error() + similarFiles(ctx, root)}
			}
			return Result{IsErr: true, Output: statErr.Error()}
		}
		var litBytes []byte
		if !caseIns {
			if lp, _ := re.LiteralPrefix(); len(lp) > 0 && !strings.ContainsAny(lp, "\r\n") {
				litBytes = []byte(lp)
			}
		}
		anchored := patternHasLineOrTextAnchor(pattern)
		count, files, lines := 0, map[string]bool{}, 0
		displayFull := false
		earlyStopped := false
		skippedOversized := 0
		var out strings.Builder
		var searchErr error
		if !info.IsDir() {
			if ctx.CanReadPath != nil && !ctx.CanReadPath(root) {
				return Result{IsErr: true, Output: "read access denied: " + root}
			}
			searchErr = scanFileContextPre(searchCtx, root, re, litBytes, anchored, mode, &out, &count, &lines, headLimit, root, files, &displayFull, before, after)
		} else {
			earlyStopped, skippedOversized, searchErr = grepDirectory(ctx, searchCtx, grepDirOpts{
				root:           root,
				include:        include,
				includeIgnored: argBool(args, "include_ignored"),
				re:             re,
				litBytes:       litBytes,
				anchored:       anchored,
				mode:           mode,
				headLimit:      headLimit,
				before:         before,
				after:          after,
			}, &out, &count, &lines, files, &displayFull)
		}
		if searchErr != nil && !walkPartial(searchErr) {
			return Result{IsErr: true, Output: out.String() + walkNote(searchErr)}
		}
		note := walkNote(searchErr)
		if skippedOversized > 0 {
			note += fmt.Sprintf("\n[skipped %d oversized file(s) exceeding %d bytes]", skippedOversized, maxToolFileBytes)
		}
		switch mode {
		case "files":
			var list []string
			for f := range files {
				list = append(list, f)
			}
			sort.Strings(list)
			total := len(list)
			if total == 0 {
				return Result{Output: fmt.Sprintf("[0 matches for %q]", rawPattern) + note}
			}
			shown := 0
			for _, path := range list {
				if shown >= headLimit || out.Len()+len(path)+1 > maxReadBytes {
					break
				}
				out.WriteString(path + "\n")
				shown++
			}
			if shown < total || earlyStopped {
				plus := ""
				if earlyStopped {
					plus = "+"
				}
				fmt.Fprintf(&out, "[showing first %d of %d%s matching files; narrow path/include or increase head_limit]\n", shown, total, plus)
			}
			return Result{Output: strings.TrimSuffix(out.String(), "\n") + note}
		case "count":
			return Result{Output: fmt.Sprintf("%d matches", count) + note}
		default:
			if count == 0 {
				return Result{Output: fmt.Sprintf("[0 matches for %q]", rawPattern) + note}
			}
			if count > lines || earlyStopped {
				plus := ""
				if earlyStopped {
					plus = "+"
				}
				fmt.Fprintf(&out, "[showing first %d of %d%s matching lines across %d%s files; narrow path/include or increase head_limit]\n", lines, count, plus, len(files), plus)
			}
			return Result{Output: out.String() + note}
		}
	})
}

func matchInclude(include, rel string) bool {
	inc := filepath.ToSlash(include)
	slashRel := filepath.ToSlash(rel)
	if strings.Contains(inc, "/") {
		ok, _ := doublestar.Match(inc, slashRel)
		return ok
	}
	ok, _ := doublestar.Match(inc, filepath.Base(slashRel))
	return ok
}

func registerLs(r *Registry) {
	r.add(Def{
		Name:        "ls",
		Description: "List directory tree (respects .gitignore, max 1000 entries).",
		Params: objSchema(map[string]any{
			"path":   strP("Directory path (default project root)"),
			"depth":  map[string]any{"type": "integer", "description": "Max depth 1..3 (default 2)"},
			"ignore": strP("Comma-separated names to exclude"),
		}),
	}, func(ctx *Context, args map[string]any) Result {
		walkCtx, cancel := context.WithTimeout(ctx.GoContext(), walkTimeBudget)
		defer cancel()
		root := absPath(ctx, argStr(args, "path"))
		if err := ctx.CheckWorkspace(root); err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		info, statErr := os.Stat(root)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				return Result{IsErr: true, Output: statErr.Error() + similarFiles(ctx, root)}
			}
			return Result{IsErr: true, Output: statErr.Error()}
		}
		if !info.IsDir() {
			return Result{IsErr: true, Output: root + " is a file (use read)"}
		}
		maxDepth := 2
		if v, ok := argInt(args, "depth"); ok {
			maxDepth = min(3, max(1, v))
		}
		ignore := map[string]bool{}
		for _, n := range strings.Split(argStr(args, "ignore"), ",") {
			if n = strings.TrimSpace(n); n != "" {
				ignore[n] = true
			}
		}

		// Single-pass walk with IncludeEmptyDirs=true replaces the old
		// git ls-files + addEmptyDirs double-walk.
		tree := &lsNode{isDir: true, children: map[string]*lsNode{}}
		walkErr := ctx.walker().Walk(walkCtx, paths.WalkRequest{
			Root:             root,
			Policy:           ctx.compilePathPolicy(),
			ExtraSkipDirs:    ignore,
			MaxDepth:         maxDepth,
			MaxEntries:       maxWalkEntries,
			MaxMatches:       1001,
			IncludeEmptyDirs: true,
		}, func(e paths.WalkEntry) error {
			insertLsEntry(tree, e, maxDepth, ignore)
			return nil
		})
		if errors.Is(walkErr, paths.ErrWalkMatchCap) {
			walkErr = nil
		}
		if walkErr != nil && !walkPartial(walkErr) {
			return Result{IsErr: true, Output: walkErr.Error()}
		}

		var b strings.Builder
		entries := 0
		var render func(node *lsNode, prefix string, depth int)
		render = func(node *lsNode, prefix string, depth int) {
			if depth > maxDepth || entries >= 1000 {
				return
			}
			visible := make([]*lsNode, 0, len(node.children))
			for _, child := range node.children {
				visible = append(visible, child)
			}
			sort.Slice(visible, func(i, j int) bool {
				if visible[i].isDir != visible[j].isDir {
					return visible[i].isDir
				}
				return visible[i].name < visible[j].name
			})
			for i, e := range visible {
				if entries >= 1000 {
					b.WriteString(prefix + "... [1000-entry cap]\n")
					return
				}
				entries++
				connector, last := "├── ", i == len(visible)-1
				if last {
					connector = "└── "
				}
				if e.isDir {
					b.WriteString(prefix + connector + e.name + "/\n")
					if depth < maxDepth {
						child := prefix + "│   "
						if last {
							child = prefix + "    "
						}
						render(e, child, depth+1)
					}
				} else {
					fmt.Fprintf(&b, "%s%s%s (%s)\n", prefix, connector, e.name, formatFileSize(e.size))
				}
			}
		}
		render(tree, "", 1)
		if b.Len() == 0 {
			return Result{Output: "(empty)" + walkNote(walkErr)}
		}
		b.WriteString(walkNote(walkErr))
		return Result{Output: b.String()}
	})
}

type lsNode struct {
	name     string
	isDir    bool
	size     int64
	children map[string]*lsNode
}

func formatFileSize(size int64) string {
	switch {
	case size < 1024:
		return fmt.Sprintf("%d B", size)
	case size < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(size)/1024)
	case size < 1024*1024*1024:
		return fmt.Sprintf("%.1f MB", float64(size)/(1024*1024))
	default:
		return fmt.Sprintf("%.1f GB", float64(size)/(1024*1024*1024))
	}
}

func insertLsEntry(tree *lsNode, e paths.WalkEntry, maxDepth int, ignore map[string]bool) {
	parts := strings.Split(filepath.ToSlash(e.Rel), "/")
	for _, part := range parts {
		if part == "" || part == "." || ignore[part] || skipDirs[part] {
			return
		}
	}
	cur := tree
	limit := min(len(parts), maxDepth)
	for i := 0; i < limit; i++ {
		part := parts[i]
		isLast := i == len(parts)-1
		isDir := !isLast || e.DirEntry.IsDir()
		child := cur.children[part]
		if child == nil {
			child = &lsNode{name: part, isDir: isDir, children: map[string]*lsNode{}}
			if !isDir {
				if fi, err := e.DirEntry.Info(); err == nil {
					child.size = fi.Size()
				}
			}
			cur.children[part] = child
		} else if isDir {
			child.isDir = true
		}
		cur = child
	}
}
