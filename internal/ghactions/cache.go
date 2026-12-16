package ghactions

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
)

// Cache stores immutable API results (jobs of completed runs, closed PRs).
type Cache interface {
	Load(key string, v any) bool
	Save(key string, v any)
}

// NopCache disables caching.
type NopCache struct{}

// Load always misses.
func (NopCache) Load(string, any) bool { return false }

// Save does nothing.
func (NopCache) Save(string, any) {}

// DirCache caches JSON files in a local directory.
type DirCache struct{ Dir string }

func (c DirCache) path(key string) string {
	h := sha256.Sum256([]byte(key))
	return filepath.Join(c.Dir, hex.EncodeToString(h[:])[:32]+".json")
}

// Load reads key into v, reporting whether it was present and valid.
func (c DirCache) Load(key string, v any) bool {
	b, err := os.ReadFile(c.path(key))
	if err != nil {
		return false
	}
	return json.Unmarshal(b, v) == nil
}

// Save writes v atomically; failures are ignored because the cache is optional.
func (c DirCache) Save(key string, v any) {
	if err := os.MkdirAll(c.Dir, 0o755); err != nil {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(c.Dir, "w-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return
	}
	if os.Rename(tmp.Name(), c.path(key)) != nil {
		os.Remove(tmp.Name())
	}
}
