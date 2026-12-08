package paths

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"
)

// gitWalkTimeout bounds one `git ls-files` or `git check-ignore` invocation.
const gitWalkTimeout = 10 * time.Second

// DefaultSkipDirs lists generated, VCS, and $HOME profile/cache directories
// always omitted by default walks (unless IncludeIgnored is true).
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
	// POSIX / macOS $HOME profile & package cache debris.
	"Library": true,
	".Trash":  true,
	".cache":  true,
	".cargo":  true,
	".rustup": true,
	".npm":    true,
	".gradle": true,
	".m2":     true,
	".docker": true,
}

// ErrWalkBudget reports that a walk stopped because it exceeded the entry
// budget. Partial results are still returned.
var ErrWalkBudget = errors.New("walk stopped early: traversal budget exhausted")

// ErrWalkMatchCap reports that a walk stopped early after reaching MaxMatches.
// Partial results collected in deterministic order are still returned.
var ErrWalkMatchCap = errors.New("walk stopped early: match cap reached")

// WalkEntry represents one accepted file or directory emitted by a WorkspaceWalker.
type WalkEntry struct {
	Rel      string
	Abs      string
	DirEntry os.DirEntry
	Depth    int
}

// WalkFunc receives accepted entries in deterministic lexicographical order.
type WalkFunc func(entry WalkEntry) error

// WalkRequest configures a single WorkspaceWalker.Walk traversal.
type WalkRequest struct {
	Root             string
	Policy           *PathPolicy
	Pattern          string // optional doublestar pattern matched before stat/symlink resolution
	IncludeIgnored   bool
	ExtraSkipDirs    map[string]bool
	MaxDepth         int  // 0 = unlimited
	MaxEntries       int  // 0 = unlimited; returns ErrWalkBudget
	MaxMatches       int  // 0 = unlimited; returns ErrWalkMatchCap
	IncludeEmptyDirs bool // emit empty directories in a single pass (used by ls)
	Workers          int  // 0 = auto parallel ReadDir; 1 = sequential
}

// WorkspaceWalker traverses a workspace root with compiled path policy,
// git-ignore awareness, $HOME safety skips, parallel directory reads, and
// early-exit caps.
type WorkspaceWalker interface {
	Walk(ctx context.Context, req WalkRequest, fn WalkFunc) error
}

// OSWalker is the host-OS implementation of WorkspaceWalker.
type OSWalker struct{}

var defaultWalker WorkspaceWalker = OSWalker{}

// DefaultWalker returns the shared OS-backed WorkspaceWalker.
func DefaultWalker() WorkspaceWalker { return defaultWalker }

// WalkOptions customize legacy WalkProjectFiles traversal.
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

// WalkProjectFiles traverses root using the default WorkspaceWalker.
func WalkProjectFiles(root string, opts WalkOptions, fn func(rel string, d os.DirEntry) error) error {
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}
	var policy *PathPolicy
	if opts.AllowPath != nil {
		policy = CompilePathPolicy(PathPolicyConfig{FallbackCheck: opts.AllowPath})
	}
	return defaultWalker.Walk(ctx, WalkRequest{
		Root:           root,
		Policy:         policy,
		IncludeIgnored: opts.IncludeIgnored,
		ExtraSkipDirs:  opts.ExtraSkipDirs,
		MaxDepth:       opts.MaxDepth,
		MaxEntries:     opts.MaxEntries,
	}, func(e WalkEntry) error {
		return fn(e.Rel, e.DirEntry)
	})
}

// Walk executes a single traversal according to req.
func (OSWalker) Walk(ctx context.Context, req WalkRequest, fn WalkFunc) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if req.Policy != nil && !req.Policy.AllowRoot(req.Root) {
		return fmt.Errorf("path %q escapes the workspace root %q", req.Root, req.Policy.Root())
	}
	if req.Pattern != "" {
		if _, err := doublestar.Match(req.Pattern, ""); err != nil {
			return fmt.Errorf("invalid glob pattern: %w", err)
		}
	}

	inGit := !req.IncludeIgnored && hasGitWorktree(req.Root)
	if inGit && !req.IncludeEmptyDirs {
		if handled, err := gitFileWalk(ctx, req, fn); handled {
			return err
		}
	}
	return parallelDirWalk(ctx, req, inGit && req.IncludeEmptyDirs, fn)
}

func shouldSkipDir(name string, extra map[string]bool) bool {
	return DefaultSkipDirs[name] || extra[name]
}

