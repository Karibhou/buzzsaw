package ghactions

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/oplog"
)

// Cache stores immutable API results (jobs of completed run attempts, closed PRs).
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

// DirCacheMaxEnv sets the maximum number of entries kept per cache
// directory; every directory the process uses gets the same cap.
const DirCacheMaxEnv = "BUZZSAW_DIR_CACHE_MAX"

// defaultDirCacheMax bounds the disk cache. The in-memory caches hold 256
// entries each; a disk entry is smaller than the panel or memo reports those
// hold, and the cap exists to stop unbounded growth on the cache volume, not
// to constrain working sets, so it carries headroom for several busy
// repositories (estimate).
const defaultDirCacheMax = 4096

// DirCacheMax reads the disk cache entry cap from the environment. The /v1
// endpoints are unauthenticated and accept any OWNER/REPO, so the cap bounds
// how many entries one caller can leave on the cache volume.
func DirCacheMax() int {
	n, err := strconv.Atoi(os.Getenv(DirCacheMaxEnv))
	if err != nil || n <= 0 {
		n = defaultDirCacheMax
	}
	return n
}

// DirCache caches JSON files in a local directory. The entries are capped
// (MaxEntries, or BUZZSAW_DIR_CACHE_MAX, default 4096): once a directory is
// over the cap the oldest entry by file modification time is evicted, so a
// caller working through arbitrary repositories cannot grow the cache volume
// without bound. Only files with the cache's own name shape are ever counted
// or removed, so unrelated files sharing the directory (the loop state, stray
// temporaries) are left alone.
type DirCache struct {
	Dir string
	// MaxEntries caps the entries kept in Dir; zero reads the
	// BUZZSAW_DIR_CACHE_MAX environment variable.
	MaxEntries int
}

func (c DirCache) path(key string) string {
	h := sha256.Sum256([]byte(key))
	return filepath.Join(c.Dir, hex.EncodeToString(h[:])[:32]+".json")
}

// maxEntries resolves the entry cap: the MaxEntries field when set, else the
// environment, else the default.
func (c DirCache) maxEntries() int {
	if c.MaxEntries > 0 {
		return c.MaxEntries
	}
	return DirCacheMax()
}

// cacheEntryShape matches the file names DirCache writes: 32 hex characters
// plus .json. Eviction and the usage gauges only touch files with this shape.
var cacheEntryShape = regexp.MustCompile(`^[0-9a-f]{32}\.json$`)

// cacheEntry is one file the cache owns, with the facts eviction and the
// usage gauges need.
type cacheEntry struct {
	name string
	size int64
	mod  time.Time
}

// scanCacheDir lists the cache entries in dir. A missing or unreadable
// directory is empty, and files without the cache's name shape are ignored.
func scanCacheDir(dir string) []cacheEntry {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []cacheEntry
	for _, e := range ents {
		if !cacheEntryShape.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, cacheEntry{name: e.Name(), size: info.Size(), mod: info.ModTime()})
	}
	return out
}

// CacheUsage counts the cache entries and on-disk bytes in dir (measured at
// call time), for the /metrics exposition.
func CacheUsage(dir string) (entries int, bytes int64) {
	for _, e := range scanCacheDir(dir) {
		entries++
		bytes += e.size
	}
	return entries, bytes
}

// cacheDir is the shared state of one cache directory: every DirCache value
// with the same Dir consults it, because the server builds a fresh DirCache
// per request. count is the entries known to exist; known says whether
// count has been reconciled with the directory contents.
type cacheDir struct {
	mu    sync.Mutex
	count int
	known bool
}

// cacheDirs indexes the shared per-directory state and doubles as the list
// of directories in use, for /metrics.
var cacheDirs sync.Map // string -> *cacheDir

func (c DirCache) state() *cacheDir {
	v, _ := cacheDirs.LoadOrStore(c.Dir, &cacheDir{})
	return v.(*cacheDir)
}

// Load reads key into v, reporting whether it was present and valid.
func (c DirCache) Load(key string, v any) bool {
	c.state()
	hit := c.load(key, v)
	observeCacheOp(cacheSurface(key), hit)
	return hit
}

func (c DirCache) load(key string, v any) bool {
	b, err := os.ReadFile(c.path(key))
	if err != nil {
		return false
	}
	return json.Unmarshal(b, v) == nil
}

// Save writes v atomically. The cache is optional, so a failure still does
// not fail the caller, but it is logged (rate-limited) and counted instead
// of vanishing: an unwritable cache directory silently converts every
// request into full GitHub API spend on the shared token.
func (c DirCache) Save(key string, v any) {
	if err := c.save(key, v); err != nil {
		observeCacheSaveFailure()
		logCacheSaveFailure(c.Dir, err)
	}
}

