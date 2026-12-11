package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrLockTimeout is returned by AcquireLockFile when the lock remains held
// past the caller's timeout.
var ErrLockTimeout = errors.New("lock acquisition timed out")

// AcquireLockFile acquires a cross-process advisory lock file at lockPath using
// atomic O_CREATE|O_EXCL creation. Works identically on Windows, macOS, and Linux
// with CGO_ENABLED=0.
//
// If an existing lock file is older than staleAfter (when staleAfter > 0), it
// is treated as abandoned by a crashed process and removed before retrying.
// The returned release function is idempotent and safe to call multiple times.
func AcquireLockFile(lockPath string, timeout, staleAfter time.Duration) (func(), error) {
	if lockPath == "" {
		return nil, errors.New("lock path cannot be empty")
	}
	dir := filepath.Dir(lockPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create lock directory %q: %w", dir, err)
		}
	}

	deadline := time.Now().Add(timeout)
	attempt := 0
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "pid=%d\ntime=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano))
			_ = f.Close()
			var once sync.Once
			release := func() {
				once.Do(func() {
					_ = os.Remove(lockPath)
				})
			}
			return release, nil
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("acquire lock %q: %w", lockPath, err)
		}

		// Reclaim abandoned lock files whose mtime is older than staleAfter.
		if staleAfter > 0 {
			if info, serr := os.Stat(lockPath); serr == nil && time.Since(info.ModTime()) > staleAfter {
				_ = os.Remove(lockPath)
				continue
			}
		}

		if timeout <= 0 || time.Now().After(deadline) {
			return nil, fmt.Errorf("acquire lock %q: %w", lockPath, ErrLockTimeout)
		}

		// Short deterministic backoff between 10ms and 25ms.
		sleep := time.Duration(10+(attempt%4)*5) * time.Millisecond
		attempt++
		if rem := time.Until(deadline); rem < sleep {
			if rem <= 0 {
				return nil, fmt.Errorf("acquire lock %q: %w", lockPath, ErrLockTimeout)
			}
			sleep = rem
		}
		time.Sleep(sleep)
	}
}
