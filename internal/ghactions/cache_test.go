package ghactions

import (
	"testing"

	"github.com/hivecommons/buzzsaw/internal/diskcache"
)

// TestCacheNamesAreTheDiskCache pins the compatibility shim: the cache
// names this package historically exported are the shared disk cache
// package's types, so callers written against them keep compiling and
// behave identically.
func TestCacheNamesAreTheDiskCache(t *testing.T) {
	var _ Cache = DirCache{}
	c := DirCache{Dir: t.TempDir()}
	if c.MaxEntries != 0 || c.MaxBytes != 0 {
		t.Fatalf("DirCache zero value = %+v, want unset caps", c)
	}
	var nop Cache = NopCache{}
	var v struct{ N int }
	nop.Save("jobs/o/r/1", v)
	if nop.Load("jobs/o/r/1", &v) {
		t.Fatal("NopCache must always miss")
	}
	var stats CacheStats = ReadCacheStats()
	if stats.Hits == nil || stats.Misses == nil {
		t.Fatal("ReadCacheStats must return initialized counter maps")
	}
	if entries, _ := CacheUsage(t.TempDir()); entries != 0 {
		t.Errorf("CacheUsage on an empty directory = %d entries, want 0", entries)
	}
}

// TestCacheSurfacesRegistered covers this package's half of the surface
// registry: the adapter's own key prefixes are registered at init, so its
// cache operations are counted under their labels in /metrics instead of
// landing under "other". The counters are process-wide, so the assertion
// reads a before and after snapshot.
func TestCacheSurfacesRegistered(t *testing.T) {
	before := ReadCacheStats()
	c := DirCache{Dir: t.TempDir()}
	var v struct{ N int }
	for _, key := range []string{"jobs/o/r/1", "pr/o/r/2", "files/o/r/3", "run/o/r/4"} {
		c.Load(key, &v)
	}
	after := diskcache.ReadCacheStats()
	for _, surface := range []string{"jobs", "pr", "files", "run"} {
		if after.Misses[surface] != before.Misses[surface]+1 {
			t.Errorf("surface %q: misses = %d before, %d after, want a growth of 1",
				surface, before.Misses[surface], after.Misses[surface])
		}
	}
}
