package unstick

import (
	"testing"

	"github.com/hivecommons/buzzsaw/internal/diskcache"
)

// TestChecksSurfaceRegistered covers this package's half of the surface
// registry: the checks cache key prefix is registered at init, so a settled
// checks result read through a disk cache is counted under its own label in
// /metrics rather than landing under "other". The counters are
// process-wide, so the assertion compares a snapshot taken before the read
// with one taken after.
func TestChecksSurfaceRegistered(t *testing.T) {
	before := diskcache.ReadCacheStats()
	c := diskcache.DirCache{Dir: t.TempDir()}
	var settled []Check
	c.Load("unstick/checks/o/r/deadbeef", &settled)
	after := diskcache.ReadCacheStats()
	if want := before.Misses["unstick_checks"] + 1; after.Misses["unstick_checks"] != want {
		t.Errorf("misses under unstick_checks = %d after the read, want %d", after.Misses["unstick_checks"], want)
	}
}
