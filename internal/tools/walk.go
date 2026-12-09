package tools

import (
	"bytes"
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
	"sync"
	"time"
	"unicode/utf8"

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
			return Result{IsErr: true, Output: statErr.Error()}
		}
		var litBytes []byte
		if !caseIns {
			if lp, _ := re.LiteralPrefix(); len(lp) > 0 {
				litBytes = []byte(lp)
			}
		}
		count, files, lines := 0, map[string]bool{}, 0
		displayFull := false
		earlyStopped := false
		var out strings.Builder
		var searchErr error
		if !info.IsDir() {
			if ctx.CanReadPath != nil && !ctx.CanReadPath(root) {
				return Result{IsErr: true, Output: "read access denied: " + root}
			}
			searchErr = scanFileContextPre(searchCtx, root, re, litBytes, mode, &out, &count, &lines, headLimit, root, files, &displayFull, before, after)
		} else {
			earlyStopped, searchErr = grepDirectory(ctx, searchCtx, grepDirOpts{
				root:           root,
				include:        include,
				includeIgnored: argBool(args, "include_ignored"),
				re:             re,
				litBytes:       litBytes,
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

func scanFile(path string, re *regexp.Regexp, mode string, out *strings.Builder, count, lines *int, headLimit int, display string, files map[string]bool, displayFull *bool, contextLines ...int) error {
	return scanFileContext(context.Background(), path, re, mode, out, count, lines, headLimit, display, files, displayFull, contextLines...)
}

type fileMatchResult struct {
	matched     bool
	sourceLines []string
	lineMatches []bool
	matchCount  int
	err         error
}

// scanFileForGrep reads path and pre-filters raw UTF-8 bytes before decoding,
// CRLF normalization, or line splitting so non-matching files incur near-zero
// allocation overhead.
func scanFileForGrep(ctx context.Context, path string, re *regexp.Regexp, litBytes []byte, mode string) fileMatchResult {
	data, err := readSearchFile(ctx, path)
	if err != nil {
		return fileMatchResult{err: err}
	}
	if len(data) == 0 {
		return fileMatchResult{}
	}

	var text string
	if !bytes.HasPrefix(data, []byte{0xff, 0xfe}) && !bytes.HasPrefix(data, []byte{0xfe, 0xff}) && !isBinary(data) && utf8.Valid(data) {
		raw := data
		if bytes.HasPrefix(raw, []byte{0xef, 0xbb, 0xbf}) {
			raw = raw[3:]
		}
		// Raw-byte pre-filter: skip decoding/splitting completely on non-matches.
		if len(litBytes) > 0 && !bytes.Contains(raw, litBytes) {
			return fileMatchResult{}
		}
		if !re.Match(raw) {
			return fileMatchResult{}
		}
		if hasForbiddenControl(raw) {
			return fileMatchResult{}
		}
		text = string(raw)
	} else {
		decoded, _, derr := decodeFileText(data, "auto")
		if derr != nil {
			return fileMatchResult{} // binary/unsupported text is deliberately excluded
		}
		if len(litBytes) > 0 && !strings.Contains(decoded, string(litBytes)) {
			return fileMatchResult{}
		}
		if !re.MatchString(decoded) {
			return fileMatchResult{}
		}
		text = decoded
	}

	if strings.Contains(text, "\r\n") {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	sourceLines := strings.Split(text, "\n")
	if len(sourceLines) > 0 && sourceLines[len(sourceLines)-1] == "" {
		sourceLines = sourceLines[:len(sourceLines)-1]
	}

	if mode == "files" {
		for _, line := range sourceLines {
			if err := ctx.Err(); err != nil {
				return fileMatchResult{err: err}
			}
			if re.MatchString(line) {
				return fileMatchResult{matched: true}
			}
		}
		return fileMatchResult{}
	}
	if mode == "count" {
		mc := 0
		for _, line := range sourceLines {
			if err := ctx.Err(); err != nil {
				return fileMatchResult{err: err}
			}
			if re.MatchString(line) {
				mc++
			}
		}
		return fileMatchResult{matched: mc > 0, matchCount: mc}
	}

	// Evaluate single-line matches once on the worker goroutine so the
	// consumer does not re-run regex matching for matches or context windows.
	lineMatches := make([]bool, len(sourceLines))
	hasMatch := false
	for i, line := range sourceLines {
		if err := ctx.Err(); err != nil {
			return fileMatchResult{err: err}
		}
		if re.MatchString(line) {
			lineMatches[i] = true
			hasMatch = true
		}
	}
	if !hasMatch {
		return fileMatchResult{}
	}
	return fileMatchResult{matched: true, sourceLines: sourceLines, lineMatches: lineMatches}
}

func applyFileMatchResult(display string, res fileMatchResult, re *regexp.Regexp, mode string, out *strings.Builder, count, lines *int, headLimit int, files map[string]bool, displayFull *bool, before, after int) {
	if mode == "files" {
		*count++
		files[display] = true
		return
	}
	if mode == "count" {
		*count += res.matchCount
		files[display] = true
		return
	}
	hasPrecomputed := len(res.lineMatches) == len(res.sourceLines)
	isMatch := func(idx int) bool {
		if hasPrecomputed {
			return res.lineMatches[idx]
		}
		return re.MatchString(res.sourceLines[idx])
	}
	lastPrinted := -1
	for i := range res.sourceLines {
		if isMatch(i) {
			*count++
			files[display] = true
			if *displayFull || *lines >= headLimit && i > lastPrinted {
				continue
			}
			for j := max(lastPrinted+1, i-before); j <= min(len(res.sourceLines)-1, i+after); j++ {
				match := isMatch(j)
				if match && *lines >= headLimit {
					break
				}
				value := res.sourceLines[j]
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
}

func scanFileContext(ctx context.Context, path string, re *regexp.Regexp, mode string, out *strings.Builder, count, lines *int, headLimit int, display string, files map[string]bool, displayFull *bool, contextLines ...int) error {
	return scanFileContextPre(ctx, path, re, nil, mode, out, count, lines, headLimit, display, files, displayFull, contextLines...)
}

func scanFileContextPre(ctx context.Context, path string, re *regexp.Regexp, litBytes []byte, mode string, out *strings.Builder, count, lines *int, headLimit int, display string, files map[string]bool, displayFull *bool, contextLines ...int) error {
	res := scanFileForGrep(ctx, path, re, litBytes, mode)
	if res.err != nil {
		return res.err
	}
	if !res.matched {
		return nil
	}
	before, after := 0, 0
	if len(contextLines) == 2 {
		before, after = contextLines[0], contextLines[1]
	}
	applyFileMatchResult(display, res, re, mode, out, count, lines, headLimit, files, displayFull, before, after)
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
	if size := info.Size(); size > 0 && size <= maxToolFileBytes {
		data = make([]byte, 0, int(size))
	}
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

type grepDirOpts struct {
	root           string
	include        string
	includeIgnored bool
	re             *regexp.Regexp
	litBytes       []byte
	mode           string
	headLimit      int
	before         int
	after          int
}

func grepDirectory(
	ctx *Context,
	searchCtx context.Context,
	opts grepDirOpts,
	out *strings.Builder,
	count *int,
	lines *int,
	files map[string]bool,
	displayFull *bool,
) (bool, error) {
	includePattern := ""
	if opts.include != "" {
		inc := filepath.ToSlash(opts.include)
		if strings.Contains(inc, "/") {
			includePattern = inc
		} else {
			includePattern = "**/" + inc
		}
	}
	// Bounded parallel file scanning preserving deterministic walk order.
	// Early-stop ceilings (for non-count modes) keep exact totals up to
	// 1000 matching lines / 500 matching files while stopping huge-repo
	// walks promptly once display limits are well exceeded.
	earlyLineCap := max(opts.headLimit*2+250, 1000)
	earlyFileCap := max(opts.headLimit+100, 500)
	workers := min(8, max(2, runtime.NumCPU()))

	batchCtx, cancelBatch := context.WithCancel(searchCtx)
	defer cancelBatch()

	type scanFuture struct {
		path string
		done chan struct{}
		res  fileMatchResult
	}
	sem := make(chan struct{}, workers)
	queue := make(chan *scanFuture, workers*4)
	var scanWG sync.WaitGroup

	earlyStopped := false
	consumeDone := make(chan struct{})
	var consumeErr error
	go func() {
		defer close(consumeDone)
		for fut := range queue {
			<-fut.done
			if earlyStopped {
				continue
			}
			if fut.res.err != nil {
				if errors.Is(fut.res.err, fs.ErrPermission) || errors.Is(fut.res.err, fs.ErrNotExist) {
					continue
				}
				if consumeErr == nil {
					consumeErr = fut.res.err
				}
				cancelBatch()
				continue
			}
			if !fut.res.matched {
				continue
			}
			applyFileMatchResult(fut.path, fut.res, opts.re, opts.mode, out, count, lines, opts.headLimit, files, displayFull, opts.before, opts.after)
			if opts.mode == "files" && len(files) >= earlyFileCap {
				earlyStopped = true
				cancelBatch()
			} else if opts.mode == "content" && (*lines >= opts.headLimit || *displayFull) && *count >= earlyLineCap {
				earlyStopped = true
				cancelBatch()
			}
		}
	}()

	searchErr := ctx.walker().Walk(batchCtx, paths.WalkRequest{
		Root:           opts.root,
		Policy:         ctx.compilePathPolicy(),
		Pattern:        includePattern,
		IncludeIgnored: opts.includeIgnored,
		MaxEntries:     maxWalkEntries,
	}, func(e paths.WalkEntry) error {
		if e.DirEntry.IsDir() {
			return nil
		}
		if opts.include != "" && !matchInclude(opts.include, e.Rel) {
			return nil
		}
		fut := &scanFuture{path: e.Abs, done: make(chan struct{})}
		select {
		case queue <- fut:
		case <-batchCtx.Done():
			return batchCtx.Err()
		}
		select {
		case sem <- struct{}{}:
			scanWG.Add(1)
			go func(f *scanFuture) {
				defer scanWG.Done()
				defer func() { <-sem }()
				defer close(f.done)
				f.res = scanFileForGrep(batchCtx, f.path, opts.re, opts.litBytes, opts.mode)
			}(fut)
		case <-batchCtx.Done():
			close(fut.done)
			return batchCtx.Err()
		}
		return nil
	})
	close(queue)
	scanWG.Wait()
	<-consumeDone
	if earlyStopped && errors.Is(searchErr, context.Canceled) && searchCtx.Err() == nil {
		searchErr = nil
	}
	if consumeErr != nil && searchErr == nil {
		searchErr = consumeErr
	}
	return earlyStopped, searchErr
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
