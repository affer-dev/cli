package ai

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

const (
	attachmentCacheMaxEntries = 64
	attachmentCacheMaxBytes   = 32 << 20 // 32 MiB of base64 strings
)

type attachmentCacheEntry struct {
	size         int64
	mtime        int64
	b64          string
	detectedMime string
}

var (
	attachmentCacheMu      sync.Mutex
	attachmentCache        = map[string]attachmentCacheEntry{}
	attachmentCacheOrder   []string
	attachmentCacheBytes   int
	maxAttachmentReadBytes int64 = 20 << 20 // 20 MiB raw attachment ceiling
	attachmentReadFileFn         = readAttachmentFileBounded
)

func readAttachmentFileBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	limit := maxAttachmentReadBytes
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("attachment %q exceeds %d-byte limit", path, limit)
	}
	return data, nil
}

// invalidateAttachmentCache clears the in-memory base64 attachment cache.
func invalidateAttachmentCache() {
	attachmentCacheMu.Lock()
	clear(attachmentCache)
	attachmentCacheOrder = nil
	attachmentCacheBytes = 0
	attachmentCacheMu.Unlock()
}

func moveKeyToCacheTailLocked(key string) {
	for i, k := range attachmentCacheOrder {
		if k == key {
			copy(attachmentCacheOrder[i:], attachmentCacheOrder[i+1:])
			attachmentCacheOrder[len(attachmentCacheOrder)-1] = key
			return
		}
	}
	attachmentCacheOrder = append(attachmentCacheOrder, key)
}

// readAttachmentBase64 reads and base64-encodes a binary attachment file,
// caching the encoded payload keyed by cleaned path + (size, mtime) in a
// bounded concurrency-safe cache so multi-round conversations do not re-read
// and re-encode the same file on every round.
//
// If partMime is non-empty, it is returned verbatim. Otherwise, if defaultMime
// is non-empty, defaultMime is returned; if defaultMime is empty, the MIME type
// is detected from file content via http.DetectContentType.
func readAttachmentBase64(path, partMime, defaultMime string) (b64 string, mime string, err error) {
	clean := filepath.Clean(path)
	limit := maxAttachmentReadBytes
	info, statErr := os.Stat(clean)
	if statErr != nil {
		// Fall through to attachmentReadFileFn to preserve exact os.Open/ReadFile error shape.
		data, rerr := attachmentReadFileFn(path)
		if rerr != nil {
			return "", "", rerr
		}
		if int64(len(data)) > limit {
			return "", "", fmt.Errorf("attachment %q exceeds %d-byte limit", path, limit)
		}
		return base64.StdEncoding.EncodeToString(data), resolveAttachmentMime(partMime, defaultMime, http.DetectContentType(data)), nil
	}

	size := info.Size()
	if size > limit {
		return "", "", fmt.Errorf("attachment %q exceeds %d-byte limit", path, limit)
	}
	mtime := info.ModTime().UnixNano()

	attachmentCacheMu.Lock()
	if entry, ok := attachmentCache[clean]; ok && entry.size == size && entry.mtime == mtime {
		attachmentCacheMu.Unlock()
		return entry.b64, resolveAttachmentMime(partMime, defaultMime, entry.detectedMime), nil
	}
	attachmentCacheMu.Unlock()

	data, rerr := attachmentReadFileFn(path)
	if rerr != nil {
		return "", "", rerr
	}
	if int64(len(data)) > limit {
		return "", "", fmt.Errorf("attachment %q exceeds %d-byte limit", path, limit)
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	detected := http.DetectContentType(data)

	// Guard against TOCTOU: only cache when the read byte count matches the
	// stat metadata we are keying the cache entry on.
	if int64(len(data)) == size && len(encoded) <= attachmentCacheMaxBytes/2 {
		attachmentCacheMu.Lock()
		if prev, existed := attachmentCache[clean]; existed {
			attachmentCacheBytes -= len(prev.b64)
		}
		attachmentCache[clean] = attachmentCacheEntry{
			size:         size,
			mtime:        mtime,
			b64:          encoded,
			detectedMime: detected,
		}
		attachmentCacheBytes += len(encoded)
		moveKeyToCacheTailLocked(clean)

		// Evict oldest entries while over entry or byte bounds.
		for (len(attachmentCache) > attachmentCacheMaxEntries || attachmentCacheBytes > attachmentCacheMaxBytes) && len(attachmentCacheOrder) > 1 {
			oldest := attachmentCacheOrder[0]
			attachmentCacheOrder = attachmentCacheOrder[1:]
			if oldest == clean {
				attachmentCacheOrder = append(attachmentCacheOrder, clean)
				break
			}
			if ev, ok := attachmentCache[oldest]; ok {
				attachmentCacheBytes -= len(ev.b64)
				delete(attachmentCache, oldest)
			}
		}
		attachmentCacheMu.Unlock()
	}

	return encoded, resolveAttachmentMime(partMime, defaultMime, detected), nil
}

func resolveAttachmentMime(partMime, defaultMime, detectedMime string) string {
	if partMime != "" {
		return partMime
	}
	if defaultMime != "" {
		return defaultMime
	}
	return detectedMime
}