// hasGitWorktree checks in pure Go (no subprocess) whether root sits inside a
// Git worktree by walking upward for a .git directory or file.
func hasGitWorktree(root string) bool {
	dir, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

type readDirResult struct {
	entries []os.DirEntry
	err     error
}

type readDirFuture struct {
	done chan struct{}
	res  readDirResult
}

type prefetchPool struct {
	ctx  context.Context
	sem  chan struct{}
	wg   sync.WaitGroup
	conc bool
}

func newPrefetchPool(ctx context.Context, workers int) *prefetchPool {
	if workers <= 0 {
		workers = runtime.NumCPU()
		if workers < 2 {
			workers = 2
		}
		if workers > 8 {
			workers = 8
		}
	}
	return &prefetchPool{
		ctx:  ctx,
		sem:  make(chan struct{}, workers),
		conc: workers > 1,
	}
}

func (p *prefetchPool) schedule(dir string) *readDirFuture {
	f := &readDirFuture{done: make(chan struct{})}
	if !p.conc {
		f.res.entries, f.res.err = os.ReadDir(dir)
		close(f.done)
		return f
	}
	select {
	case p.sem <- struct{}{}:
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			defer func() { <-p.sem }()
			defer close(f.done)
			if p.ctx.Err() != nil {
				f.res.err = p.ctx.Err()
				return
			}
			// os.ReadDir reads and closes the directory FD immediately,
			// returning entries sorted lexicographically by filename.
			f.res.entries, f.res.err = os.ReadDir(dir)
		}()
	default:
		// Worker slots saturated: read synchronously on caller without blocking
		// or accumulating unbounded goroutines.
		if p.ctx.Err() != nil {
			f.res.err = p.ctx.Err()
		} else {
			f.res.entries, f.res.err = os.ReadDir(dir)
		}
		close(f.done)
	}
	return f
}

func (p *prefetchPool) wait() { p.wg.Wait() }

