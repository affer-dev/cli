package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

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
		var matches []string
		err := pruneWalk(base, func(rel string, d os.DirEntry) error {
			if d.IsDir() {
				return nil
			}
			if ctx.CheckWorkspace(filepath.Join(base, rel)) != nil {
				return nil
			}
			if ctx.CanReadPath != nil && !ctx.CanReadPath(filepath.Join(base, rel)) {
				return nil
			}
			slashRel := filepath.ToSlash(rel)
			ok, _ := doublestar.Match(pattern, slashRel)
			if ok {
				matches = append(matches, filepath.ToSlash(filepath.Join(base, filepath.FromSlash(slashRel))))
			}
			return nil
		}, argBool(args, "include_ignored"))
		if err != nil {
			return Result{IsErr: true, Output: strings.Join(matches, "\n") + "\nSearch incomplete: " + err.Error()}
		}
		sort.Strings(matches)
		note := ""
		if len(matches) > 100 {
			note = fmt.Sprintf("\n[showing first 100 of %d matches; narrow pattern or path to see more]", len(matches))
			matches = matches[:100]
		}
		return Result{Output: strings.Join(matches, "\n") + note}
	})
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
func pruneWalk(root string, fn func(p string, d os.DirEntry) error, includeIgnored ...bool) error {
	all := len(includeIgnored) > 0 && includeIgnored[0]
	return paths.WalkProjectFiles(root, paths.WalkOptions{IncludeIgnored: all}, fn)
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
		if !info.IsDir() {
			if err := ctx.CheckWorkspace(root); err != nil {
				return Result{IsErr: true, Output: err.Error()}
			}
			if ctx.CanReadPath != nil && !ctx.CanReadPath(root) {
				return Result{IsErr: true, Output: "read access denied: " + root}
			}
			if err := scanFile(root, re, mode, &out, &count, &lines, headLimit, root, files, &displayFull, before, after); err != nil {
				return Result{IsErr: true, Output: "Search incomplete: " + err.Error()}
			}
		} else {
			walkErr := pruneWalk(root, func(rel string, d os.DirEntry) error {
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
				return scanFile(p, re, mode, &out, &count, &lines, headLimit, p, files, &displayFull, before, after)
			}, argBool(args, "include_ignored"))
			if walkErr != nil {
				return Result{IsErr: true, Output: out.String() + "\nSearch incomplete: " + walkErr.Error()}
			}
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
				return Result{Output: fmt.Sprintf("[0 matches for %q]", rawPattern)}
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
			return Result{Output: strings.TrimSuffix(out.String(), "\n")}
		case "count":
			return Result{Output: fmt.Sprintf("%d matches", count)}
		default:
			if count == 0 {
				return Result{Output: fmt.Sprintf("[0 matches for %q]", rawPattern)}
			}
			if count > lines {
				fmt.Fprintf(&out, "[showing first %d of %d matching lines across %d files; narrow path/include or increase head_limit]\n", lines, count, len(files))
			}
			return Result{Output: out.String()}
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
	data, err := readFileBounded(path, maxToolFileBytes)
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
		walkErr := pruneWalk(root, func(rel string, d os.DirEntry) error {
			slashRel := filepath.ToSlash(rel)
			fullPath := filepath.Join(root, filepath.FromSlash(slashRel))
			if ctx.CheckWorkspace(fullPath) != nil {
				return nil
			}
			if ctx.CanReadPath != nil && !ctx.CanReadPath(fullPath) {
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
		if walkErr != nil {
			return Result{IsErr: true, Output: walkErr.Error()}
		}
		addEmptyDirs(root, "", tree, 1, maxDepth, ctx, ignore)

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
			return Result{Output: "(empty)"}
		}
		return Result{Output: b.String()}
	})
}

type lsNode struct {
	name     string
	isDir    bool
	size     int64
	children map[string]*lsNode
}

func addEmptyDirs(root, rel string, node *lsNode, depth, maxDepth int, ctx *Context, ignore map[string]bool) {
	if depth > maxDepth {
		return
	}
	dirPath := root
	if rel != "" {
		dirPath = filepath.Join(root, filepath.FromSlash(rel))
	}
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return
	}
	for _, e := range entries {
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
			if sub, err := os.ReadDir(fullPath); err == nil && len(sub) == 0 {
				node.children[name] = &lsNode{name: name, isDir: true, children: map[string]*lsNode{}}
			}
			continue
		}
		if depth < maxDepth {
			addEmptyDirs(root, childRel, child, depth+1, maxDepth, ctx, ignore)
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
