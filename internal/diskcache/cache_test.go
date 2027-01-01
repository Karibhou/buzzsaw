package diskcache

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/testutil"
)

type cachePayload struct {
	N int    `json:"n"`
	S string `json:"s"`
}

func TestDirCacheRoundTrip(t *testing.T) {
	c := DirCache{Dir: filepath.Join(t.TempDir(), "nested", "cache")}
	var got cachePayload
	if c.Load("k", &got) {
		t.Fatal("expected miss before save")
	}
	c.Save("k", cachePayload{N: 3, S: "x"})
	if !c.Load("k", &got) || got.N != 3 || got.S != "x" {
		t.Fatalf("round trip got %+v", got)
	}
	var other cachePayload
	if c.Load("other", &other) {
		t.Fatal("distinct keys must not collide")
	}
}

func TestDirCacheOverwriteLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	c := DirCache{Dir: dir}
	c.Save("k", cachePayload{N: 1})
	c.Save("k", cachePayload{N: 2})
	var got cachePayload
	if !c.Load("k", &got) || got.N != 2 {
		t.Fatalf("got %+v", got)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 {
		t.Fatalf("want 1 file, got %d", len(ents))
	}
}

func TestDirCacheCorruptEntryIsMiss(t *testing.T) {
	c := DirCache{Dir: t.TempDir()}
	if err := os.WriteFile(c.path("k"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	var got cachePayload
	if c.Load("k", &got) {
		t.Fatal("corrupt entry must be a miss")
	}
}

func TestDirCacheSaveFailuresAreIgnored(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "afile")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// Dir is a regular file, so MkdirAll fails; Save must not panic.
	DirCache{Dir: file}.Save("k", cachePayload{N: 1})
	// Unmarshalable value: Save must not write anything.
	c := DirCache{Dir: filepath.Join(dir, "c")}
	c.Save("k", make(chan int))
	var got cachePayload
	if c.Load("k", &got) {
		t.Fatal("unmarshalable value must not be cached")
	}
}

func TestNopCacheNeverHits(t *testing.T) {
	var c Cache = NopCache{}
	c.Save("k", cachePayload{N: 1})
	var got cachePayload
	if c.Load("k", &got) {
		t.Fatal("NopCache must always miss")
	}
}

// resetCacheStats clears the process-wide counters so a test can assert
// exact values.
func resetCacheStats(t *testing.T) {
	t.Helper()
	cacheCounters = cacheCounterSet{hits: map[string]uint64{}, misses: map[string]uint64{}, evictions: map[string]uint64{}}
}

// TestDirCacheCountsHitsAndMissesBySurface covers the /metrics counters: one
// miss before the save and one hit after, filed under the surface label each
// registered key prefix maps to. A key without a registered prefix lands
// under "other" instead of a new label, so the exposition cannot grow.
func TestDirCacheCountsHitsAndMissesBySurface(t *testing.T) {
	resetCacheStats(t)
	RegisterSurface("jobs/", "jobs")
	RegisterSurface("unstick/checks/", "unstick_checks")
	RegisterSurface("forgepr/", "forgepr")
	tests := []struct {
		key     string
		surface string
	}{
		{"jobs/o/r/123", "jobs"},
		{"unstick/checks/o/r/deadbeef", "unstick_checks"},
		{"forgepr/host/o/r/pr/45", "forgepr"},
		{"somewhere/else", "other"},
	}
	for _, tt := range tests {
		c := DirCache{Dir: t.TempDir()}
		var got cachePayload
		if c.Load(tt.key, &got) {
			t.Fatalf("%s: expected miss before save", tt.key)
		}
		c.Save(tt.key, cachePayload{N: 1})
		if !c.Load(tt.key, &got) {
			t.Fatalf("%s: expected hit after save", tt.key)
		}
	}
	snap := ReadCacheStats()
	for _, tt := range tests {
		if snap.Hits[tt.surface] != 1 || snap.Misses[tt.surface] != 1 {
			t.Errorf("surface %q: hits=%d misses=%d, want 1 and 1", tt.surface, snap.Hits[tt.surface], snap.Misses[tt.surface])
		}
	}
	if len(snap.Hits) != len(tests) || len(snap.Misses) != len(tests) {
		t.Errorf("labels = %d hits, %d misses, want %d each", len(snap.Hits), len(snap.Misses), len(tests))
	}
}

// TestRegisterSurface covers the open surface registry: a registered prefix
// maps the keys under it to its label, the longest registered prefix wins so
// a nested prefix is not shadowed by a shorter one, re-registering a prefix
// with the same label is a no-op, and a different label for a known prefix
// panics instead of silently splitting a surface.
func TestRegisterSurface(t *testing.T) {
	RegisterSurface("widget/", "widget")
	RegisterSurface("widget/deep/", "widget_deep")
	if got := surfaceFor("widget/deep/x"); got != "widget_deep" {
		t.Errorf("surfaceFor(widget/deep/x) = %q, want widget_deep (longest prefix wins)", got)
	}
	if got := surfaceFor("widget/x"); got != "widget" {
		t.Errorf("surfaceFor(widget/x) = %q, want widget", got)
	}
	if got := surfaceFor("unregistered/x"); got != "other" {
		t.Errorf("surfaceFor(unregistered/x) = %q, want other", got)
	}
	RegisterSurface("widget/", "widget") // the same pair again is a no-op
	defer func() {
		if recover() == nil {
			t.Error("registering a known prefix under a different label must panic")
		}
	}()
	RegisterSurface("widget/", "split-widget")
}

// envResolutionCase is one case of an environment variable resolution
// table: setting the variable to raw must leave the resolver at want and
// log warns rejection warnings naming the default kept.
type envResolutionCase[T comparable] struct {
	raw   string
	want  T
	warns int
}

// checkEnvResolution covers one resolver: for every case it sets the
// environment variable and checks the resolved value and the warnings a
// rejected value logs, so the two cap resolvers share the table shape
// instead of a copied loop.
func checkEnvResolution[T comparable](t *testing.T, env string, resolve func() T, tests []envResolutionCase[T]) {
	t.Helper()
	for _, tt := range tests {
		log, restore := testutil.CaptureLog()
		t.Setenv(env, tt.raw)
		if got := resolve(); got != tt.want {
			t.Errorf("with %s=%q: got %v, want %v", env, tt.raw, got, tt.want)
		}
		restore()
		testutil.WantWarns(t, log, tt.warns, env, tt.raw, "keeping default "+fmt.Sprint(tt.want))
	}
}

// TestDirCacheMaxFromEnv covers the entry cap resolution.
func TestDirCacheMaxFromEnv(t *testing.T) {
	checkEnvResolution(t, DirCacheMaxEnv, DirCacheMax, []envResolutionCase[int]{
		{"", defaultDirCacheMax, 0},
		{"7", 7, 0},
		{"0", defaultDirCacheMax, 1},
		{"-1", defaultDirCacheMax, 1},
		{"junk", defaultDirCacheMax, 1},
	})
}

// TestDirCacheBytesFromEnv covers the byte budget resolution.
func TestDirCacheBytesFromEnv(t *testing.T) {
	checkEnvResolution(t, DirCacheBytesEnv, DirCacheBytes, []envResolutionCase[int64]{
		{"", defaultDirCacheBytes, 0},
		{"1048576", 1048576, 0},
		{"0", defaultDirCacheBytes, 1},
		{"-1", defaultDirCacheBytes, 1},
		{"junk", defaultDirCacheBytes, 1},
		{"99999999999999999999", defaultDirCacheBytes, 1},
	})
}

// setMTimes staggers the modification times of keys so eviction order is
// deterministic even when the saves shared a timestamp.
func setMTimes(t *testing.T, c DirCache, base time.Time, keys ...string) {
	t.Helper()
	for i, k := range keys {
		at := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(c.path(k), at, at); err != nil {
			t.Fatal(err)
		}
	}
}

// sizedPayload returns a cachePayload whose JSON encoding is exactly size
// bytes, so a test can place a directory at a chosen byte total.
func sizedPayload(size int) cachePayload {
	const base = len(`{"n":0,"s":""}`)
	return cachePayload{S: strings.Repeat("x", size-base)}
}

// seedCacheDir saves the pre keys (each payload sized to size bytes), writes
// a foreign file that must survive eviction, and staggers the pre keys'
// modification times oldest-first, so the caller's next save is the one that
// pushes the directory over a cap. It returns the foreign file's path.
func seedCacheDir(t *testing.T, c DirCache, pre []string, size int) string {
	t.Helper()
	for _, k := range pre {
		c.Save(k, sizedPayload(size))
	}
	// A file without the cache's name shape shares the directory (the loop
	// state does); it must survive and stay uncounted.
	foreign := filepath.Join(c.Dir, "loop-o-r.json")
	if err := os.WriteFile(foreign, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	setMTimes(t, c, time.Now().Add(-time.Hour), pre...)
	return foreign
}

// checkEviction verifies the kept keys still load, the dropped keys are
// gone, and a foreign file sharing the directory survived.
func checkEviction(t *testing.T, c DirCache, foreign string, keep, dropped []string) {
	t.Helper()
	for _, k := range keep {
		var got cachePayload
		if !c.Load(k, &got) {
			t.Errorf("key %q was evicted, want kept", k)
		}
	}
	for _, k := range dropped {
		var got cachePayload
		if c.Load(k, &got) {
			t.Errorf("key %q survived, want evicted", k)
		}
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Errorf("foreign file was removed: %v", err)
	}
}

// TestDirCacheEvictsOldestWhenCapped covers the bound: once a directory is
// over the cap the entries with the oldest modification times go first, a
// re-saved key keeps its place (the save refreshes its mtime and must not
// grow the count), files without the cache's name shape are never removed
// or counted, and the cap also applies to entries an earlier process left.
func TestDirCacheEvictsOldestWhenCapped(t *testing.T) {
	tests := []struct {
		name string
		// pre keys are saved before the mtimes are staggered; newKey is the
		// save that pushes the directory over the cap.
		pre     []string
		newKey  string
		max     int
		keep    []string // keys that must survive, in mtime order
		dropped []string
	}{
		{
			name:    "oldest entries go first",
			pre:     []string{"k1", "k2", "k3"},
			newKey:  "k4",
			max:     3,
			keep:    []string{"k2", "k3", "k4"},
			dropped: []string{"k1"},
		},
		{
			name:    "re-saving a key does not grow the count",
			pre:     []string{"k1", "k2", "k3"},
			newKey:  "k1",
			max:     3,
			keep:    []string{"k2", "k3", "k1"},
			dropped: []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			c := DirCache{Dir: dir, MaxEntries: tt.max}
			foreign := seedCacheDir(t, c, tt.pre, 100)
			// The staggered mtimes make the newest pre key the most recent;
			// this save is newer still, so a re-saved key keeps its place.
			c.Save(tt.newKey, sizedPayload(100))
			checkEviction(t, c, foreign, tt.keep, tt.dropped)
			entries, bytes := CacheUsage(dir)
			if entries != tt.max {
				t.Errorf("entries = %d, want the cap %d", entries, tt.max)
			}
			if bytes <= 0 {
				t.Errorf("bytes = %d, want the size of the kept entries", bytes)
			}
		})
	}
}

// TestDirCacheEvictsOldestWhenOverByteBudget covers the byte dimension of the
// bound: the entry cap counts entries but never bytes, and one entry can
// hold a thousand job records, so a directory far under the entry cap can
// still fill the volume. Once the directory holds more than MaxBytes the
// entries with the oldest modification times go first until the total is
// back under the budget, the removals are counted under the bytes reason
// (the entries reason stays quiet, because the entry cap never fires), and
// files without the cache's name shape are never removed.
func TestDirCacheEvictsOldestWhenOverByteBudget(t *testing.T) {
	resetCacheStats(t)
	tests := []struct {
		name string
		// pre keys are saved (preBytes each) before the mtimes are
		// staggered; newKey is the save that pushes the directory over the
		// budget, at newBytes.
		pre      []string
		preBytes int
		newKey   string
		newBytes int
		budget   int64
		keep     []string
		dropped  []string
	}{
		{
			name:     "oldest entries go first with the count under its cap",
			pre:      []string{"k1", "k2", "k3"},
			preBytes: 100,
			newKey:   "k4",
			newBytes: 100,
			budget:   350,
			keep:     []string{"k2", "k3", "k4"},
			dropped:  []string{"k1"},
		},
		{
			name:     "re-saving the oldest key keeps its place",
			pre:      []string{"k1", "k2"},
			preBytes: 100,
			newKey:   "k1",
			newBytes: 151,
			budget:   250,
			keep:     []string{"k1"},
			dropped:  []string{"k2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The entry cap stays far above the entry count, so only the
			// byte budget can fire: the shape the runbook describes, a few
			// large entries filling the volume while the count stays under
			// its cap.
			c := DirCache{Dir: t.TempDir(), MaxEntries: 100, MaxBytes: tt.budget}
			foreign := seedCacheDir(t, c, tt.pre, tt.preBytes)
			c.Save(tt.newKey, sizedPayload(tt.newBytes))
			checkEviction(t, c, foreign, tt.keep, tt.dropped)
			entries, bytes := CacheUsage(c.Dir)
			if entries != len(tt.keep) {
				t.Errorf("entries = %d, want the %d kept", entries, len(tt.keep))
			}
			if bytes > tt.budget {
				t.Errorf("bytes = %d, want at most the budget %d", bytes, tt.budget)
			}
		})
	}
	snap := ReadCacheStats()
	if snap.Evictions[evictReasonBytes] == 0 {
		t.Errorf("evictions under the bytes reason = %d, want at least 1", snap.Evictions[evictReasonBytes])
	}
	if snap.Evictions[evictReasonEntries] != 0 {
		t.Errorf("evictions under the entries reason = %d, want 0 (the entry cap never fired)", snap.Evictions[evictReasonEntries])
	}
}

// TestDirCacheFailedSaveEnforcesByteBudget covers the recovery path: a volume
// that is already full fails the save before the budget pass in track can
// run, so a failed save must also enforce the budget, otherwise the oldest
// entries could never be removed again and the volume stays full for the
// life of the claim. The saves here fail on an unmarshalable value before
// any file is written, which reaches the same failure path a full volume
// does, and once the directory is back under the budget further failures
// evict nothing.
func TestDirCacheFailedSaveEnforcesByteBudget(t *testing.T) {
	resetCacheStats(t)
	dir := t.TempDir()
	c := DirCache{Dir: dir, MaxEntries: 100, MaxBytes: 250}
	// Entries an earlier process left: three at 100 bytes, over the budget.
	body, err := json.Marshal(sizedPayload(100))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"old1", "old2", "old3"} {
		if err := os.WriteFile(c.path(k), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setMTimes(t, c, time.Now().Add(-time.Hour), "old1", "old2", "old3")
	foreign := filepath.Join(dir, "loop-o-r.json")
	if err := os.WriteFile(foreign, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The save fails (the value cannot be marshalled) before any file is
	// written, which reaches the same failure path a full volume does.
	c.Save("k", make(chan int))
	checkEviction(t, c, foreign, []string{"old2", "old3"}, []string{"old1"})
	if entries, bytes := CacheUsage(dir); entries != 2 || bytes != 200 {
		t.Errorf("usage = %d entries, %d bytes, want 2 and 200", entries, bytes)
	}
	// The directory is back under the budget, so a second failed save must
	// evict nothing (the volume is full for a reason outside the cache).
	c.Save("k", make(chan int))
	if entries, _ := CacheUsage(dir); entries != 2 {
		t.Errorf("entries = %d after a second failed save, want 2 (no further eviction)", entries)
	}
	snap := ReadCacheStats()
	if snap.SaveErrors != 2 {
		t.Errorf("SaveErrors = %d, want 2", snap.SaveErrors)
	}
	if snap.Evictions[evictReasonBytes] != 1 {
		t.Errorf("evictions under the bytes reason = %d, want 1", snap.Evictions[evictReasonBytes])
	}
}

// TestDirCacheCapsEntriesLeftByAnEarlierProcess covers the first save after a
// restart: the cap applies to entries already on disk, not only to new ones.
func TestDirCacheCapsEntriesLeftByAnEarlierProcess(t *testing.T) {
	dir := t.TempDir()
	c := DirCache{Dir: dir, MaxEntries: 3}
	base := time.Now().Add(-time.Hour)
	for i, k := range []string{"old1", "old2", "old3", "old4"} {
		if err := os.WriteFile(c.path(k), []byte(`{"n":1}`), 0o644); err != nil {
			t.Fatal(err)
		}
		at := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(c.path(k), at, at); err != nil {
			t.Fatal(err)
		}
	}
	c.Save("new", cachePayload{N: 1})
	for _, k := range []string{"old3", "old4", "new"} {
		var got cachePayload
		if !c.Load(k, &got) {
			t.Errorf("key %q was evicted, want kept", k)
		}
	}
	for _, k := range []string{"old1", "old2"} {
		var got cachePayload
		if c.Load(k, &got) {
			t.Errorf("key %q survived, want evicted", k)
		}
	}
	if entries, _ := CacheUsage(dir); entries != 3 {
		t.Errorf("entries = %d, want the cap 3", entries)
	}
}

// TestDirCacheSaveFailureIsLoggedRateLimited covers the operational signal:
// an unwritable cache directory logs one line instead of nothing, and the
// line is rate-limited so a permanently failing directory cannot flood the
// log.
func TestDirCacheSaveFailureIsLoggedRateLimited(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	old := cacheLogf
	cacheLogf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, format)
	}
	defer func() { cacheLogf = old }()
	cacheSaveLog.mu.Lock()
	cacheSaveLog.last = time.Time{}
	cacheSaveLog.mu.Unlock()
	dir := t.TempDir()
	file := filepath.Join(dir, "afile")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	DirCache{Dir: file}.Save("k", cachePayload{N: 1})
	DirCache{Dir: file}.Save("k", cachePayload{N: 1})
	mu.Lock()
	defer mu.Unlock()
	if len(lines) != 1 {
		t.Fatalf("save failures logged %d times, want 1 (rate-limited):\n%v", len(lines), lines)
	}
}

// TestDirCacheCountsEverySaveFailure covers the /metrics signal for a
// failing cache volume: unlike the log line, the counter is not
// rate-limited, so every failed write is counted and a full or read-only
// cache directory is distinguishable from a healthy one by scraping alone.
func TestDirCacheCountsEverySaveFailure(t *testing.T) {
	resetCacheStats(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "afile")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// Dir is a regular file, so MkdirAll fails on every save.
	c := DirCache{Dir: file}
	c.Save("k", cachePayload{N: 1})
	c.Save("k", cachePayload{N: 1})
	c.Save("k", cachePayload{N: 2})
	snap := ReadCacheStats()
	if snap.SaveErrors != 3 {
		t.Errorf("SaveErrors = %d, want 3 (one per failure, not rate-limited)", snap.SaveErrors)
	}
	// A successful save must not count as a failure.
	ok := DirCache{Dir: filepath.Join(dir, "c")}
	ok.Save("k", cachePayload{N: 1})
	if snap := ReadCacheStats(); snap.SaveErrors != 3 {
		t.Errorf("SaveErrors = %d after a successful save, want 3", snap.SaveErrors)
	}
}

// TestDirCacheSweepsStaleTempFiles covers crashed-save recovery: w-*
// temporaries older than tempMaxAge are removed on the first save after
// startup, on eviction, on a failed save (even when tracked cache entries are
// under budget), and on periodic saves once tempSweepInterval has elapsed.
// Recent w-* files (potentially in-flight) and unrelated files are kept.
func TestDirCacheSweepsStaleTempFiles(t *testing.T) {
	staleTime := time.Now().Add(-tempMaxAge - time.Hour)
	recentTime := time.Now().Add(-time.Minute)

	plant := func(t *testing.T, dir string) (stale, recent, foreign, tempDir string) {
		t.Helper()
		stale = filepath.Join(dir, "w-stale123")
		recent = filepath.Join(dir, "w-recent123")
		foreign = filepath.Join(dir, "loop-o-r.json")
		tempDir = filepath.Join(dir, "w-subdir")
		for _, p := range []string{stale, recent, foreign} {
			if err := os.WriteFile(p, []byte("payload"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(tempDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{stale, foreign, tempDir} {
			if err := os.Chtimes(p, staleTime, staleTime); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(recent, recentTime, recentTime); err != nil {
			t.Fatal(err)
		}
		return stale, recent, foreign, tempDir
	}

	tests := []struct {
		name string
		run  func(t *testing.T, dir string) (stale, recent, foreign, tempDir string)
	}{
		{
			name: "first save on cold state under budget",
			run: func(t *testing.T, dir string) (string, string, string, string) {
				stale, recent, foreign, tempDir := plant(t, dir)
				c := DirCache{Dir: dir, MaxEntries: 100, MaxBytes: 1 << 20}
				c.Save("k1", cachePayload{N: 1})
				return stale, recent, foreign, tempDir
			},
		},
		{
			name: "eviction pass when over budget",
			run: func(t *testing.T, dir string) (string, string, string, string) {
				c := DirCache{Dir: dir, MaxEntries: 1, MaxBytes: 1 << 20}
				// Warm state before planting so !d.known does not do the sweep.
				c.Save("warm", cachePayload{N: 1})
				stale, recent, foreign, tempDir := plant(t, dir)
				c.Save("trigger", cachePayload{N: 2})
				return stale, recent, foreign, tempDir
			},
		},
		{
			name: "failed save under tracked budget",
			run: func(t *testing.T, dir string) (string, string, string, string) {
				c := DirCache{Dir: dir, MaxEntries: 100, MaxBytes: 1 << 20}
				// Warm state with 0 entries/bytes via failed save, then plant.
				c.Save("k", make(chan int))
				stale, recent, foreign, tempDir := plant(t, dir)
				c.Save("k", make(chan int))
				return stale, recent, foreign, tempDir
			},
		},
		{
			name: "periodic sweep after tempSweepInterval",
			run: func(t *testing.T, dir string) (string, string, string, string) {
				c := DirCache{Dir: dir, MaxEntries: 100, MaxBytes: 1 << 20}
				c.Save("warm", cachePayload{N: 1})
				stale, recent, foreign, tempDir := plant(t, dir)
				d := c.state()
				d.mu.Lock()
				d.lastTempSweep = time.Now().Add(-tempSweepInterval - time.Minute)
				d.mu.Unlock()
				c.Save("next", cachePayload{N: 2})
				return stale, recent, foreign, tempDir
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			stale, recent, foreign, tempDir := tt.run(t, dir)
			if _, err := os.Stat(stale); !os.IsNotExist(err) {
				t.Errorf("stale temp %s still exists (err=%v)", stale, err)
			}
			for _, keep := range []string{recent, foreign, tempDir} {
				if _, err := os.Stat(keep); err != nil {
					t.Errorf("expected %s to survive: %v", keep, err)
				}
			}
		})
	}
}
