// Package fsutil provides canonical bounded regular-file reads and
// cross-platform atomic file writes for internal packages.
package fsutil

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

var (
	// ErrNotRegularFile is returned when a target path is not a regular file
	// (e.g., directory, FIFO, socket, or device).
	ErrNotRegularFile = errors.New("not a regular file")
	// ErrFileTooLarge is returned when a file exceeds the caller's byte cap.
	ErrFileTooLarge = errors.New("file exceeds size limit")
)

// ReadBoundedRegularFile verifies that path is a regular file within maxBytes
// both before and after opening (preventing Unix FIFO open hangs and TOCTOU
// swaps), and reads its contents through an io.LimitReader.
//
// Missing files return the underlying os.Stat error (preserving os.ErrNotExist).
// When maxBytes <= 0, no size cap is enforced.
func ReadBoundedRegularFile(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	preInfo, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !preInfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("read %s: %w", path, ErrNotRegularFile)
	}
	if maxBytes > 0 && preInfo.Size() > maxBytes {
		return nil, nil, fmt.Errorf("read %s: %w (%d bytes)", path, ErrFileTooLarge, maxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("read %s: %w", path, ErrNotRegularFile)
	}
	if maxBytes > 0 && fi.Size() > maxBytes {
		return nil, nil, fmt.Errorf("read %s: %w (%d bytes)", path, ErrFileTooLarge, maxBytes)
	}
	if maxBytes <= 0 {
		data, rerr := io.ReadAll(f)
		if rerr != nil {
			return nil, nil, rerr
		}
		return data, fi, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, nil, fmt.Errorf("read %s: %w (%d bytes)", path, ErrFileTooLarge, maxBytes)
	}
	return data, fi, nil
}

// WriteFileAtomic writes data to path atomically via a same-directory temp
// file, chmod, sync, close, and rename (with a Windows .bak swap-and-restore
// fallback when os.Rename cannot overwrite an existing destination).
//
// Parent directories are created as needed. When mode == 0, an existing
// regular file's permissions are preserved (defaulting to 0o600 if absent).
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if mode == 0 {
		mode = 0o600
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm() != 0 {
			mode = info.Mode().Perm()
		}
	}
	tmp, err := os.CreateTemp(dir, ".affer-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		if runtime.GOOS != "windows" {
			return err
		}
		_ = os.Chmod(path, 0o600)
		backup := tmpName + ".bak"
		if berr := os.Rename(path, backup); berr == nil {
			if rerr := os.Rename(tmpName, path); rerr != nil {
				_ = os.Rename(backup, path)
				return rerr
			}
			_ = os.Remove(backup)
		} else if rerr := os.Rename(tmpName, path); rerr != nil {
			return rerr
		}
	}
	cleanup = false
	return nil
}
