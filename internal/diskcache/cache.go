// Package diskcache is the forge-neutral on-disk cache every backend shares:
// JSON files in a local directory, capped in entries and bytes, with the
// hit, miss and eviction counters the /metrics exposition reads. It is a
// leaf package, so no adapter or forge code has to import another backend's
// package to get a disk cache; consumers that write through it declare
// their own /metrics surface with RegisterSurface.
package diskcache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/envknob"
	"github.com/hivecommons/buzzsaw/internal/oplog"
)

// Cache stores immutable results between calls (jobs of completed run
// attempts, closed PRs, settled CI checks).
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
	return envknob.PositiveInt(DirCacheMaxEnv, defaultDirCacheMax)
}

// DirCacheBytesEnv sets the byte budget of every cache directory the process
// uses; entries are dropped oldest-first once a directory holds more than
// this many bytes.
const DirCacheBytesEnv = "BUZZSAW_DIR_CACHE_BYTES"

// defaultDirCacheBytes bounds the disk cache in bytes. The entry cap alone
// does not bound the volume: one jobs entry can hold a thousand full job
// records and one files entry three thousand file names, so a few thousand
// entries can reach several times the serve claim. The default is sized
// against the serve deployment's claims alone (estimate): half its 1Gi
// cache claim. The loop deployment cannot ship the default: its /state
// claim also holds the event log, whose rotation keeps 1536 MiB at the
// cap, and 512 MiB plus that bound is the whole 2 Gi claim, so
// deploy/buzzsaw-loop.yaml pins BUZZSAW_DIR_CACHE_BYTES below the leftover.
const defaultDirCacheBytes int64 = 512 << 20

// DirCacheBytes reads the disk cache byte budget from the environment. The
// budget bounds what the entry cap cannot: the bytes the entries occupy,
// which is what fills the cache volume.
func DirCacheBytes() int64 {
	return envknob.PositiveInt64(DirCacheBytesEnv, defaultDirCacheBytes)
}

// DirCache caches JSON files in a local directory. The entries are capped
// twice (MaxEntries, or BUZZSAW_DIR_CACHE_MAX, default 4096; MaxBytes, or
// BUZZSAW_DIR_CACHE_BYTES, default 512MiB): once a directory is over either
// cap the oldest entries by file modification time are evicted, so a caller
// working through arbitrary repositories cannot grow the cache volume
// without bound in entries or in bytes. Only files with the cache's own name
// shape are ever counted or removed, so unrelated files sharing the
// directory (the loop state, stray temporaries) are left alone.
type DirCache struct {
	Dir string
	// MaxEntries caps the entries kept in Dir; zero reads the
	// BUZZSAW_DIR_CACHE_MAX environment variable.
	MaxEntries int
	// MaxBytes caps the bytes those entries occupy; zero reads the
	// BUZZSAW_DIR_CACHE_BYTES environment variable.
	MaxBytes int64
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

// maxBytes resolves the byte budget: the MaxBytes field when set, else the
// environment, else the default.
func (c DirCache) maxBytes() int64 {
	if c.MaxBytes > 0 {
		return c.MaxBytes
	}
	return DirCacheBytes()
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
	return scanCacheTotals(dir)
}

// scanCacheTotals counts the cache entries scanCacheDir lists and sums their
// sizes, so the tracked state and the gauges agree on what is on disk.
func scanCacheTotals(dir string) (entries int, bytes int64) {
	for _, e := range scanCacheDir(dir) {
		entries++
		bytes += e.size
	}
	return entries, bytes
}

// cacheDir is the shared state of one cache directory: every DirCache value
// with the same Dir consults it, because the server builds a fresh DirCache
// per request. count and bytes are the entry and byte totals known to exist;
// known says whether they have been reconciled with the directory contents.
// lastTempSweep records when stale w-* save temporaries were last swept.
type cacheDir struct {
	mu            sync.Mutex
	count         int
	bytes         int64
	known         bool
	lastTempSweep time.Time
}

const (
	// tempPrefix is the CreateTemp pattern prefix used by save.
	tempPrefix = "w-"
	// tempMaxAge is the age past which a leftover w-* temporary file is
	// treated as abandoned by a killed process and removed.
	tempMaxAge = 24 * time.Hour
	// tempSweepInterval bounds how often a healthy cache directory is
	// scanned for stale w-* temporaries outside eviction or failed saves.
	tempSweepInterval = time.Hour
)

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
	observeCacheOp(surfaceFor(key), hit)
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
// request into full API spend on the shared token. A failed save also
// triggers the eviction pass, so a volume that is already full sheds its
// oldest cache entries and the next save can succeed.
func (c DirCache) Save(key string, v any) {
	if err := c.save(key, v); err != nil {
		observeCacheSaveFailure()
		logCacheSaveFailure(c.Dir, err)
		c.enforceBudgets()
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
	info, statErr := os.Stat(dst)
	var oldSize int64
	if statErr == nil {
		oldSize = info.Size()
	}
	tmp, err := os.CreateTemp(c.Dir, tempPrefix+"*")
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
	c.track(statErr == nil, oldSize, int64(len(b)))
	return nil
}

// track records the entry the save wrote and evicts when the directory is
// over either cap. The tracked totals can drift (files removed outside the
// cache, two saves of one key racing past one stat); every sweep recounts
// from the directory, so drift self-heals.
func (c DirCache) track(overwritten bool, oldSize, newSize int64) {
	d := c.state()
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if !d.known {
		sweepStaleTemps(c.Dir, now, tempMaxAge)
		d.lastTempSweep = now
		// The scan runs after the save's rename, so it already counts the
		// file this save wrote; the increments below would double it.
		d.count, d.bytes = scanCacheTotals(c.Dir)
		d.known = true
	} else {
		if !overwritten {
			d.count++
			d.bytes += newSize
		} else {
			d.bytes += newSize - oldSize
		}
		if now.Sub(d.lastTempSweep) >= tempSweepInterval {
			sweepStaleTemps(c.Dir, now, tempMaxAge)
			d.lastTempSweep = now
		}
	}
	c.evictIfOverLocked(d, now)
}

// enforceBudgets runs the eviction pass outside a successful save. A volume
// that is already full fails the save before the budget pass in track can
// run, and without this call the oldest entries could never be removed
// again, so a full volume stays full for the life of the claim. The pass is
// cheap once the totals are known and does nothing when the directory is
// under both caps (the volume is full for a reason outside the cache, and
// the runbook's manual fallback covers that). Stale w-* temporaries are
// always swept here too, because they are not counted in d.count or d.bytes
// and can themselves fill the volume.
func (c DirCache) enforceBudgets() {
	d := c.state()
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	sweepStaleTemps(c.Dir, now, tempMaxAge)
	d.lastTempSweep = now
	if !d.known {
		d.count, d.bytes = scanCacheTotals(c.Dir)
		d.known = true
	}
	c.evictIfOverLocked(d, now)
}

// evictIfOverLocked runs the eviction pass when the tracked totals are over
// either cap. It must be called with d.mu held.
func (c DirCache) evictIfOverLocked(d *cacheDir, now time.Time) {
	if max, budget := c.maxEntries(), c.maxBytes(); (max > 0 && d.count > max) || (budget > 0 && d.bytes > budget) {
		c.evictLocked(d, max, budget, now)
	}
}

// evictLocked drops the oldest entries by file modification time (which
// every save refreshes, so recency follows writes) until the directory is
// back under both caps: at most max entries and at most budget bytes. It
// must be called with d.mu held. The totals are recounted from the directory
// afterwards, so a removal that failed leaves the tracked state honest.
// Every removal is counted under the cap that fired it, for /metrics.
func (c DirCache) evictLocked(d *cacheDir, max int, budget int64, now time.Time) {
	sweepStaleTemps(c.Dir, now, tempMaxAge)
	d.lastTempSweep = now
	ents := scanCacheDir(c.Dir)
	slices.SortFunc(ents, func(a, b cacheEntry) int { return a.mod.Compare(b.mod) })
	if max > 0 && len(ents) > max {
		for _, e := range ents[:len(ents)-max] {
			if os.Remove(filepath.Join(c.Dir, e.name)) == nil {
				observeCacheEviction(evictReasonEntries)
			}
		}
		ents = ents[len(ents)-max:]
	}
	if budget > 0 {
		var total int64
		for _, e := range ents {
			total += e.size
		}
		for i := 0; total > budget && i < len(ents); i++ {
			// A removal that fails still advances: the file stays counted in
			// the recount below, and the next oldest entry gets its chance.
			if os.Remove(filepath.Join(c.Dir, ents[i].name)) == nil {
				total -= ents[i].size
				observeCacheEviction(evictReasonBytes)
			}
		}
	}
	d.count, d.bytes = scanCacheTotals(c.Dir)
}

// sweepStaleTemps removes leftover w-* save temporaries in dir whose
// modification time is older than maxAge before now. Unrelated files and
// recent w-* files (which may belong to an in-flight save) are left alone.
func sweepStaleTemps(dir string, now time.Time, maxAge time.Duration) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := now.Add(-maxAge)
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), tempPrefix) || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}

