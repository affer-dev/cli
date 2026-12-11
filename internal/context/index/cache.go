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
	"sync"
	"sync/atomic"
	"time"
)

const (
	cacheFormatVersion = 1
	maxIndexCacheBytes = 16 * 1024 * 1024 // 16 MiB
	maxMemCacheEntries = 8
)

type cachePayload struct {
	Version   int                  `json:"version"`
	GitHead   string               `json:"gitHead,omitempty"`
	UpdatedAt int64                `json:"updatedAt"`
	GitChurn  map[string]int       `json:"gitChurn,omitempty"`
	Files     map[string]FileEntry `json:"files"`
}

type memCacheEntry struct {
	modTimeNano int64
	size        int64
	sum         [32]byte
	payload     cachePayload
}

var (
	memCacheMu          sync.RWMutex
	memCache            = map[string]memCacheEntry{}
	memCacheOrder       []string
	cacheUnmarshalCount atomic.Int64 // test hook to verify cache hits skip json.Unmarshal
)

func cloneCachePayload(src cachePayload) *cachePayload {
	out := cachePayload{
		Version:   src.Version,
		GitHead:   src.GitHead,
		UpdatedAt: src.UpdatedAt,
	}
	if src.GitChurn != nil {
		out.GitChurn = make(map[string]int, len(src.GitChurn))
		for k, v := range src.GitChurn {
			out.GitChurn[k] = v
		}
	}
	if src.Files != nil {
		out.Files = make(map[string]FileEntry, len(src.Files))
		for k, v := range src.Files {
			out.Files[k] = v
		}
	}
	return &out
}

func putMemCache(path string, entry memCacheEntry) {
	memCacheMu.Lock()
	defer memCacheMu.Unlock()
	if _, exists := memCache[path]; !exists {
		for len(memCacheOrder) >= maxMemCacheEntries {
			oldest := memCacheOrder[0]
			copy(memCacheOrder, memCacheOrder[1:])
			memCacheOrder[len(memCacheOrder)-1] = ""
			memCacheOrder = memCacheOrder[:len(memCacheOrder)-1]
			delete(memCache, oldest)
		}
		memCacheOrder = append(memCacheOrder, path)
	}
	memCache[path] = entry
}

func deleteMemCache(path string) {
	memCacheMu.Lock()
	defer memCacheMu.Unlock()
	if _, exists := memCache[path]; !exists {
		return
	}
	delete(memCache, path)
	for i, k := range memCacheOrder {
		if k == path {
			copy(memCacheOrder[i:], memCacheOrder[i+1:])
			memCacheOrder[len(memCacheOrder)-1] = ""
			memCacheOrder = memCacheOrder[:len(memCacheOrder)-1]
			break
		}
	}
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
	path := cacheFilePath(dataDir, absRoot)

	info, statErr := os.Stat(path)
	if statErr != nil {
		deleteMemCache(path)
		return nil, statErr
	}
	if !info.Mode().IsRegular() {
		deleteMemCache(path)
		return nil, os.ErrInvalid
	}
	if maxBytes >= 0 && info.Size() > maxBytes {
		return nil, os.ErrInvalid
	}

	modNano := info.ModTime().UnixNano()
	size := info.Size()
	// Trust (mtime, size) without re-reading once the file is older than coarse
	// filesystem timestamp resolution (2s); for fresh writes, verify by SHA-256
	// so same-second, same-size overwrites never serve stale data.
	canTrustStat := time.Since(info.ModTime()) >= 2*time.Second

	memCacheMu.RLock()
	hit, hasHit := memCache[path]
	memCacheMu.RUnlock()
	if hasHit && canTrustStat && hit.modTimeNano == modNano && hit.size == size {
		return cloneCachePayload(hit.payload), nil
	}

	f, err := os.Open(path)
	if err != nil {
		deleteMemCache(path)
		return nil, err
	}
	defer f.Close()

	fInfo, fStatErr := f.Stat()
	if fStatErr != nil {
		return nil, fStatErr
	}
	if !fInfo.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}

	var data []byte
	if maxBytes >= 0 {
		if fInfo.Size() > maxBytes {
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

	sum := sha256.Sum256(data)
	fModNano := fInfo.ModTime().UnixNano()
	fSize := int64(len(data))
	if hasHit && hit.sum == sum {
		if hit.modTimeNano != fModNano || hit.size != fSize {
			hit.modTimeNano = fModNano
			hit.size = fSize
			putMemCache(path, hit)
		}
		return cloneCachePayload(hit.payload), nil
	}

	var payload cachePayload
	if err := json.Unmarshal(data, &payload); err != nil {
		deleteMemCache(path)
		return nil, err
	}
	cacheUnmarshalCount.Add(1)
	if payload.Version != cacheFormatVersion || payload.Files == nil {
		deleteMemCache(path)
		return nil, os.ErrInvalid
	}
	putMemCache(path, memCacheEntry{
		modTimeNano: fModNano,
		size:        fSize,
		sum:         sum,
		payload:     *cloneCachePayload(payload),
	})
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
					deleteMemCache(dst)
					return err2
				}
				_ = os.Remove(bak)
				cleanup = false
				updateMemCacheAfterSave(dst, data, payload)
				return nil
			}
		}
		deleteMemCache(dst)
		return err
	}
	cleanup = false
	updateMemCacheAfterSave(dst, data, payload)
	return nil
}

func updateMemCacheAfterSave(dst string, data []byte, payload cachePayload) {
	if payload.Version != cacheFormatVersion || payload.Files == nil {
		deleteMemCache(dst)
		return
	}
	info, err := os.Stat(dst)
	if err != nil {
		deleteMemCache(dst)
		return
	}
	putMemCache(dst, memCacheEntry{
		modTimeNano: info.ModTime().UnixNano(),
		size:        info.Size(),
		sum:         sha256.Sum256(data),
		payload:     *cloneCachePayload(payload),
	})
}
