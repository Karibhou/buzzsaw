package mergeq_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

const (
	base    = "main"
	ciDelay = 12 * time.Minute
	tick    = 30 * time.Second
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func setup(b, depth int, wait time.Duration) (*fake.Forge, *mergeq.Queue, *clock) {
	return setupCfg(mergeq.Config{BatchSize: b, Depth: depth, MaxWait: wait})
}

// setupCfg fills in Base and Now on cfg.
func setupCfg(cfg mergeq.Config) (*fake.Forge, *mergeq.Queue, *clock) {
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	f := fake.New(base, c.now, ciDelay)
	cfg.Base, cfg.Now = base, c.now
	return f, mergeq.New(f, cfg), c
}

func run(t *testing.T, q *mergeq.Queue, c *clock, d time.Duration) {
	t.Helper()
	for end := c.t.Add(d); c.t.Before(end); c.t = c.t.Add(tick) {
		if err := q.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// wantExposition fails the test when a Prometheus exposition is missing any
// wanted sample.
func wantExposition(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("exposition missing %q:\n%s", want, got)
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

// A merge notice that cannot be posted must not roll the landing back: the
// base branch already moved. The failure is counted and exposed, so a scrape
// shows landings whose notice was lost.
func TestLandCommentFailureCounted(t *testing.T) {
	tests := []struct {
		name string
		prs  int
	}{
		{"one PR", 1},
		{"a batch of PRs", 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, q, c := setup(4, 2, time.Minute)
			f.CommentErr = errors.New("403 Resource not accessible by integration")
			for i := 1; i <= tc.prs; i++ {
				addQueued(f, i, map[string]string{fmt.Sprintf("f%d", i): "x"}, 0)
			}
			run(t, q, c, 20*time.Minute)
			for i := 1; i <= tc.prs; i++ {
				if !f.Merged(i, base) {
					t.Fatalf("PR %d not merged; a failed notice must not roll back the landing", i)
				}
			}
			if s := q.Stats(); s.Landed != tc.prs || s.LandCommentErrors != tc.prs {
				t.Fatalf("want %d landings with %d lost notices, got %+v", tc.prs, tc.prs, s)
			}
			var sb strings.Builder
			q.Snapshot().WritePrometheus(&sb, "")
			want := fmt.Sprintf("buzzsaw_queue_land_comment_errors_total %d\n", tc.prs)
			if !strings.Contains(sb.String(), want) {
				t.Fatalf("missing %q in\n%s", want, sb.String())
			}
		})
	}
}

// rig is a fake host plus the queue (or lanes) driving it.
type rig struct {
	f      *fake.Forge
	c      *clock
	tick   func(context.Context) error
	baseOf func(n int) string
	bases  []string
	stats  func() mergeq.Stats
	// allowBacklog reports PRs still unmerged after the drain window instead of failing.
	allowBacklog bool
}

func singleRig(cfg mergeq.Config) rig {
	f, q, c := setupCfg(cfg)
	return rig{f: f, c: c, tick: q.Tick, baseOf: func(int) string { return base }, bases: []string{base}, stats: q.Stats}
}

// laneRig runs n lanes over one host; PR n goes to lane n%n.
func laneRig(t *testing.T, cfg mergeq.Config, n int) rig {
	t.Helper()
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	f := fake.New(base, c.now, ciDelay)
	root, _ := f.BaseTip(context.Background(), base)
	var lanes []mergeq.Lane
	var bases []string
	for i := 0; i < n; i++ {
		b := mergeq.LaneName(i)
		f.CreateRef(b, root)
		lanes = append(lanes, mergeq.Lane{Name: b, Base: b})
		bases = append(bases, b)
	}
	cfg.Now = c.now
	p, err := mergeq.NewPartitioned(f, mergeq.ByNumber(n), lanes, cfg)
	if err != nil {
		t.Fatal(err)
	}
	sum := func() mergeq.Stats {
		var s mergeq.Stats
		for i := range lanes {
			l := p.Queue(i).Stats()
			s.BatchesBuilt += l.BatchesBuilt
			s.Landed += l.Landed
		}
		return s
	}
	return rig{f: f, c: c, tick: p.Tick, baseOf: func(k int) string { return bases[k%n] }, bases: bases, stats: sum}
}

type simResult struct {
	merged, ejected, builds int
	backlog                 int // good PRs not merged within the drain window
	p90                     time.Duration
	mergesPerHr             float64
}

func (r simResult) buildsPerMerge() float64 { return float64(r.builds) / float64(r.merged) }

// simulate drives arrivals at ratePerHr for hours, with badRate of PRs failing.
func (r rig) simulate(t *testing.T, ratePerHr, hours, badRate float64) simResult {
	t.Helper()
	f, c := r.f, r.c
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
			f.AddPR(n, r.baseOf(n), files, 0)
			f.Enqueue(n)
			arrive[n] = c.t
			next = next.Add(interval)
		}
		if err := r.tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, b := range r.bases {
			for i := range f.MergedSet(b) {
				if _, ok := landed[i]; !ok {
					landed[i] = c.t
				}
			}
		}
		if !next.Before(arrivalEnd) && len(landed)+countFailed(f, n) == n {
			break
		}
	}
	t.Logf("end %s stats=%+v n=%d landed=%d", c.t.Sub(start), r.stats(), n, len(landed))
	var waits []time.Duration
	var res simResult
	for i := 1; i <= n; i++ {
		switch {
		case badSet[i]:
			if f.Merged(i, r.baseOf(i)) {
				t.Fatalf("bad PR %d reached base", i)
			}
			if !f.Failed(i) {
				if !r.allowBacklog {
					t.Fatalf("bad PR %d was left in queue", i)
				}
				res.backlog++
				continue
			}
			res.ejected++
		default:
			if !f.Merged(i, r.baseOf(i)) {
				if !r.allowBacklog {
					t.Fatalf("good PR %d never merged (queue stuck)", i)
				}
				res.backlog++
				continue
			}
			waits = append(waits, landed[i].Sub(arrive[i]))
		}
	}
	for _, b := range r.bases {
		if _, ok := f.BaseFiles(b)["bad"]; ok {
			t.Fatal("failing change reached base")
		}
	}
	sort.Slice(waits, func(i, j int) bool { return waits[i] < waits[j] })
	res.merged, res.builds = len(waits), f.Builds()
	res.p90 = waits[len(waits)*9/10]
	last := start
	for _, l := range landed {
		if l.After(last) {
			last = l
		}
	}
	res.mergesPerHr = float64(res.merged) / last.Sub(start).Hours()
	return res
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
	probe := singleRig(mergeq.Config{BatchSize: 6, Depth: 5, MaxWait: 3 * time.Minute}).simulate(t, peakRate, hours, 0.03)
	t.Logf("probe bad=0.03 merged=%d ejected=%d builds/merge=%.2f p90=%s mph=%.1f", probe.merged, probe.ejected, probe.buildsPerMerge(), probe.p90.Round(time.Second), probe.mergesPerHr)
	r := singleRig(mergeq.Config{BatchSize: 6, Depth: 5, MaxWait: 3 * time.Minute}).simulate(t, peakRate, hours, badRate)
	t.Logf("B=6 D=5: merged=%d ejected=%d builds=%d builds/merge=%.2f p90 wait=%s merges/hr=%.1f", r.merged, r.ejected, r.builds, r.buildsPerMerge(), r.p90.Round(time.Second), r.mergesPerHr)
	if r.ejected == 0 {
		t.Fatal("simulation must include failures")
	}
	// Known limit: at a 3% post-CI failure rate (probe above) sustained throughput falls to about 50/hr; see docs/design-merge-queue.md.
	if r.buildsPerMerge() > 0.35 {
		t.Fatalf("batching should cut builds well below 1 per merge, got %.2f", r.buildsPerMerge())
	}
	if r.mergesPerHr < 75 {
		t.Fatalf("queue sustained only %.1f merges/hr at an 86/hr offered load", r.mergesPerHr)
	}
	if r.p90 > 90*time.Minute {
		t.Fatalf("p90 wait %s", r.p90)
	}

	// Without batching the same offered load needs a build per PR and cannot
	// keep up at depth 4 with a 12 minute CI wall (4 builds per 12 min = 20/hr).
	u := singleRig(mergeq.Config{BatchSize: 1, Depth: 4, MaxWait: 3 * time.Minute}).simulate(t, peakRate, 1.0, 0)
	t.Logf("B=1 D=4: builds=%d merges/hr=%.1f", u.builds, u.mergesPerHr)
	if u.mergesPerHr >= 30 {
		t.Fatalf("unbatched queue should be capped near D*60/12=20/hr, got %.1f", u.mergesPerHr)
	}
}

// When a CI dispatch fails and the temp branch delete fails too, the counter
// climbs, the trigger error still propagates and names the leaked branch, and
// the exposition carries the family; once the delete succeeds again the
// counter stops climbing. The failed dispatch is counted in TriggerErrors and
// not in BatchesBuilt, so builds_total keeps counting only builds CI actually
// started.
func TestQueueTriggerCleanupErrorCounted(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	f := fake.New(base, c.now, ciDelay)
	df := &flakyDelete{Forge: f, fails: 1}
	errTrigger := errors.New("workflow_dispatch: 403")
	q := mergeq.New(df, mergeq.Config{Base: base, BatchSize: 2, Depth: 2, MaxWait: time.Minute,
		Now: c.now, Trigger: failTrigger{errTrigger}})
	addQueued(f, 1, map[string]string{"f1": "x"}, 0)
	addQueued(f, 2, map[string]string{"f2": "x"}, 0)
	err := q.Tick(context.Background())
	if !errors.Is(err, errTrigger) {
		t.Fatalf("tick error %v, want the trigger error", err)
	}
	if !strings.Contains(err.Error(), "delete buzzsaw/queue/") {
		t.Fatalf("tick error %v, want the failed delete named", err)
	}
	s := q.Stats()
	if s.CleanupErrors != 1 || s.TriggerErrors != 1 || s.BatchesBuilt != 0 {
		t.Fatalf("cleanup errors %d trigger errors %d builds %d, want 1, 1 and 0", s.CleanupErrors, s.TriggerErrors, s.BatchesBuilt)
	}
	var sb strings.Builder
	q.Snapshot().WritePrometheus(&sb, "")
	wantExposition(t, sb.String(),
		"buzzsaw_queue_cleanup_errors_total 1\n",
		"buzzsaw_queue_trigger_errors_total 1\n",
		"buzzsaw_queue_builds_total 0\n")
	// The next fill builds a fresh branch; its delete succeeds, so the error is
	// the trigger's alone and the counter stops climbing.
	err = q.Tick(context.Background())
	if !errors.Is(err, errTrigger) {
		t.Fatalf("second tick error %v, want the trigger error", err)
	}
	if strings.Contains(err.Error(), "delete ") {
		t.Fatalf("second tick error %v, want no delete failure", err)
	}
	if s := q.Stats(); s.CleanupErrors != 1 || s.TriggerErrors != 2 || s.BatchesBuilt != 0 {
		t.Fatalf("cleanup errors %d trigger errors %d builds %d after a good delete, want 1, 2 and 0", s.CleanupErrors, s.TriggerErrors, s.BatchesBuilt)
	}
}

// onceTrigger records the PRs of each dispatch and declines the next one when
// err is set.
type onceTrigger struct {
	err  error
	last []int
}

func (o *onceTrigger) Trigger(_ context.Context, t citrigger.Target) error {
	err := o.err
	o.err = nil
	if err == nil {
		o.last = t.PRs
	}
	return err
}

// A bisect half whose CI dispatch failed is built again as the same half, not
// dissolved into the pool where it would rebatch as the red batch.
func TestBisectGroupSurvivesTriggerFailure(t *testing.T) {
	tr := &onceTrigger{}
	f, q, c := setupCfg(mergeq.Config{BatchSize: 4, Depth: 1, MaxWait: time.Minute, Trigger: tr})
	queueWithOneBad(f, 4, 4)
	if err := q.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	errTrigger := errors.New("workflow_dispatch: 502")
	tr.err = errTrigger
	c.t = c.t.Add(ciDelay)
	if err := q.Tick(context.Background()); !errors.Is(err, errTrigger) {
		t.Fatalf("tick error %v, want the trigger error", err)
	}
	c.t = c.t.Add(tick)
	if err := q.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(tr.last); got != "[1 2]" {
		t.Fatalf("rebuilt PRs %s, want the first bisect half [1 2]", got)
	}
}

// startFailForge records the PRs of each temp ref built. It fails the base read
// that tipIn counts down to, and the next temp ref creation when refErr is set.
type startFailForge struct {
	*fake.Forge
	tipIn          int
	tipErr, refErr error
	last           []int
}

func (s *startFailForge) BaseTip(ctx context.Context, b string) (string, error) {
	if s.tipIn > 0 {
		if s.tipIn--; s.tipIn == 0 {
			return "", s.tipErr
		}
	}
	return s.Forge.BaseTip(ctx, b)
}

func (s *startFailForge) CreateTempRef(ctx context.Context, name, parent string, prs []forge.PR) (string, error) {
	if err := s.refErr; err != nil {
		s.refErr = nil
		return "", err
	}
	s.last = nil
	for _, p := range prs {
		s.last = append(s.last, p.Number)
	}
	return s.Forge.CreateTempRef(ctx, name, parent, prs)
}

// The bisect half also survives a host error before CI dispatch: reading the
// base tip or creating the temp ref.
func TestBisectGroupSurvivesStartFailure(t *testing.T) {
	errHost := errors.New("host: 502")
	for _, tc := range []struct {
		name string
		arm  func(*startFailForge)
	}{
		// The tick reads the tip once to validate the red batch; the second
		// read picks the parent of the first bisect half.
		{"base tip", func(s *startFailForge) { s.tipIn, s.tipErr = 2, errHost }},
		{"temp ref", func(s *startFailForge) { s.refErr = errHost }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
			f := fake.New(base, c.now, ciDelay)
			s := &startFailForge{Forge: f}
			q := mergeq.New(s, mergeq.Config{Base: base, Now: c.now, BatchSize: 4, Depth: 1, MaxWait: time.Minute})
			queueWithOneBad(f, 4, 4)
			if err := q.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			tc.arm(s)
			c.t = c.t.Add(ciDelay)
			if err := q.Tick(context.Background()); !errors.Is(err, errHost) {
				t.Fatalf("tick error %v, want the host error", err)
			}
			c.t = c.t.Add(tick)
			if err := q.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprint(s.last); got != "[1 2]" {
				t.Fatalf("rebuilt PRs %s, want the first bisect half [1 2]", got)
			}
		})
	}
}
