package mergeq_test

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
)

const (
	base    = "main"
	ciDelay = 12 * time.Minute
	tick    = 30 * time.Second
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func setup(b, depth int, wait time.Duration) (*fake.Forge, *mergeq.Queue, *clock) {
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	f := fake.New(base, c.now, ciDelay)
	q := mergeq.New(f, mergeq.Config{Base: base, BatchSize: b, Depth: depth, MaxWait: wait, Now: c.now})
	return f, q, c
}

func run(t *testing.T, q *mergeq.Queue, c *clock, d time.Duration) {
	t.Helper()
	for end := c.t.Add(d); c.t.Before(end); c.t = c.t.Add(tick) {
		if err := q.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func addQueued(f *fake.Forge, n int, files map[string]string, prio int) {
	f.AddPR(n, base, files, prio)
	f.Enqueue(n)
}

func TestBatchLandsInOneBuild(t *testing.T) {
	f, q, c := setup(4, 2, time.Minute)
	for i := 1; i <= 4; i++ {
		addQueued(f, i, map[string]string{fmt.Sprintf("f%d", i): "x"}, 0)
	}
	run(t, q, c, 20*time.Minute)
	for i := 1; i <= 4; i++ {
		if !f.Merged(i, base) {
			t.Fatalf("PR %d not merged", i)
		}
	}
	if s := q.Stats(); s.BatchesBuilt != 1 || s.Landed != 4 {
		t.Fatalf("want 1 build for 4 PRs, got %+v", s)
	}
	if len(f.Refs()) != 1 {
		t.Fatalf("temp refs leaked: %v", f.Refs())
	}
}

func TestBisectEjectsOnlyTheBadPR(t *testing.T) {
	f, q, c := setup(8, 1, time.Minute)
	for i := 1; i <= 8; i++ {
		files := map[string]string{fmt.Sprintf("f%d", i): "x"}
		if i == 6 {
			files["bad"] = fake.FailMarker
		}
		addQueued(f, i, files, 0)
	}
	run(t, q, c, 3*time.Hour)
	for i := 1; i <= 8; i++ {
		if i == 6 {
			if f.Merged(i, base) || !f.Failed(i) {
				t.Fatal("bad PR must be ejected, not merged")
			}
			continue
		}
		if !f.Merged(i, base) {
			t.Fatalf("PR %d should merge", i)
		}
	}
	if _, ok := f.BaseFiles(base)["bad"]; ok {
		t.Fatal("failing change reached base")
	}
	s := q.Stats()
	// 1 full batch + log2(8) levels of halves for the failing path, far below one build per PR.
	if s.Bisects < 3 || s.BatchesBuilt > 8 {
		t.Fatalf("unexpected bisect cost %+v", s)
	}
}

func TestHoldInvalidatesBatchAndPRIsLeftOut(t *testing.T) {
	f, q, c := setup(2, 2, time.Minute)
	addQueued(f, 1, map[string]string{"a": "1"}, 0)
	addQueued(f, 2, map[string]string{"b": "1"}, 0)
	run(t, q, c, 2*time.Minute)
	f.SetHold(2, true)
	run(t, q, c, 30*time.Minute)
	if !f.Merged(1, base) || f.Merged(2, base) {
		t.Fatal("PR 1 should land alone, held PR 2 must not")
	}
	if q.Stats().Invalidations == 0 {
		t.Fatal("hold should invalidate the in-flight batch")
	}
	f.SetHold(2, false)
	run(t, q, c, 30*time.Minute)
	if !f.Merged(2, base) {
		t.Fatal("released PR should land")
	}
}

func TestHeadChangeAndExternalPushRebuild(t *testing.T) {
	f, q, c := setup(1, 1, time.Minute)
	addQueued(f, 1, map[string]string{"a": "1"}, 0)
	run(t, q, c, 2*time.Minute)
	f.Push(1, map[string]string{"a": "2"}) // new head must be re-tested
	f.ExternalPush(base, map[string]string{"ext": "1"})
	run(t, q, c, 40*time.Minute)
	if !f.Merged(1, base) {
		t.Fatal("PR should land after rebuild")
	}
	if q.Stats().BatchesBuilt < 2 {
		t.Fatal("changed head and moved base must trigger a rebuild")
	}
	if f.BaseFiles(base)["a"] != "2" || f.BaseFiles(base)["ext"] != "1" {
		t.Fatalf("base lost a change: %v", f.BaseFiles(base))
	}
}

func TestConflictEjectsOnlyTheConflictingPR(t *testing.T) {
	f, q, c := setup(3, 1, time.Minute)
	addQueued(f, 1, map[string]string{"shared": "one"}, 0)
	addQueued(f, 2, map[string]string{"shared": "two"}, 0)
	addQueued(f, 3, map[string]string{"c": "1"}, 0)
	run(t, q, c, 30*time.Minute)
	if !f.Merged(1, base) || !f.Merged(3, base) || f.Merged(2, base) || !f.Failed(2) {
		t.Fatal("PR 2 must be ejected for conflict; 1 and 3 land")
	}
	if !strings.Contains(strings.Join(f.Comments(2), " "), "conflict") {
		t.Fatalf("author must be told why: %v", f.Comments(2))
	}
}

func TestPriorityAndPartialBatchFlush(t *testing.T) {
	f, q, c := setup(4, 1, 5*time.Minute)
	addQueued(f, 1, map[string]string{"a": "1"}, 0)
	run(t, q, c, 2*time.Minute)
	if q.InFlight() != 0 {
		t.Fatal("short batch must wait for MaxWait")
	}
	addQueued(f, 2, map[string]string{"b": "1"}, 100) // hotfix skips the wait
	run(t, q, c, time.Minute)
	if q.InFlight() != 1 {
		t.Fatal("priority PR should start a batch immediately")
	}
	run(t, q, c, 40*time.Minute)
	if !f.Merged(1, base) || !f.Merged(2, base) {
		t.Fatal("both should land")
	}
}

// simulate drives arrivals at ratePerHr for hours, with badRate of PRs failing.
func simulate(t *testing.T, b, depth int, ratePerHr float64, hours float64, badRate float64) (merged, bad, builds int, p90wait time.Duration, mph float64) {
	t.Helper()
	f, q, c := setup(b, depth, 3*time.Minute)
	rng := rand.New(rand.NewSource(86))
	start := c.t
	interval := time.Duration(float64(time.Hour) / ratePerHr)
	arrive := map[int]time.Time{}
	landed := map[int]time.Time{}
	badSet := map[int]bool{}
	next, n := start, 0
	arrivalEnd := start.Add(time.Duration(hours * float64(time.Hour)))
	deadline := arrivalEnd.Add(6 * time.Hour)
	for ; c.t.Before(deadline); c.t = c.t.Add(tick) {
		for n < 1<<20 && !next.After(c.t) && next.Before(arrivalEnd) {
			n++
			files := map[string]string{fmt.Sprintf("pr-%d", n): "x"}
			if rng.Float64() < badRate {
				files["bad"] = fake.FailMarker
				badSet[n] = true
			}
			addQueued(f, n, files, 0)
			arrive[n] = c.t
			next = next.Add(interval)
		}
		if err := q.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		for i := range f.MergedSet(base) {
			if _, ok := landed[i]; !ok {
				landed[i] = c.t
			}
		}
		if !next.Before(arrivalEnd) && len(landed)+countFailed(f, n) == n {
			break
		}
	}
	t.Logf("end %s stats=%+v inflight=%d n=%d landed=%d", c.t.Sub(start), q.Stats(), q.InFlight(), n, len(landed))
	var waits []time.Duration
	for i := 1; i <= n; i++ {
		switch {
		case badSet[i]:
			if f.Merged(i, base) || !f.Failed(i) {
				t.Fatalf("bad PR %d reached base or was left in queue", i)
			}
			bad++
		default:
			if !f.Merged(i, base) {
				t.Fatalf("good PR %d never merged (queue stuck)", i)
			}
			waits = append(waits, landed[i].Sub(arrive[i]))
		}
	}
	if _, ok := f.BaseFiles(base)["bad"]; ok {
		t.Fatal("failing change reached base")
	}
	sort.Slice(waits, func(i, j int) bool { return waits[i] < waits[j] })
	merged = len(waits)
	last := landed[0]
	for _, l := range landed {
		if l.After(last) {
			last = l
		}
	}
	mph = float64(merged) / last.Sub(start).Hours()
	return merged, bad, f.Builds(), waits[len(waits)*9/10], mph
}

func countFailed(f *fake.Forge, n int) int {
	c := 0
	for i := 1; i <= n; i++ {
		if f.Failed(i) {
			c++
		}
	}
	return c
}

func TestSimulate86PerHourWithFailures(t *testing.T) {
	const (
		peakRate = 86.0
		hours    = 3.0
		badRate  = 0.01 // failures that survive PR-level CI; bisect isolates them
	)
	for _, br := range []float64{0.03} {
		m, b, bu, p, x := simulate(t, 6, 5, peakRate, hours, br)
		t.Logf("probe bad=%.2f merged=%d ejected=%d builds/merge=%.2f p90=%s mph=%.1f", br, m, b, float64(bu)/float64(m), p.Round(time.Second), x)
	}
	merged, bad, builds, p90, mph := simulate(t, 6, 5, peakRate, hours, badRate)
	perMerge := float64(builds) / float64(merged)
	t.Logf("B=6 D=5: merged=%d ejected=%d builds=%d builds/merge=%.2f p90 wait=%s merges/hr=%.1f", merged, bad, builds, perMerge, p90.Round(time.Second), mph)
	if bad == 0 {
		t.Fatal("simulation must include failures")
	}
	// Known limit: at a 3% post-CI failure rate (probe above) sustained throughput falls to about 50/hr; see docs/design-merge-queue.md.
	if perMerge > 0.35 {
		t.Fatalf("batching should cut builds well below 1 per merge, got %.2f", perMerge)
	}
	if mph < 75 {
		t.Fatalf("queue sustained only %.1f merges/hr at an 86/hr offered load", mph)
	}
	if p90 > 90*time.Minute {
		t.Fatalf("p90 wait %s", p90)
	}

	// Without batching the same offered load needs a build per PR and cannot
	// keep up at depth 4 with a 12 minute CI wall (4 builds per 12 min = 20/hr).
	_, _, b1, _, mph1 := simulate(t, 1, 4, peakRate, 1.0, 0)
	t.Logf("B=1 D=4: builds=%d merges/hr=%.1f", b1, mph1)
	if mph1 >= 30 {
		t.Fatalf("unbatched queue should be capped near D*60/12=20/hr, got %.1f", mph1)
	}
}
