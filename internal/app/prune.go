package app

import (
	"maps"
	"path/filepath"
	"slices"
	"time"

	"github.com/hivecommons/buzzsaw/internal/capacity"
	"github.com/hivecommons/buzzsaw/internal/history"
)

// PruneTelemetry drops the process-wide per-repo state (open history stores,
// history write error counts, enrichment error counts, capacity managers) of every repo not in
// live, then closes the least recently used stores beyond maxStores (0 or less
// means no cap): one live repo can be requested with any number of branches,
// and each branch has its own store. A dropped store loses nothing that was
// saved, since the next panel for it reopens the file; a dropped count restarts
// from zero, which Prometheus treats as a counter reset.
func PruneTelemetry(live map[string]bool, maxStores int) {
	pruneStores(live, maxStores)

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
	storesMu.Lock()
	defer storesMu.Unlock()
	maps.DeleteFunc(stores, func(_ string, st *heldStore) bool { return !live[st.repo] })
	if maxStores <= 0 || len(stores) <= maxStores {
		return
	}
	oldestFirst := slices.SortedFunc(maps.Keys(stores), func(a, b string) int {
		return stores[a].used.Compare(stores[b].used)
	})
	for _, path := range oldestFirst[:len(stores)-maxStores] {
		delete(stores, path)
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