func (c DirCache) save(key string, v any) error {
	if err := os.MkdirAll(c.Dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dst := c.path(key)
	_, statErr := os.Stat(dst)
	tmp, err := os.CreateTemp(c.Dir, "w-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, werr := tmp.Write(b); werr != nil {
		tmp.Close()
		os.Remove(name)
		return werr
	}
	if cerr := tmp.Close(); cerr != nil {
		os.Remove(name)
		return cerr
	}
	if err := os.Rename(name, dst); err != nil {
		os.Remove(name)
		return err
	}
	c.track(statErr == nil)
	return nil
}

// track records the entry the save wrote and evicts when the directory is
// over the cap. The tracked count can drift (files removed outside the
// cache, two saves of one key racing past one stat); every sweep recounts
// from the directory, so drift self-heals.
func (c DirCache) track(overwritten bool) {
	d := c.state()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.known {
		// The scan runs after the save's rename, so it already counts the
		// file this save wrote; the increment below would double it.
		d.count = len(scanCacheDir(c.Dir))
		d.known = true
	} else if !overwritten {
		d.count++
	}
	if max := c.maxEntries(); max > 0 && d.count > max {
		c.evictLocked(d, max)
	}
}

// evictLocked drops the oldest entries by file modification time (which
// every save refreshes, so recency follows writes) until the directory is
// back at max. It must be called with d.mu held. The count is recounted from
// the directory afterwards, so a removal that failed leaves the tracked
// count honest.
func (c DirCache) evictLocked(d *cacheDir, max int) {
	ents := scanCacheDir(c.Dir)
	if len(ents) > max {
		slices.SortFunc(ents, func(a, b cacheEntry) int { return a.mod.Compare(b.mod) })
		for _, e := range ents[:len(ents)-max] {
			os.Remove(filepath.Join(c.Dir, e.name))
		}
	}
	d.count = len(scanCacheDir(c.Dir))
}

// cacheSurface maps a cache key to its /metrics label. The label set is
// closed: every key the service writes starts with one of the known
// prefixes, and anything else lands under "other" rather than growing the
// exposition.
func cacheSurface(key string) string {
	switch {
	case strings.HasPrefix(key, "jobs/"):
		return "jobs"
	case strings.HasPrefix(key, "pr/"):
		return "pr"
	case strings.HasPrefix(key, "files/"):
		return "files"
	case strings.HasPrefix(key, "run/"):
		return "run"
	case strings.HasPrefix(key, "unstick/checks/"):
		return "unstick_checks"
	}
	return "other"
}

// cacheCounterSet counts disk cache hits and misses by surface and failed
// writes, for /metrics.
type cacheCounterSet struct {
	mu         sync.Mutex
	hits       map[string]uint64
	misses     map[string]uint64
	saveErrors uint64
}

// cacheCounters is the process-wide disk cache counter set.
var cacheCounters = cacheCounterSet{hits: map[string]uint64{}, misses: map[string]uint64{}}

func observeCacheOp(surface string, hit bool) {
	cacheCounters.mu.Lock()
	defer cacheCounters.mu.Unlock()
	if hit {
		cacheCounters.hits[surface]++
	} else {
		cacheCounters.misses[surface]++
	}
}

// observeCacheSaveFailure counts one failed cache write. Unlike the log line
// it feeds, the counter is not rate-limited: the rate limit exists to keep
// the log readable, while the counter is what makes a permanently failing
// cache volume distinguishable from a healthy one in /metrics.
func observeCacheSaveFailure() {
	cacheCounters.mu.Lock()
	defer cacheCounters.mu.Unlock()
	cacheCounters.saveErrors++
}

// CacheStats is a point-in-time view of the disk cache instrumentation.
type CacheStats struct {
	// Hits and Misses count cache operations by surface label.
	Hits, Misses map[string]uint64
	// SaveErrors counts failed cache writes, label-free and process-wide.
	SaveErrors uint64
	// Dirs lists the cache directories in use, sorted.
	Dirs []string
}

// ReadCacheStats returns a snapshot of the process-wide disk cache counters
// and the cache directories in use, for the /metrics exposition.
func ReadCacheStats() CacheStats {
	cacheCounters.mu.Lock()
	hits := make(map[string]uint64, len(cacheCounters.hits))
	for k, v := range cacheCounters.hits {
		hits[k] = v
	}
	misses := make(map[string]uint64, len(cacheCounters.misses))
	for k, v := range cacheCounters.misses {
		misses[k] = v
	}
	saveErrors := cacheCounters.saveErrors
	cacheCounters.mu.Unlock()
	var dirs []string
	cacheDirs.Range(func(k, _ any) bool {
		dirs = append(dirs, k.(string))
		return true
	})
	sort.Strings(dirs)
	return CacheStats{Hits: hits, Misses: misses, SaveErrors: saveErrors, Dirs: dirs}
}

// saveFailLogInterval bounds how often cache save failures are logged: the
// cache is written on every miss, so one line per failure would flood the
// log of a permanently unwritable directory.
const saveFailLogInterval = time.Minute

// cacheSaveLog rate-limits the save-failure log line; tests reset it.
var cacheSaveLog struct {
	mu   sync.Mutex
	last time.Time
}

// cacheLogf logs cache failures; tests may redirect it.
var cacheLogf = oplog.Errorf

// logCacheSaveFailure reports a cache write failure at most once per
// saveFailLogInterval, so the failure is visible without flooding.
func logCacheSaveFailure(dir string, err error) {
	cacheSaveLog.mu.Lock()
	due := time.Since(cacheSaveLog.last) >= saveFailLogInterval
	if due {
		cacheSaveLog.last = time.Now()
	}
	cacheSaveLog.mu.Unlock()
	if due {
		cacheLogf("cache save failed in %s: %v", dir, err)
	}
}
