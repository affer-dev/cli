package ai

import (
	"encoding/base64"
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
	attachmentCacheMu    sync.Mutex
	attachmentCache      = map[string]attachmentCacheEntry{}
	attachmentCacheOrder []string
	attachmentCacheBytes int
	attachmentReadFileFn = os.ReadFile
)

// invalidateAttachmentCache clears the in-memory base64 attachment cache.
func invalidateAttachmentCache() {
	attachmentCacheMu.Lock()
	clear(attachmentCache)
	attachmentCacheOrder = nil
	attachmentCacheBytes = 0
	attachmentCacheMu.Unlock()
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
	info, statErr := os.Stat(clean)
	if statErr != nil {
		// Fall through to attachmentReadFileFn to preserve exact os.ReadFile error shape.
		data, rerr := attachmentReadFileFn(path)
		if rerr != nil {
			return "", "", rerr
		}
		return base64.StdEncoding.EncodeToString(data), resolveAttachmentMime(partMime, defaultMime, http.DetectContentType(data)), nil
	}

	size := info.Size()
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
	encoded := base64.StdEncoding.EncodeToString(data)
	detected := http.DetectContentType(data)

	if len(encoded) <= attachmentCacheMaxBytes/2 {
		attachmentCacheMu.Lock()
		if prev, existed := attachmentCache[clean]; existed {
			attachmentCacheBytes -= len(prev.b64)
		} else {
			attachmentCacheOrder = append(attachmentCacheOrder, clean)
		}
		attachmentCache[clean] = attachmentCacheEntry{
			size:         size,
			mtime:        mtime,
			b64:          encoded,
			detectedMime: detected,
		}
		attachmentCacheBytes += len(encoded)

		// Evict oldest entries while over entry or byte bounds.
		for (len(attachmentCache) > attachmentCacheMaxEntries || attachmentCacheBytes > attachmentCacheMaxBytes) && len(attachmentCacheOrder) > 0 {
			oldest := attachmentCacheOrder[0]
			attachmentCacheOrder = attachmentCacheOrder[1:]
			if oldest == clean {
				continue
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
