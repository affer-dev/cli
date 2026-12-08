package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
		Name: "glob",
		Description: "Find files matching an absolute or project-relative glob pattern (e.g. src/**/*.go). Supports ** across directories. " +
			"path defaults to the project root; include_ignored defaults to false (respects .gitignore and skips .git, node_modules, __pycache__, .venv, venv). " +
			"Returns stable sorted paths capped at 100 entries with a total-match footer when truncated.",
		Params: objSchema(map[string]any{
			"pattern":         strP("Glob pattern, relative or absolute (e.g. \"internal/**/*.go\", \"*.md\")"),
			"path":            strP("Base directory for relative patterns (default project root, e.g. \"internal/tools\")"),
			"include_ignored": map[string]any{"type": "boolean", "description": "Include Git-ignored and dependency folders; .git remains excluded (default false)"},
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
		var matches []string
		truncated := false
		total := 0
		err := pruneWalkOptions(ctx.GoContext(), searchRoot, paths.WalkOptions{IncludeIgnored: all, MaxDepth: depth}, func(rel string, d os.DirEntry) error {
			if d.IsDir() {
				return nil
			}
			if ctx.CheckWorkspace(filepath.Join(searchRoot, rel)) != nil {
				return nil
			}
			if ctx.CanReadPath != nil && !ctx.CanReadPath(filepath.Join(searchRoot, rel)) {
				return nil
			}
			slashRel := filepath.ToSlash(rel)
			ok, _ := doublestar.Match(searchPattern, slashRel)
			if ok {
				total++
				if len(matches) < maxGlobMatches {
					matches = append(matches, filepath.ToSlash(filepath.Join(searchRoot, filepath.FromSlash(slashRel))))
				} else {
					truncated = true
				}
			}
			return nil
		})
		if err != nil {
			// Budget, deadline, and cancel are partial results, not failures.
			if !walkPartial(err) {
				return Result{IsErr: true, Output: strings.Join(matches, "\n") + walkNote(err)}
			}
			truncated = true
		}
		sort.Strings(matches)
		note := walkNote(err)
		if truncated || len(matches) > 100 {
			shown := min(len(matches), 100)
			note = fmt.Sprintf("\n[showing first %d of %d matches; narrow pattern or path to see more]", shown, max(total, len(matches))) + note
			matches = matches[:shown]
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
//
// The walk is cancellable and time-bounded: an interrupted turn stops within a
// few entries instead of walking a whole home directory, and a pathological
// tree returns partial results with a note rather than hanging the tool.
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
	walkTimeBudget = 20 * time.Second
	// maxWalkEntries bounds how many paths a single walk visits.
	maxWalkEntries = 250_000
	// maxGlobMatches bounds collected glob matches before the result is
	// truncated to a counted list.
	maxGlobMatches = 20_000
)

// walkNote renders the suffix a truncated walk appends to its partial results.
func walkPartial(err error) bool {
	return errors.Is(err, paths.ErrWalkBudget) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

func walkNote(err error) string {
	switch {
	case errors.Is(err, paths.ErrWalkBudget):
		return fmt.Sprintf("\n[walk stopped after %d entries or %s; narrow the path or pattern to see the rest]", maxWalkEntries, walkTimeBudget)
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
		Name: "grep",
		Description: "Search a file or directory with a Go/RE2 regular expression (no lookarounds or backreferences). Narrow path or include on large repositories. " +
			"output_mode defaults to \"content\" (path:line:text); \"files\" returns sorted matching paths; \"count\" counts matching lines across all files. " +
			"head_limit defaults to 200 (applies to content and files, never count). context (-C), before_context (-B), and after_context (-A) are clamped to 0..50 (default 0). " +
			"Respects .gitignore and skips binary files and dependency directories unless include_ignored=true. Empty results return [0 matches for ...].",
		Params: objSchema(map[string]any{
			"pattern":          strP("Go/RE2 regular expression (e.g. \"func register[A-Z]\\\\w+\"), or literal text when literal=true"),
			"path":             strP("File or directory to search (default project root, e.g. \"internal/tools\")"),
			"include":          strP("Glob filter on filename or relative path (e.g. \"*.go\", \"internal/**/*.go\")"),
			"literal":          map[string]any{"type": "boolean", "description": "Treat pattern as literal text instead of regex (default false)"},
			"case_insensitive": map[string]any{"type": "boolean", "description": "Enable case-insensitive matching; also triggered by (?i) prefix (default false)"},
			"output_mode":      map[string]any{"type": "string", "enum": []any{"content", "files", "count"}, "description": "Output format: \"content\" (default, matching lines), \"files\" (matching paths), or \"count\" (total match count)"},
			"head_limit":       map[string]any{"type": "integer", "description": "Maximum matching lines or files to display (default 200, e.g. 50)"},
			"context":          map[string]any{"type": "integer", "description": "Lines of context before and after each match, 0..50, like grep -C (default 0; alias: C)"},
			"before_context":   map[string]any{"type": "integer", "description": "Lines of context before each match, 0..50, like grep -B (default 0; aliases: before, B)"},
			"after_context":    map[string]any{"type": "integer", "description": "Lines of context after each match, 0..50, like grep -A (default 0; aliases: after, A)"},
			"include_ignored":  map[string]any{"type": "boolean", "description": "Include Git-ignored and dependency folders; .git remains excluded (default false)"},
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
		mode := argStr(args, "output_mode")
		if mode == "" {
			mode = "content"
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
			return Result{IsErr: true, Output: statErr.Error()}
		}
		count, files, lines := 0, map[string]bool{}, 0
		displayFull := false
		var out strings.Builder
		var searchErr error
		if !info.IsDir() {
			if err := ctx.CheckWorkspace(root); err != nil {
				return Result{IsErr: true, Output: err.Error()}
			}
			if ctx.CanReadPath != nil && !ctx.CanReadPath(root) {
				return Result{IsErr: true, Output: "read access denied: " + root}
			}
			searchErr = scanFileContext(searchCtx, root, re, mode, &out, &count, &lines, headLimit, root, files, &displayFull, before, after)
		} else {
			searchErr = pruneWalk(searchCtx, root, func(rel string, d os.DirEntry) error {
				if d.IsDir() {
					return nil
				}
				if include != "" && !matchInclude(include, rel) {
					return nil
				}
				p := filepath.Join(root, rel)
				if ctx.CheckWorkspace(p) != nil {
					return nil
				}
				if ctx.CanReadPath != nil && !ctx.CanReadPath(p) {
					return nil
				}
				return scanFileContext(searchCtx, p, re, mode, &out, &count, &lines, headLimit, p, files, &displayFull, before, after)
			}, argBool(args, "include_ignored"))
		}
		if searchErr != nil && !walkPartial(searchErr) {
			return Result{IsErr: true, Output: out.String() + walkNote(searchErr)}
		}
		note := walkNote(searchErr)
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
			if shown < total {
				fmt.Fprintf(&out, "[showing first %d of %d matching files; narrow path/include or increase head_limit]\n", shown, total)
			}
			return Result{Output: strings.TrimSuffix(out.String(), "\n") + note}
		case "count":
			return Result{Output: fmt.Sprintf("%d matches", count) + note}
		default:
			if count == 0 {
				return Result{Output: fmt.Sprintf("[0 matches for %q]", rawPattern) + note}
			}
			if count > lines {
				fmt.Fprintf(&out, "[showing first %d of %d matching lines across %d files; narrow path/include or increase head_limit]\n", lines, count, len(files))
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

func scanFile(path string, re *regexp.Regexp, mode string, out *strings.Builder, count, lines *int, headLimit int, display string, files map[string]bool, displayFull *bool, contextLines ...int) error {
	return scanFileContext(context.Background(), path, re, mode, out, count, lines, headLimit, display, files, displayFull, contextLines...)
}

func scanFileContext(ctx context.Context, path string, re *regexp.Regexp, mode string, out *strings.Builder, count, lines *int, headLimit int, display string, files map[string]bool, displayFull *bool, contextLines ...int) error {
	data, err := readSearchFile(ctx, path)
	if err != nil {
		return err
	}
	decoded, _, err := decodeFileText(data, "auto")
	if err != nil {
		return nil // binary/unsupported text is deliberately excluded
	}
	text := strings.ReplaceAll(decoded, "\r\n", "\n")
	sourceLines := strings.Split(text, "\n")
	if sourceLines[len(sourceLines)-1] == "" {
		sourceLines = sourceLines[:len(sourceLines)-1]
	}
	before, after := 0, 0
	if len(contextLines) == 2 {
		before, after = contextLines[0], contextLines[1]
	}
	lastPrinted := -1
	for i, line := range sourceLines {
		if err := ctx.Err(); err != nil {
			return err
		}
		if re.MatchString(line) {
			*count++
			files[display] = true
			if mode == "files" {
				return nil
			}
			if *displayFull || *lines >= headLimit && i > lastPrinted {
				continue
			}
			if mode == "count" {
				continue
			}
			for j := max(lastPrinted+1, i-before); j <= min(len(sourceLines)-1, i+after); j++ {
				match := re.MatchString(sourceLines[j])
				if match && *lines >= headLimit {
					break
				}
				value := sourceLines[j]
				if len(value) > 400 {
					value = utf8Prefix(value, 400) + "…"
				}
				delimiter := ":"
				if !match {
					delimiter = "-"
				}
				rendered := fmt.Sprintf("%s%s%d%s%s\n", display, delimiter, j+1, delimiter, value)
				if out.Len()+len(rendered) > maxReadBytes {
					*displayFull = true
					break
				}
				out.WriteString(rendered)
				lastPrinted = j
				if match {
					*lines++
				}
			}
		}
	}
	return nil
}

// readSearchFile checks cancellation between bounded reads instead of letting a
// large local file keep an interrupted search busy until os.ReadFile finishes.
func readSearchFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxToolFileBytes {
		return nil, fmt.Errorf("file is %d bytes, exceeding the %d-byte safety limit; use shell commands to inspect a bounded portion", info.Size(), maxToolFileBytes)
	}
	var data []byte
	buf := make([]byte, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, readErr := f.Read(buf)
		if len(data)+n > maxToolFileBytes {
			return nil, fmt.Errorf("file exceeds the %d-byte safety limit; use shell commands to inspect a bounded portion", maxToolFileBytes)
		}
		data = append(data, buf[:n]...)
		if readErr != nil {
			if readErr == io.EOF {
				return data, ctx.Err()
			}
			return nil, readErr
		}
	}
}

func registerLs(r *Registry) {
	r.add(Def{
		Name: "ls",
		Description: "Render a directory tree with directories sorted before files and concise file sizes / trailing / dir indicators. " +
			"path defaults to the project root; depth is clamped to 1..3 (default 2). " +
			"Respects .gitignore and skips .git and common dependency directories. Capped at 1000 entries.",
		Params: objSchema(map[string]any{
			"path":   strP("Directory path, absolute or project-relative (default project root, e.g. \"internal/tools\")"),
			"depth":  map[string]any{"type": "integer", "description": "Maximum tree depth to traverse, clamped to 1..3 (default 2, e.g. 1)"},
			"ignore": strP("Comma-separated entry names to exclude (e.g. \"dist,build,tmp\")"),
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

		tree := &lsNode{isDir: true, children: map[string]*lsNode{}}
		walkErr := pruneWalkOptions(walkCtx, root, paths.WalkOptions{MaxDepth: maxDepth, ExtraSkipDirs: ignore}, func(rel string, d os.DirEntry) error {
			slashRel := filepath.ToSlash(rel)
			fullPath := filepath.Join(root, filepath.FromSlash(slashRel))
			if ctx.CheckWorkspace(fullPath) != nil {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if ctx.CanReadPath != nil && !ctx.CanReadPath(fullPath) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			parts := strings.Split(slashRel, "/")
			for _, part := range parts {
				if part == "" || part == "." || ignore[part] || skipDirs[part] {
					return nil
				}
			}
			cur := tree
			limit := min(len(parts), maxDepth)
			for i := 0; i < limit; i++ {
				part := parts[i]
				isLast := i == len(parts)-1
				isDir := !isLast || d.IsDir()
				child := cur.children[part]
				if child == nil {
					child = &lsNode{name: part, isDir: isDir, children: map[string]*lsNode{}}
					if !isDir {
						if fi, err := d.Info(); err == nil {
							child.size = fi.Size()
						}
					}
					cur.children[part] = child
				} else if isDir {
					child.isDir = true
				}
				cur = child
			}
			return nil
		})
		if walkErr != nil && !walkPartial(walkErr) {
			return Result{IsErr: true, Output: walkErr.Error()}
		}
		if walkErr == nil {
			walkErr = addEmptyDirs(walkCtx, root, "", tree, 1, maxDepth, ctx, ignore, new(int))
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

func addEmptyDirs(walkCtx context.Context, root, rel string, node *lsNode, depth, maxDepth int, ctx *Context, ignore map[string]bool, visited *int) error {
	if err := walkCtx.Err(); err != nil {
		return err
	}
	if depth > maxDepth {
		return nil
	}
	dirPath := root
	if rel != "" {
		dirPath = filepath.Join(root, filepath.FromSlash(rel))
	}
	f, err := os.Open(dirPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	for {
		if err := walkCtx.Err(); err != nil {
			return err
		}
		entries, readErr := f.ReadDir(128)
		for _, e := range entries {
			if err := walkCtx.Err(); err != nil {
				return err
			}
			*visited++
			if *visited > maxWalkEntries {
				return paths.ErrWalkBudget
			}
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if name == ".git" || ignore[name] || skipDirs[name] {
				continue
			}
			fullPath := filepath.Join(dirPath, name)
			if ctx.CheckWorkspace(fullPath) != nil {
				continue
			}
			if ctx.CanReadPath != nil && !ctx.CanReadPath(fullPath) {
				continue
			}
			childRel := name
			if rel != "" {
				childRel = rel + "/" + name
			}
			child := node.children[name]
			if child == nil {
				sub, err := os.Open(fullPath)
				if err != nil {
					continue
				}
				_, readErr := sub.Readdirnames(1)
				sub.Close()
				if readErr == io.EOF {
					node.children[name] = &lsNode{name: name, isDir: true, children: map[string]*lsNode{}}
				}
				continue
			}
			if depth < maxDepth {
				if err := addEmptyDirs(walkCtx, root, childRel, child, depth+1, maxDepth, ctx, ignore, visited); err != nil {
					return err
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				return walkCtx.Err()
			}
			return readErr
		}
	}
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
