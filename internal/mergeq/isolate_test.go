package mergeq_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
)

func isoCfg(b, d int) mergeq.Config {
	return mergeq.Config{BatchSize: b, Depth: d, MaxWait: maxWait, IsolateFailures: true, BisectFanout: 3}
}

// TestIsolateFailuresSimulation compares the legacy stacked bisect with
// isolation builds off the critical path on the in-memory host (12 minute CI
// wall, seed 86, 3 hours at the 250k peak). It is a simulation; simulate fails
// the test if a failing change reaches the base.
func TestIsolateFailuresSimulation(t *testing.T) {
	const (
		peak  = 86.0
		hours = 3.0
	)
	legacy := mergeq.Config{BatchSize: 6, Depth: 5, MaxWait: maxWait}
	for _, bad := range []float64{0.03, 0.05} {
		a := singleRig(legacy)
		a.allowBacklog = true
		ra := a.simulate(t, peak, hours, bad)
		b := singleRig(isoCfg(6, 5))
		b.allowBacklog = true
		rb := b.simulate(t, peak, hours, bad)
		t.Logf("SIMULATED bad=%.0f%% legacy: merges/hr=%.1f builds/merge=%.2f ejected=%d backlog=%d | isolate: merges/hr=%.1f builds/merge=%.2f ejected=%d backlog=%d",
			bad*100, ra.mergesPerHr, ra.buildsPerMerge(), ra.ejected, ra.backlog, rb.mergesPerHr, rb.buildsPerMerge(), rb.ejected, rb.backlog)
		if rb.backlog > ra.backlog {
			t.Fatalf("bad=%.2f: isolation left a larger backlog (%d) than the legacy bisect (%d)", bad, rb.backlog, ra.backlog)
		}
		if rb.ejected < ra.ejected {
			t.Fatalf("bad=%.2f: isolation ejected fewer bad PRs (%d) than legacy (%d)", bad, rb.ejected, ra.ejected)
		}
	}
}

// queueWithOneBad queues PRs 1..n, each adding its own file; PR bad also fails CI.
func queueWithOneBad(f *fake.Forge, n, bad int) {
	for i := 1; i <= n; i++ {
		files := map[string]string{fmt.Sprintf("f%d", i): "x"}
		if i == bad {
			files["bad"] = fake.FailMarker
		}
		addQueued(f, i, files, 0)
	}
}

func TestIsolationKeepsPoolLandingAndEjectsOnlyTheBadPR(t *testing.T) {
	cfg := isoCfg(4, 3)
	cfg.BisectFanout = 2
	f, q, c := setupCfg(cfg)
	queueWithOneBad(f, 8, 2)
	// After the red batch, PRs 5 to 8 land while PR 2 is still being isolated.
	run(t, q, c, 2*ciDelay+tick*4)
	for i := 5; i <= 8; i++ {
		if !f.Merged(i, base) {
			t.Fatalf("PR %d should land while the red batch is isolated", i)
		}
	}
	if f.Merged(2, base) || f.Failed(2) {
		t.Fatal("PR 2 should still be under isolation")
	}
	run(t, q, c, 3*time.Hour)
	for _, i := range []int{1, 3, 4} {
		if !f.Merged(i, base) {
			t.Fatalf("good PR %d from the red batch must still merge", i)
		}
	}
	if f.Merged(2, base) || !f.Failed(2) {
		t.Fatal("bad PR must be ejected, not merged")
	}
	if _, ok := f.BaseFiles(base)["bad"]; ok {
		t.Fatal("failing change reached base")
	}
	if s := q.Stats(); s.IsolationBuilds == 0 || s.Ejected != 1 {
		t.Fatalf("unexpected stats %+v", s)
	}
}

func TestKnownBadHeadIsNotBatchedAgain(t *testing.T) {
	f, q, c := setupCfg(isoCfg(1, 1))
	addQueued(f, 1, map[string]string{"bad": fake.FailMarker}, 0)
	run(t, q, c, 2*ciDelay)
	if !f.Failed(1) {
		t.Fatal("PR 1 should be ejected after failing alone")
	}
	builds := f.Builds()
	f.Enqueue(1) // same head again
	run(t, q, c, 2*ciDelay)
	if f.Builds() != builds || !f.Failed(1) || q.Stats().KnownBadEjected != 1 {
		t.Fatalf("same failing head must be ejected without a build: builds %d to %d, %+v", builds, f.Builds(), q.Stats())
	}
	f.Push(1, map[string]string{"bad": "fixed"})
	f.Enqueue(1)
	run(t, q, c, 2*ciDelay)
	if !f.Merged(1, base) {
		t.Fatal("a new head must get a fresh chance")
	}
}

func TestBuildCapBuildsRemainingMembersOneByOne(t *testing.T) {
	cfg := isoCfg(6, 1)
	cfg.MaxBisectBuilds = 1
	cfg.IsolationSlots = 6
	f, q, c := setupCfg(cfg)
	queueWithOneBad(f, 6, 5)
	run(t, q, c, ciDelay+2*tick+time.Minute)
	if got := q.Stats().IsolationBuilds; got != 6 {
		t.Fatalf("capped tree must build all 6 members at once, got %d isolation builds", got)
	}
	run(t, q, c, 3*time.Hour)
	if !f.Failed(5) || q.Stats().Ejected != 1 {
		t.Fatalf("only PR 5 should be ejected: %+v", q.Stats())
	}
}

func TestHeadChangeDuringIsolationReleasesTheGroup(t *testing.T) {
	cfg := isoCfg(2, 1)
	cfg.BisectFanout = 2
	f, q, c := setupCfg(cfg)
	addQueued(f, 1, map[string]string{"a": "1"}, 0)
	addQueued(f, 2, map[string]string{"bad": fake.FailMarker}, 0)
	run(t, q, c, ciDelay+2*tick+time.Minute)     // red pair is split, isolation builds running
	f.Push(2, map[string]string{"bad": "fixed"}) // the author fixes PR 2
	run(t, q, c, 3*time.Hour)
	if !f.Merged(1, base) || !f.Merged(2, base) || q.Stats().Ejected != 0 {
		t.Fatalf("fixed head must merge without ejection: %+v", q.Stats())
	}
}