// cacheCounterSet counts disk cache hits and misses by surface, failed
// writes and evictions by the cap that fired them, for /metrics.
type cacheCounterSet struct {
	mu         sync.Mutex
	hits       map[string]uint64
	misses     map[string]uint64
	evictions  map[string]uint64
	saveErrors uint64
}

// cacheCounters is the process-wide disk cache counter set.
var cacheCounters = cacheCounterSet{hits: map[string]uint64{}, misses: map[string]uint64{}, evictions: map[string]uint64{}}

// eviction reasons label the eviction counter; the set is closed so the
// exposition cannot grow a label per call site.
const (
	evictReasonEntries = "entries"
	evictReasonBytes   = "bytes"
)

func observeCacheOp(surface string, hit bool) {
	cacheCounters.mu.Lock()
	defer cacheCounters.mu.Unlock()
	if hit {
		cacheCounters.hits[surface]++
	} else {
		cacheCounters.misses[surface]++
	}
}

// observeCacheEviction counts one removed cache entry under the cap that
// fired, so an operator can see the byte budget working (and tell it from
// the entry cap) in /metrics.
func observeCacheEviction(reason string) {
	cacheCounters.mu.Lock()
	defer cacheCounters.mu.Unlock()
	cacheCounters.evictions[reason]++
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
	// Evictions counts removed entries by the cap that fired (entries or
	// bytes).
	Evictions map[string]uint64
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
	evictions := make(map[string]uint64, len(cacheCounters.evictions))
	for k, v := range cacheCounters.evictions {
		evictions[k] = v
	}
	saveErrors := cacheCounters.saveErrors
	cacheCounters.mu.Unlock()
	var dirs []string
	cacheDirs.Range(func(k, _ any) bool {
		dirs = append(dirs, k.(string))
		return true
	})
	sort.Strings(dirs)
	return CacheStats{Hits: hits, Misses: misses, Evictions: evictions, SaveErrors: saveErrors, Dirs: dirs}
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
