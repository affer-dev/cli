package harness

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/fsutil"
)

const (
	gitStatusCacheTTL    = 10 * time.Second
	gitStatusUnavailable = "Git status: unavailable (not a repository, git unavailable, or status timed out)."
)

type fileSig struct {
	exists bool
	size   int64
	mtime  int64
}

type gitStatusCacheEntry struct {
	suffix     string
	capturedAt time.Time
	gitDir     string
	headSig    fileSig
	indexSig   fileSig
}

var (
	gitCacheMu      sync.Mutex
	gitCacheEntries = map[string]gitStatusCacheEntry{}
	envNowFn        = time.Now
	gitStatusRunner = runGitStatus
)

// InvalidateGitStatusCache clears cached git status snapshots for root, or all
// roots when root is empty. Callers invoke this after workspace-mutating tools
// (write, edit, patch, bash) so the next turn sees fresh repository state.
func InvalidateGitStatusCache(root string) {
	gitCacheMu.Lock()
	defer gitCacheMu.Unlock()
	if root == "" {
		clear(gitCacheEntries)
		return
	}
	delete(gitCacheEntries, filepath.Clean(root))
}

// RuntimeContext records a bounded environment snapshot once per user turn.
// Keep dynamic data separate from the versioned, cacheable harness defaults.
func RuntimeContext(ctx context.Context, root, cwd string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	shell := "Bash"
	if runtime.GOOS == "windows" {
		shell = "Git Bash (Bash syntax, not PowerShell or cmd.exe)"
	}
	now := envNowFn()
	text := fmt.Sprintf("[Runtime context at turn start]\nOS: %s/%s\nShell: %s\nProject directory: %q\nWorking directory: %q\nLocal date and time: %s\n",
		runtime.GOOS, runtime.GOARCH, shell, root, cwd, now.Format(time.RFC3339))
	if root == "" {
		return text + "Git status: unavailable (no project directory)."
	}
	return text + cachedGitStatus(ctx, root, now)
}

func cachedGitStatus(ctx context.Context, root string, now time.Time) string {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return gitStatusUnavailable
	}
	key := filepath.Clean(root)
	gitDir := findGitDir(key)
	if gitDir == "" {
		gitCacheMu.Lock()
		gitCacheEntries[key] = gitStatusCacheEntry{
			suffix:     gitStatusUnavailable,
			capturedAt: now,
			gitDir:     "",
		}
		gitCacheMu.Unlock()
		return gitStatusUnavailable
	}
	headSig := statFileSig(filepath.Join(gitDir, "HEAD"))
	indexSig := statFileSig(filepath.Join(gitDir, "index"))

	gitCacheMu.Lock()
	if entry, ok := gitCacheEntries[key]; ok {
		if now.Sub(entry.capturedAt) < gitStatusCacheTTL &&
			entry.gitDir == gitDir &&
			entry.headSig == headSig &&
			entry.indexSig == indexSig {
			gitCacheMu.Unlock()
			return entry.suffix
		}
	}
	gitCacheMu.Unlock()

	suffix := gitStatusRunner(ctx, key)
	if ctx.Err() != nil {
		return suffix
	}

	gitCacheMu.Lock()
	gitCacheEntries[key] = gitStatusCacheEntry{
		suffix:     suffix,
		capturedAt: now,
		gitDir:     gitDir,
		headSig:    headSig,
		indexSig:   indexSig,
	}
	gitCacheMu.Unlock()
	return suffix
}

func runGitStatus(ctx context.Context, root string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return gitStatusUnavailable
	}
	gitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(gitCtx, "git", "--no-optional-locks", "status", "--short", "--branch", "--untracked-files=normal", "--", ".")
	cmd.Dir = root
	var out snapshotBuffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return gitStatusUnavailable
	}
	text := "Git status (snapshot; recheck before committing):\n" + strings.ToValidUTF8(out.String(), "\uFFFD")
	if out.truncated {
		text += "\n[Git status truncated; run a scoped git status for the full details.]"
	}
	return text
}

func statFileSig(path string) fileSig {
	info, err := os.Stat(path)
	if err != nil {
		return fileSig{}
	}
	return fileSig{
		exists: true,
		size:   info.Size(),
		mtime:  info.ModTime().UnixNano(),
	}
}

// findGitDir locates the .git directory for dir (walking ancestors and
// resolving worktree .git pointer files) without spawning git.
func findGitDir(dir string) string {
	const maxDotGitFileBytes = 64 << 10
	cur := filepath.Clean(dir)
	for {
		dotGit := filepath.Join(cur, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			if info.IsDir() {
				return dotGit
			}
			data, _, rerr := fsutil.ReadBoundedRegularFile(dotGit, maxDotGitFileBytes)
			if rerr == nil {
				line := strings.TrimSpace(string(data))
				if strings.HasPrefix(line, "gitdir:") {
					target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
					if !filepath.IsAbs(target) {
						target = filepath.Join(cur, target)
					}
					return filepath.Clean(target)
				}
			}
			return ""
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

type snapshotBuffer struct {
	strings.Builder
	truncated bool
}

func (b *snapshotBuffer) Write(p []byte) (int, error) {
	const limit = 6000
	n := len(p)
	if remaining := limit - b.Len(); n > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	_, _ = b.Builder.Write(p)
	return n, nil
}