// parallelDirWalk traverses req.Root with parallel os.ReadDir prefetching and
// a single deterministic lexicographical consumer.
func parallelDirWalk(ctx context.Context, req WalkRequest, filterGitIgnore bool, fn WalkFunc) error {
	walkCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	pool := newPrefetchPool(walkCtx, req.Workers)
	defer pool.wait()

	visited := 0
	matches := 0

	budgeted := func() error {
		if err := walkCtx.Err(); err != nil {
			return err
		}
		visited++
		if req.MaxEntries > 0 && visited > req.MaxEntries {
			cancel()
			return ErrWalkBudget
		}
		return nil
	}

	var walkDir func(dir, rel string, depth int, fut *readDirFuture) error
	walkDir = func(dir, rel string, depth int, fut *readDirFuture) error {
		if err := walkCtx.Err(); err != nil {
			return err
		}
		var entries []os.DirEntry
		var readErr error
		if fut != nil {
			<-fut.done
			entries, readErr = fut.res.entries, fut.res.err
		} else {
			entries, readErr = os.ReadDir(dir)
		}
		if readErr != nil {
			// Skip unreadable subdirectories (EACCES) or vanishing entries mid-walk
			// instead of aborting the whole traversal; only fail on the walk root.
			if depth > 0 && (errors.Is(readErr, fs.ErrPermission) || errors.Is(readErr, fs.ErrNotExist)) {
				return nil
			}
			return readErr
		}

		var ignored map[string]bool
		if filterGitIgnore && len(entries) > 0 {
			ignored = gitCheckIgnored(walkCtx, req.Root, rel, entries)
		}

		// First pass: determine which child directories will be descended into
		// and schedule parallel ReadDir prefetches for them immediately.
		type pendingDir struct {
			idx int
			fut *readDirFuture
		}
		var prefetched map[int]*readDirFuture
		canDescend := req.MaxDepth <= 0 || depth+1 < req.MaxDepth
		if canDescend && pool.conc && req.MaxEntries == 0 && req.MaxMatches == 0 {
			prefetched = make(map[int]*readDirFuture)
			for i, e := range entries {
				if !e.IsDir() {
					continue
				}
				name := e.Name()
				if name == ".git" || (!req.IncludeIgnored && shouldSkipDir(name, req.ExtraSkipDirs)) {
					continue
				}
				childRel := name
				if rel != "" {
					childRel = rel + "/" + name
				}
				if ignored[childRel] {
					continue
				}
				childAbs := filepath.Join(dir, name)
				isSym := e.Type()&fs.ModeSymlink != 0
				if req.Policy != nil && !req.Policy.AllowDir(childAbs, childRel, isSym) {
					continue
				}
				prefetched[i] = pool.schedule(childAbs)
			}
		}

		// Second pass: visit entries in exact sorted lexicographical order.
		var batchPrefetch []pendingDir
		if canDescend && pool.conc && prefetched == nil {
			// When MaxEntries or MaxMatches is active, prefetch a small lookahead
			// window of child dirs so we get parallelism without over-reading.
			const lookahead = 4
			for i, e := range entries {
				if len(batchPrefetch) >= lookahead {
					break
				}
				if !e.IsDir() {
					continue
				}
				name := e.Name()
				if name == ".git" || (!req.IncludeIgnored && shouldSkipDir(name, req.ExtraSkipDirs)) {
					continue
				}
				childRel := name
				if rel != "" {
					childRel = rel + "/" + name
				}
				if ignored[childRel] {
					continue
				}
				childAbs := filepath.Join(dir, name)
				isSym := e.Type()&fs.ModeSymlink != 0
				if req.Policy != nil && !req.Policy.AllowDir(childAbs, childRel, isSym) {
					continue
				}
				batchPrefetch = append(batchPrefetch, pendingDir{idx: i, fut: pool.schedule(childAbs)})
			}
			if len(batchPrefetch) > 0 {
				prefetched = make(map[int]*readDirFuture, len(batchPrefetch))
				for _, pd := range batchPrefetch {
					prefetched[pd.idx] = pd.fut
				}
			}
		}

		for i, e := range entries {
			if err := budgeted(); err != nil {
				return err
			}
			name := e.Name()
			isDir := e.IsDir()
			if isDir && (name == ".git" || (!req.IncludeIgnored && shouldSkipDir(name, req.ExtraSkipDirs))) {
				continue
			}
			childRel := name
			if rel != "" {
				childRel = rel + "/" + name
			}
			if ignored[childRel] {
				continue
			}
			childAbs := filepath.Join(dir, name)
			isSym := e.Type()&fs.ModeSymlink != 0

			if isDir {
				// At MaxDepth with a file Pattern, directories are neither emitted nor descended.
				if req.Pattern != "" && !canDescend {
					continue
				}
				if req.Policy != nil && !req.Policy.AllowDir(childAbs, childRel, isSym) {
					continue
				}
				// When Pattern is set (e.g. glob), only files match the pattern;
				// descend without emitting directories to fn.
				if req.Pattern == "" {
					if err := fn(WalkEntry{Rel: childRel, Abs: childAbs, DirEntry: e, Depth: depth + 1}); err != nil {
						if err == fs.SkipDir {
							continue
						}
						cancel()
						return err
					}
					if req.MaxMatches > 0 {
						matches++
						if matches >= req.MaxMatches {
							cancel()
							return ErrWalkMatchCap
						}
					}
				}
				if canDescend {
					if err := walkDir(childAbs, childRel, depth+1, prefetched[i]); err != nil {
						return err
					}
				}
				continue
			}

			// File entry: match Pattern BEFORE stat/symlink/policy resolution.
			if req.Pattern != "" {
				ok, _ := doublestar.Match(req.Pattern, childRel)
				if !ok {
					continue
				}
			}
			if req.Policy != nil && !req.Policy.AllowFile(childAbs, childRel, isSym) {
				continue
			}
			if err := fn(WalkEntry{Rel: childRel, Abs: childAbs, DirEntry: e, Depth: depth + 1}); err != nil {
				cancel()
				return err
			}
			if req.MaxMatches > 0 {
				matches++
				if matches >= req.MaxMatches {
					cancel()
					return ErrWalkMatchCap
				}
			}
		}
		return walkCtx.Err()
	}

	return walkDir(req.Root, "", 0, nil)
}

