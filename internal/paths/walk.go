package paths

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// gitWalkTimeout bounds one `git ls-files` enumeration.
const gitWalkTimeout = 10 * time.Second

// DefaultSkipDirs lists generated/VCS directories always omitted by default walks.
var DefaultSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	// Windows profile debris: never project source, and walking it turns a
	// glob in a home directory into a multi-minute stall.
	"AppData":                   true,
	"$RECYCLE.BIN":              true,
	"System Volume Information": true,
}

// ErrWalkBudget reports that a walk stopped because it exceeded the entry
// budget. Partial results are still returned.
var ErrWalkBudget = errors.New("walk stopped early: traversal budget exhausted")

// WalkOptions customize WalkProjectFiles traversal.
type WalkOptions struct {
	IncludeIgnored bool
	ExtraSkipDirs  map[string]bool
	AllowPath      func(absPath string) bool
	// Context cancels the walk; nil means no cancellation.
	Context context.Context
	// MaxEntries bounds how many paths are visited before ErrWalkBudget.
	// Zero means unlimited.
	MaxEntries int
	// MaxDepth limits visible paths relative to root (immediate children are
	// depth 1). Zero means unlimited. Directories are visited before children.
	MaxDepth int
}

// WalkProjectFiles traverses root using `git ls-files` (respecting nested
// .gitignore, negation, and excludes) when inside a git worktree, falling back
// to a directory walk that skips generated/dependency directories.
func WalkProjectFiles(root string, opts WalkOptions, fn func(rel string, d os.DirEntry) error) error {
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !opts.IncludeIgnored {
		if handled, err := gitFileWalk(ctx, root, opts, fn); handled {
			return err
		}
	}
	visited := 0
	budgeted := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		visited++
		if opts.MaxEntries > 0 && visited > opts.MaxEntries {
			return ErrWalkBudget
		}
		return nil
	}
	var walk func(dir, rel string, depth int) error
	walk = func(dir, rel string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := os.Open(dir)
		if err != nil {
			return err
		}
		defer f.Close()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			entries, readErr := f.ReadDir(128)
			for _, e := range entries {
				if err := budgeted(); err != nil {
					return err
				}
				name := e.Name()
				if e.IsDir() && (name == ".git" || (!opts.IncludeIgnored && shouldSkipDir(name, opts.ExtraSkipDirs))) {
					continue
				}
				childRel := name
				if rel != "" {
					childRel = rel + "/" + name
				}
				childPath := filepath.Join(dir, name)
				if opts.AllowPath != nil && !opts.AllowPath(childPath) {
					continue
				}
				if err := fn(childRel, e); err != nil {
					if err == fs.SkipDir && e.IsDir() {
						continue
					}
					return err
				}
				if e.IsDir() && (opts.MaxDepth <= 0 || depth+1 < opts.MaxDepth) {
					if err := walk(childPath, childRel, depth+1); err != nil {
						return err
					}
				}
			}
			if readErr != nil {
				if readErr == io.EOF {
					return ctx.Err()
				}
				return readErr
			}
		}
	}
	return walk(root, "", 0)
}

func shouldSkipDir(name string, extra map[string]bool) bool {
	return DefaultSkipDirs[name] || extra[name]
}

func pathWithinRoot(root, cand string) bool {
	absRoot, err1 := filepath.Abs(root)
	absCand, err2 := filepath.Abs(cand)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absCand)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func gitFileWalk(ctx context.Context, root string, opts WalkOptions, fn func(string, os.DirEntry) error) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, gitWalkTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "ls-files", "--cached", "--others", "--exclude-standard", "--deduplicate", "-z", "--", ".")
	cmd.Dir = root
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, nil
	}
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		return false, nil
	}
	reader := bufio.NewReader(stdout)
	seen := false
	visited := 0
	visibleDirs := map[string]bool{}
	prunedDirs := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			cancel()
			_ = cmd.Wait()
			return true, err
		}
		rel, readErr := reader.ReadString(0)
		if readErr != nil {
			waitErr := cmd.Wait()
			if ctx.Err() != nil {
				return true, ctx.Err()
			}
			if readErr != io.EOF {
				return true, readErr
			}
			if waitErr != nil {
				if seen {
					return true, waitErr
				}
				return false, nil
			}
			return true, nil
		}
		seen = true
		visited++
		if opts.MaxEntries > 0 && visited > opts.MaxEntries {
			cancel()
			_ = cmd.Wait()
			return true, ErrWalkBudget
		}
		rel = strings.TrimSuffix(rel, "\x00")
		parts := strings.Split(filepath.ToSlash(rel), "/")
		skip := false
		for _, part := range parts[:len(parts)-1] {
			if shouldSkipDir(part, opts.ExtraSkipDirs) {
				skip = true
				break
			}
		}
		for i := 1; !skip && i < len(parts); i++ {
			skip = prunedDirs[strings.Join(parts[:i], "/")]
		}
		if skip {
			continue
		}
		if opts.MaxDepth > 0 && len(parts) > opts.MaxDepth {
			rel = filepath.Join(parts[:opts.MaxDepth]...)
			if visibleDirs[rel] {
				continue
			}
			visibleDirs[rel] = true
		}
		abs := filepath.Join(root, rel)
		allow := pathWithinRoot(root, abs)
		if allow && opts.AllowPath != nil {
			allow = opts.AllowPath(abs)
		}
		if !allow {
			continue
		}
		info, err := os.Lstat(abs)
		if err != nil || (!info.Mode().IsRegular() && !info.IsDir()) {
			continue
		}
		if err := fn(rel, fs.FileInfoToDirEntry(info)); err != nil {
			if err == fs.SkipDir && info.IsDir() {
				prunedDirs[filepath.ToSlash(rel)] = true
				continue
			}
			cancel()
			_ = cmd.Wait()
			return true, err
		}
	}
}
