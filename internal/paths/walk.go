package paths

import (
	"bufio"
	"context"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// DefaultSkipDirs lists generated/VCS directories always omitted by default walks.
var DefaultSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
}

// WalkOptions customize WalkProjectFiles traversal.
type WalkOptions struct {
	IncludeIgnored bool
	ExtraSkipDirs  map[string]bool
	AllowPath      func(absPath string) bool
}

// WalkProjectFiles traverses root using `git ls-files` (respecting nested
// .gitignore, negation, and excludes) when inside a git worktree, falling back
// to a directory walk that skips generated/dependency directories.
func WalkProjectFiles(root string, opts WalkOptions, fn func(rel string, d os.DirEntry) error) error {
	if !opts.IncludeIgnored {
		if handled, err := gitFileWalk(root, opts, fn); handled {
			return err
		}
	}
	var walk func(dir, rel string) error
	walk = func(dir, rel string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() {
				if name == ".git" || (!opts.IncludeIgnored && shouldSkipDir(name, opts.ExtraSkipDirs)) {
					continue
				}
				childRel := name
				if rel != "" {
					childRel = rel + "/" + name
				}
				if err := walk(filepath.Join(dir, name), childRel); err != nil {
					return err
				}
			}
			childRel := name
			if rel != "" {
				childRel = rel + "/" + name
			}
			if err := fn(childRel, e); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root, "")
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

func gitFileWalk(root string, opts WalkOptions, fn func(string, os.DirEntry) error) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "ls-files", "--cached", "--others", "--exclude-standard", "--deduplicate", "-z", "--", ".")
	cmd.Dir = root
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, nil
	}
	if err := cmd.Start(); err != nil {
		return false, nil
	}
	reader := bufio.NewReader(stdout)
	seen := false
	for {
		rel, readErr := reader.ReadString(0)
		if readErr != nil {
			waitErr := cmd.Wait()
			if readErr != io.EOF {
				return true, readErr
			}
			if waitErr != nil {
				if ctx.Err() != nil {
					return true, ctx.Err()
				}
				if seen {
					return true, waitErr
				}
				return false, nil
			}
			return true, nil
		}
		seen = true
		rel = strings.TrimSuffix(rel, "\x00")
		parts := strings.Split(filepath.ToSlash(rel), "/")
		skip := false
		for _, part := range parts[:len(parts)-1] {
			if shouldSkipDir(part, opts.ExtraSkipDirs) {
				skip = true
				break
			}
		}
		abs := filepath.Join(root, rel)
		allow := pathWithinRoot(root, abs)
		if allow && opts.AllowPath != nil {
			allow = opts.AllowPath(abs)
		}
		if skip || !allow {
			continue
		}
		info, err := os.Lstat(abs)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := fn(rel, fs.FileInfoToDirEntry(info)); err != nil {
			cancel()
			_ = cmd.Wait()
			return true, err
		}
	}
}