// gitCheckIgnored runs a single batched `git check-ignore --stdin -z` for one
// directory's immediate entries so `ls` respects nested .gitignore rules in a
// single pass without a full-repo `git ls-files` + `addEmptyDirs` double-walk.
func gitCheckIgnored(ctx context.Context, root, parentRel string, entries []os.DirEntry) map[string]bool {
	gctx, cancel := context.WithTimeout(ctx, gitWalkTimeout)
	defer cancel()
	var stdin bytes.Buffer
	for _, e := range entries {
		rel := e.Name()
		if parentRel != "" {
			rel = parentRel + "/" + rel
		}
		stdin.WriteString(rel)
		if e.IsDir() {
			stdin.WriteByte('/')
		}
		stdin.WriteByte(0)
	}
	cmd := exec.CommandContext(gctx, "git", "check-ignore", "--stdin", "-z")
	cmd.Dir = root
	cmd.Stdin = &stdin
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return nil
	}
	ignored := make(map[string]bool)
	for _, raw := range bytes.Split(out, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		s := strings.TrimSuffix(filepath.ToSlash(string(raw)), "/")
		ignored[s] = true
	}
	return ignored
}

func gitFileWalk(ctx context.Context, req WalkRequest, fn WalkFunc) (bool, error) {
	gctx, cancel := context.WithTimeout(ctx, gitWalkTimeout)
	defer cancel()
	cmd := exec.CommandContext(gctx, "git", "ls-files", "--cached", "--others", "--exclude-standard", "--deduplicate", "-z", "--", ".")
	cmd.Dir = req.Root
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
	reader := bufio.NewReaderSize(stdout, 64*1024)
	seen := false
	visited := 0
	matches := 0
	visibleDirs := map[string]bool{}
	allowedDirs := map[string]bool{}
	prunedDirs := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			cancel()
			_ = cmd.Wait()
			return true, err
		}
		rawRel, readErr := reader.ReadString(0)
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
		if req.MaxEntries > 0 && visited > req.MaxEntries {
			cancel()
			_ = cmd.Wait()
			return true, ErrWalkBudget
		}
		rel := strings.TrimSuffix(rawRel, "\x00")
		slashRel := filepath.ToSlash(rel)
		if slashRel == "" || slashRel == ".." || strings.HasPrefix(slashRel, "../") || filepath.IsAbs(rel) {
			continue
		}
		parts := strings.Split(slashRel, "/")
		skip := false
		for _, part := range parts[:len(parts)-1] {
			if shouldSkipDir(part, req.ExtraSkipDirs) {
				skip = true
				break
			}
		}
		for i := 1; !skip && i < len(parts); i++ {
			dirRel := strings.Join(parts[:i], "/")
			if prunedDirs[dirRel] {
				skip = true
				break
			}
			if req.Policy != nil && !allowedDirs[dirRel] {
				dirAbs := filepath.Join(req.Root, filepath.FromSlash(dirRel))
				if !req.Policy.AllowDir(dirAbs, dirRel, false) {
					prunedDirs[dirRel] = true
					skip = true
					break
				}
				allowedDirs[dirRel] = true
			}
		}
		if skip {
			continue
		}

		isTruncatedDir := false
		if req.MaxDepth > 0 && len(parts) > req.MaxDepth {
			slashRel = strings.Join(parts[:req.MaxDepth], "/")
			if visibleDirs[slashRel] {
				continue
			}
			visibleDirs[slashRel] = true
			isTruncatedDir = true
		}

		// Match Pattern BEFORE any os.Lstat or Policy.AllowFile call.
		if req.Pattern != "" {
			if isTruncatedDir {
				continue
			}
			ok, _ := doublestar.Match(req.Pattern, slashRel)
			if !ok {
				continue
			}
		}

		abs := filepath.Join(req.Root, filepath.FromSlash(slashRel))
		info, lerr := os.Lstat(abs)
		if lerr != nil {
			continue
		}
		isSym := info.Mode()&os.ModeSymlink != 0
		if !isSym && !info.Mode().IsRegular() && !info.IsDir() {
			continue
		}
		if info.IsDir() {
			if req.Policy != nil && !req.Policy.AllowDir(abs, slashRel, isSym) {
				prunedDirs[slashRel] = true
				continue
			}
		} else {
			if req.Policy != nil && !req.Policy.AllowFile(abs, slashRel, isSym) {
				continue
			}
		}
		if err := fn(WalkEntry{Rel: slashRel, Abs: abs, DirEntry: fs.FileInfoToDirEntry(info), Depth: len(parts)}); err != nil {
			if err == fs.SkipDir && info.IsDir() {
				prunedDirs[slashRel] = true
				continue
			}
			cancel()
			_ = cmd.Wait()
			return true, err
		}
		if req.MaxMatches > 0 {
			matches++
			if matches >= req.MaxMatches {
				cancel()
				_ = cmd.Wait()
				return true, ErrWalkMatchCap
			}
		}
	}
}
