package index

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
)

const cacheFormatVersion = 1

type cachePayload struct {
	Version   int                  `json:"version"`
	GitHead   string               `json:"gitHead,omitempty"`
	UpdatedAt int64                `json:"updatedAt"`
	GitChurn  map[string]int       `json:"gitChurn,omitempty"`
	Files     map[string]FileEntry `json:"files"`
}

func cacheFilePath(dataDir, absRoot string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(absRoot)))
	key := hex.EncodeToString(sum[:8])
	return filepath.Join(dataDir, "index", key+".json")
}

func loadCache(dataDir, absRoot string) (*cachePayload, error) {
	if dataDir == "" {
		return nil, os.ErrNotExist
	}
	data, err := os.ReadFile(cacheFilePath(dataDir, absRoot))
	if err != nil {
		return nil, err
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
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, dst)
}
