package index

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	cacheFormatVersion = 1
	maxIndexCacheBytes = 16 * 1024 * 1024 // 16 MiB
)

type cachePayload struct {
	Version   int                  `json:"version"`
	GitHead   string               `json:"gitHead,omitempty"`
	UpdatedAt int64                `json:"updatedAt"`
	GitChurn  map[string]int       `json:"gitChurn,omitempty"`
	Files     map[string]FileEntry `json:"files"`
}

func cacheKeyForRoot(absRoot, goos string) string {
	cleaned := filepath.Clean(absRoot)
	if goos == "windows" {
		cleaned = strings.ToLower(cleaned)
	}
	sum := sha256.Sum256([]byte(cleaned))
	return hex.EncodeToString(sum[:8])
}

func cacheFilePath(dataDir, absRoot string) string {
	return filepath.Join(dataDir, "index", cacheKeyForRoot(absRoot, runtime.GOOS)+".json")
}

func loadCache(dataDir, absRoot string) (*cachePayload, error) {
	return loadCacheLimited(dataDir, absRoot, maxIndexCacheBytes)
}

func loadCacheLimited(dataDir, absRoot string, maxBytes int64) (*cachePayload, error) {
	if dataDir == "" {
		return nil, os.ErrNotExist
	}
	f, err := os.Open(cacheFilePath(dataDir, absRoot))
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, statErr := f.Stat()
	if statErr != nil {
		return nil, statErr
	}
	if !info.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}

	var data []byte
	if maxBytes >= 0 {
		if info.Size() > maxBytes {
			return nil, os.ErrInvalid
		}
		data, err = io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, os.ErrInvalid
		}
	} else {
		data, err = io.ReadAll(f)
		if err != nil {
			return nil, err
		}
	}

	var payload cachePayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	if payload.Version != cacheFormatVersion || payload.Files == nil {
		return nil, os.ErrInvalid
	}
	return &payload, nil
}

func saveCache(dataDir, absRoot string, payload cachePayload) error {
	if dataDir == "" {
		return nil
	}
	dst := cacheFilePath(dataDir, absRoot)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".idx-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if runtime.GOOS != "windows" {
		_ = tmp.Chmod(0o600)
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
	if err := os.Rename(tmpPath, dst); err != nil {
		if runtime.GOOS == "windows" {
			_ = os.Chmod(dst, 0o600)
			bak := fmt.Sprintf("%s.idx-%d.bak", dst, time.Now().UnixNano())
			if bakErr := os.Rename(dst, bak); bakErr == nil {
				if err2 := os.Rename(tmpPath, dst); err2 != nil {
					_ = os.Rename(bak, dst)
					return err2
				}
				_ = os.Remove(bak)
				cleanup = false
				return nil
			}
		}
		return err
	}
	cleanup = false
	return nil
}
