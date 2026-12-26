package vlm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"code-markdocx/pkg/pathutil"
)

// PromptCacheVersion should be bumped whenever VLM system/user prompt semantics change.
const PromptCacheVersion = "v1"

// DiskCache persists VLMResult JSON keyed by content hash for deterministic re-runs.
type DiskCache struct {
	dir string
}

func NewDiskCache(dir string) *DiskCache {
	d := strings.TrimSpace(dir)
	if d == "" {
		return nil
	}
	return &DiskCache{dir: d}
}

func ComputeCacheKey(imageBytes []byte, model, glossary, extraSystemPrompt string) string {
	h := sha256.New()
	h.Write([]byte(PromptCacheVersion))
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(model)))
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(glossary)))
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(extraSystemPrompt)))
	h.Write([]byte{0})
	h.Write(imageBytes)
	return hex.EncodeToString(h.Sum(nil))
}

func (c *DiskCache) pathFor(key string) string {
	if len(key) >= 2 {
		return filepath.Join(c.dir, key[:2], key+".json")
	}
	return filepath.Join(c.dir, key+".json")
}

func (c *DiskCache) Get(key string) (*VLMResult, bool) {
	if c == nil || key == "" {
		return nil, false
	}
	data, err := os.ReadFile(c.pathFor(key))
	if err != nil {
		return nil, false
	}
	var res VLMResult
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, false
	}
	return &res, true
}

func (c *DiskCache) Put(key string, res *VLMResult) error {
	if c == nil || key == "" || res == nil {
		return nil
	}
	data, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return pathutil.WriteFileAtomic(c.pathFor(key), data, 0644)
}
