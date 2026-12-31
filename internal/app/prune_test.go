package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/capacity"
	"github.com/hivecommons/buzzsaw/internal/history"
)

// resetStores empties the process-wide store registry around a test.
func resetStores(t *testing.T) {
	t.Helper()
	PruneTelemetry(nil, 0)
	t.Cleanup(func() { PruneTelemetry(nil, 0) })
}

func TestPruneTelemetry(t *testing.T) {
	const live, gone = "o/live", "o/gone"
	resetStores(t)
	dir := t.TempDir()
	for _, repo := range []string{live, gone} {
		s := Source{Repo: repo, CacheDir: dir}
		s.historyStore()
		s.noteHistoryError(errors.New("disk full"))
		s.noteEnrichError(enrichIssues, errors.New("forbidden"))
	}
	PruneTelemetry(map[string]bool{live: true}, 0)

	if n := HistoryStoresHeld(); n != 1 {
		t.Errorf("stores held = %d, want 1", n)
	}
	writes, enrich := HistoryWriteErrors(), PanelEnrichErrors()
	if writes[live] != 1 || enrich[live][enrichIssues] != 1 {
		t.Errorf("live repo lost its counts: %v %v", writes, enrich)
	}
	if _, ok := writes[gone]; ok {
		t.Errorf("history error count kept for a dropped repo: %v", writes)
	}
	if _, ok := enrich[gone]; ok {
		t.Errorf("enrich error count kept for a dropped repo: %v", enrich)
	}
}

// One live repo requested with many branches must not hold a store for each,
// and a store dropped by the cap must come back with its data.
func TestPruneTelemetryCapsStoresPerBranch(t *testing.T) {
	resetStores(t)
	src := Source{Repo: "o/branches", CacheDir: t.TempDir()}
	branch := func(b string) *history.Store {
		s := src
		s.Branch = b
		return s.historyStore()
	}
	first := branch("a")
	if err := first.Record(histNow, map[string]float64{history.MergesPerHr: 1}); err != nil {
		t.Fatal(err)
	}
	second := branch("b")
	third := branch("c")
	// Pin the order rather than rely on the clock's resolution.
	storesMu.Lock()
	for _, st := range stores {
		switch st.Store {
		case first:
			st.used = histNow
		case second:
			st.used = histNow.Add(time.Minute)
		case third:
			st.used = histNow.Add(time.Hour)
		}
	}
	storesMu.Unlock()

	PruneTelemetry(map[string]bool{src.Repo: true}, 2)
	if n := HistoryStoresHeld(); n != 2 {
		t.Fatalf("stores held = %d, want the cap of 2", n)
	}
	if branch("b") != second || branch("c") != third {
		t.Error("a recently used store was dropped before the oldest")
	}
	if again := branch("a"); again == first || again.Empty() {
		t.Error("the oldest store must be dropped and reopen with its saved data")
	}
}

func TestSweepHistoryFiles(t *testing.T) {
	resetStores(t)
	s := Source{Repo: "o/held", CacheDir: t.TempDir()}
	if err := s.historyStore().Record(histNow, map[string]float64{history.MergesPerHr: 1}); err != nil {
		t.Fatal(err)
	}
	expired := filepath.Join(s.CacheDir, "history", "o__expired@.json")
	if err := os.WriteFile(expired, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	SweepHistoryFiles(time.Now().Add(2 * history.RetentionFromEnv()))
	if _, err := os.Stat(expired); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expired store file kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.CacheDir, "history", "o__held@.json")); err != nil {
		t.Errorf("file of an open store removed: %v", err)
	}
}

func TestPruneTelemetryDropsCapacityManagers(t *testing.T) {
	capacityMu.Lock()
	capacityManagers["o/live|p"] = &capacity.Manager{Repo: "o/live"}
	capacityManagers["o/gone|p"] = &capacity.Manager{Repo: "o/gone"}
	capacityMu.Unlock()
	t.Cleanup(func() { PruneTelemetry(nil, 0) })
	PruneTelemetry(map[string]bool{"o/live": true}, 0)
	capacityMu.Lock()
	defer capacityMu.Unlock()
	if _, ok := capacityManagers["o/live|p"]; !ok {
		t.Error("live repo's capacity manager was pruned")
	}
	if _, ok := capacityManagers["o/gone|p"]; ok {
		t.Error("capacity manager of a repo not live was kept")
	}
}

func TestSweepCapacityFiles(t *testing.T) {
	t.Cleanup(func() { PruneTelemetry(nil, 0) })
	dir := t.TempDir()
	held := capacity.StatePath(dir, "o/held")
	gone := capacity.StatePath(dir, "o/gone")
	capacityMu.Lock()
	capacityManagers["o/held|"+held] = &capacity.Manager{Repo: "o/held", StatePath: held}
	capacityManagers["o/gone|"+gone] = &capacity.Manager{Repo: "o/gone", StatePath: gone}
	capacityDirs[capacity.StateDir(dir)] = true
	capacityMu.Unlock()
	t.Cleanup(func() {
		capacityMu.Lock()
		delete(capacityDirs, capacity.StateDir(dir))
		capacityMu.Unlock()
	})
	for _, p := range []string{held, gone} {
		if err := capacity.SaveState(p, capacity.State{}); err != nil {
			t.Fatal(err)
		}
	}
	// The gone repo leaves the panel cache; its file must still be swept.
	PruneTelemetry(map[string]bool{"o/held": true}, 0)
	SweepCapacityFiles(time.Now().Add(2 * capacity.StateRetentionFromEnv()))
	if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expired state file of a pruned manager kept: %v", err)
	}
	if _, err := os.Stat(held); err != nil {
		t.Errorf("state file of a held manager removed: %v", err)
	}
}
