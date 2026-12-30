package ghactions

import "github.com/hivecommons/buzzsaw/internal/diskcache"

// The disk cache is forge-neutral process infrastructure and lives in
// internal/diskcache, a leaf package every backend can import without going
// through the GitHub adapter. This file keeps the names the adapter
// historically exported working (aliases and wrappers, so existing callers
// compile unchanged) and registers the /metrics surface labels for this
// package's own cache keys.

// Cache stores immutable API results (jobs of completed run attempts, closed PRs).
type Cache = diskcache.Cache

// NopCache disables caching.
type NopCache = diskcache.NopCache

// DirCache caches JSON files in a local directory; see internal/diskcache
// for the entry and byte caps and the eviction behavior.
type DirCache = diskcache.DirCache

// CacheStats is a point-in-time view of the disk cache instrumentation.
type CacheStats = diskcache.CacheStats

// DirCacheMaxEnv sets the maximum number of entries kept per cache
// directory; every directory the process uses gets the same cap.
const DirCacheMaxEnv = diskcache.DirCacheMaxEnv

// DirCacheBytesEnv sets the byte budget of every cache directory the process
// uses; entries are dropped oldest-first once a directory holds more than
// this many bytes.
const DirCacheBytesEnv = diskcache.DirCacheBytesEnv

// DirCacheMax reads the disk cache entry cap from the environment.
func DirCacheMax() int { return diskcache.DirCacheMax() }

// DirCacheBytes reads the disk cache byte budget from the environment.
func DirCacheBytes() int64 { return diskcache.DirCacheBytes() }

// CacheUsage counts the cache entries and on-disk bytes in dir (measured at
// call time), for the /metrics exposition.
func CacheUsage(dir string) (entries int, bytes int64) {
	return diskcache.CacheUsage(dir)
}

// ReadCacheStats returns a snapshot of the process-wide disk cache counters
// and the cache directories in use, for the /metrics exposition.
func ReadCacheStats() CacheStats { return diskcache.ReadCacheStats() }

// The adapter's own cache key prefixes and the /metrics labels they are
// counted under. Registering them here, rather than in a switch inside the
// cache, keeps the label set with the package that writes the keys.
func init() {
	diskcache.RegisterSurface("jobs/", "jobs")
	diskcache.RegisterSurface("pr/", "pr")
	diskcache.RegisterSurface("files/", "files")
	diskcache.RegisterSurface("run/", "run")
}
