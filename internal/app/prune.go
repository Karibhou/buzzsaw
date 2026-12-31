package app

import (
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/capacity"
	"github.com/hivecommons/buzzsaw/internal/history"
	"github.com/hivecommons/buzzsaw/internal/repostats"
)

// PruneTelemetry drops the process-wide per-repo state (open history and
// repo-stats stores, history write error counts, enrichment error counts,
// capacity managers) of every repo not in
// live, then closes the least recently used stores beyond maxStores (0 or less
// means no cap): one live repo can be requested with any number of branches,
// and each branch has its own store. A dropped store loses nothing that was
// saved, since the next panel for it reopens the file and so does every read
// of the repo-stats view; a dropped count restarts
// from zero, which Prometheus treats as a counter reset.
func PruneTelemetry(live map[string]bool, maxStores int) {
	pruneStores(live, maxStores)
	pruneRepoStatsStores(live, maxStores)

	historyErrsMu.Lock()
	maps.DeleteFunc(historyErrs, func(repo string, _ uint64) bool { return !live[repo] })
	historyErrsMu.Unlock()

	enrichErrsMu.Lock()
	maps.DeleteFunc(enrichErrs, func(repo string, _ map[string]uint64) bool { return !live[repo] })
	enrichErrsMu.Unlock()

	pruneCapacityManagers(live)
}

// pruneCapacityManagers drops the capacity managers of every repo not in live.
// A dropped manager loses nothing saved: the next panel for the repo rebuilds
// it from its state file. Its filing error count restarts from zero, a counter
// reset to Prometheus.
func pruneCapacityManagers(live map[string]bool) {
	capacityMu.Lock()
	defer capacityMu.Unlock()
	maps.DeleteFunc(capacityManagers, func(_ string, m *capacity.Manager) bool { return !live[m.Repo] })
}

func pruneStores(live map[string]bool, maxStores int) {
	pruneHeld(&storesMu, stores, live, maxStores)
}

// heldEntry is a per-repository store PruneTelemetry can drop: the repo it
// belongs to and when it was last used.
type heldEntry interface {
	heldRepo() string
	heldUsed() time.Time
}

// pruneHeld drops the entries of every repository not in live, then the least
// recently used beyond maxStores (0 or less means no cap). A dropped store
// loses nothing that was saved, since the next panel for its repo reopens the
// file.
func pruneHeld[T heldEntry](mu *sync.Mutex, held map[string]T, live map[string]bool, maxStores int) {
	mu.Lock()
	defer mu.Unlock()
	maps.DeleteFunc(held, func(_ string, h T) bool { return !live[h.heldRepo()] })
	if maxStores <= 0 || len(held) <= maxStores {
		return
	}
	oldestFirst := slices.SortedFunc(maps.Keys(held), func(a, b string) int {
		return held[a].heldUsed().Compare(held[b].heldUsed())
	})
	for _, key := range oldestFirst[:len(held)-maxStores] {
		delete(held, key)
	}
}

// HistoryStoresHeld returns the number of history stores held in memory, for
// the /metrics exposition.
func HistoryStoresHeld() int {
	storesMu.Lock()
	defer storesMu.Unlock()
	return len(stores)
}

// SweepHistoryFiles removes expired files (see history.Sweep) from the history
// directory of every open store. A failure is logged and retried on the next
// call.
func SweepHistoryFiles(now time.Time) {
	storesMu.Lock()
	held := make(map[string]bool, len(stores))
	dirs := map[string]bool{}
	for path := range stores {
		held[path] = true
		dirs[filepath.Dir(path)] = true
	}
	storesMu.Unlock()
	for dir := range dirs {
		if err := history.Sweep(dir, now, history.RetentionFromEnv(), held); err != nil {
			historyLogf("history sweep failed dir=%s: %v", dir, err)
		}
	}
}

// SweepRepoStatsFiles removes store files whose data has all left the window
// (see repostats.Sweep) from every repo-stats directory a store was opened
// in, including directories whose stores the idle sweep has since pruned, so
// files for repositories that stop being requested do not accumulate forever.
// A failure is logged and retried on the next call.
func SweepRepoStatsFiles(now time.Time) {
	repoStatsMu.Lock()
	held := make(map[string]bool, len(repoStatsStores))
	for _, h := range repoStatsStores {
		held[h.path] = true
	}
	dirs := slices.Collect(maps.Keys(repoStatsDirs))
	repoStatsMu.Unlock()
	for _, dir := range dirs {
		if err := repostats.Sweep(dir, now, repostats.WindowFromEnv(), held); err != nil {
			repoStatsLogf("repo stats sweep failed dir=%s: %v", dir, err)
		}
	}
}
