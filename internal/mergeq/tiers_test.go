package mergeq_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

const maxWait = 3 * time.Minute

// simTiersEnv enables the long tier simulations that back the numbers in
// docs/design-merge-queue.md: BUZZSAW_SIM_TIERS=1 go test ./internal/mergeq -run SimulateTier -v
const simTiersEnv = "BUZZSAW_SIM_TIERS"

func TestTierPresetsApplyAndLimitsAreStated(t *testing.T) {
	for _, n := range mergeq.TierNames() {
		tr, err := mergeq.TierByName(n)
		if err != nil {
			t.Fatal(err)
		}
		cfg := tr.Apply(mergeq.Config{Base: "x"})
		if cfg.BatchSize != tr.BatchSize || cfg.Depth != tr.Depth || cfg.Base != "x" {
			t.Errorf("%s: Apply = %+v", n, cfg)
		}
		if !strings.Contains(tr.Status, "simulated") {
			t.Errorf("%s: status must say what is simulated: %q", n, tr.Status)
		}
		if tr.Lanes > 1 && !strings.Contains(tr.Status, "integration lane") {
			t.Errorf("%s: multi-lane tiers must mention the integration lane: %q", n, tr.Status)
		}
	}
	if _, err := mergeq.TierByName("10m"); err == nil {
		t.Fatal("unknown tier must be an error")
	}
}

func TestOrphanBranchesFromACrashedRunAreCleanedAndNamesDoNotCollide(t *testing.T) {
	f, q, c := setupCfg(mergeq.Config{BatchSize: 2, Depth: 1, MaxWait: time.Minute, RunID: "new"})
	tip, _ := f.BaseTip(context.Background(), base)
	f.CreateRef("buzzsaw/queue/old-1", tip)
	f.CreateRef("buzzsaw/queue/new-1", tip) // same name the first batch would use
	f.CreateRef("other/keep", tip)
	addQueued(f, 1, map[string]string{"a": "1"}, 0)
	addQueued(f, 2, map[string]string{"b": "1"}, 0)
	run(t, q, c, 20*time.Minute)
	if !f.Merged(1, base) || !f.Merged(2, base) {
		t.Fatal("PRs must land despite leftover branches")
	}
	if got := q.Stats().OrphansRemoved; got != 2 {
		t.Fatalf("removed %d orphans, want 2", got)
	}
	for _, r := range f.Refs() {
		if strings.HasPrefix(r, "buzzsaw/queue/") {
			t.Fatalf("temp branch left behind: %s", r)
		}
	}
	if _, ok := f.RefSHA("other/keep"); !ok {
		t.Fatal("branches outside the prefix must not be touched")
	}
}

func TestAdaptiveBatchShrinksOnRedAndRegrows(t *testing.T) {
	f, q, c := setupCfg(mergeq.Config{BatchSize: 4, Depth: 1, MaxWait: time.Minute, AdaptiveBatch: true, MinBatch: 1})
	addQueued(f, 1, map[string]string{"bad": fake.FailMarker}, 0)
	for i := 2; i <= 8; i++ {
		addQueued(f, i, map[string]string{string(rune('a' + i)): "x"}, 0)
	}
	shrunk := false
	for end := c.t.Add(3 * time.Hour); c.t.Before(end); c.t = c.t.Add(tick) {
		if err := q.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if q.Snapshot().BatchTarget < 4 {
			shrunk = true
		}
	}
	if !shrunk {
		t.Fatal("a red batch must shrink the target")
	}
	if !f.Failed(1) {
		t.Fatal("culprit must be ejected")
	}
	for i := 2; i <= 8; i++ {
		if !f.Merged(i, base) {
			t.Fatalf("PR %d not merged", i)
		}
	}
	if got := q.Snapshot().BatchTarget; got != 4 {
		t.Fatalf("target should regrow to 4 after greens, got %d", got)
	}
}

func TestParallelBisectLandsGreenHalfWhileRedHalfIsIsolated(t *testing.T) {
	f, q, c := setupCfg(mergeq.Config{BatchSize: 4, Depth: 4, MaxWait: time.Minute, ParallelBisect: true})
	addQueued(f, 1, map[string]string{"bad": fake.FailMarker}, 0)
	for i := 2; i <= 4; i++ {
		addQueued(f, i, map[string]string{string(rune('a' + i)): "x"}, 0)
	}
	run(t, q, c, 2*time.Hour)
	if !f.Failed(1) || f.Merged(1, base) {
		t.Fatal("culprit must be ejected and never land")
	}
	for i := 2; i <= 4; i++ {
		if !f.Merged(i, base) {
			t.Fatalf("PR %d not merged", i)
		}
	}
	if _, ok := f.BaseFiles(base)["bad"]; ok {
		t.Fatal("failing change reached base")
	}
	if q.Stats().Bisects == 0 {
		t.Fatal("expected a bisect")
	}
}

func TestPartitionedLanesLandOnTheirOwnBases(t *testing.T) {
	r := laneRig(t, mergeq.Config{BatchSize: 2, Depth: 2, MaxWait: time.Minute}, 3)
	for n := 1; n <= 9; n++ {
		r.f.AddPR(n, r.baseOf(n), map[string]string{string(rune('a' + n)): "x"}, 0)
		r.f.Enqueue(n)
	}
	for end := r.c.t.Add(time.Hour); r.c.t.Before(end); r.c.t = r.c.t.Add(tick) {
		if err := r.tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= 9; n++ {
		if !r.f.Merged(n, r.baseOf(n)) {
			t.Fatalf("PR %d not merged on %s", n, r.baseOf(n))
		}
	}
	if _, err := mergeq.NewPartitioned(r.f, mergeq.ByNumber(2), []mergeq.Lane{{Name: "a", Base: "x"}, {Name: "a", Base: "y"}}, mergeq.Config{}); err == nil {
		t.Fatal("duplicate lane names must be rejected")
	}
}

func TestSnapshotPrometheus(t *testing.T) {
	f, q, c := setup(2, 1, time.Minute)
	addQueued(f, 1, map[string]string{"a": "1"}, 0)
	addQueued(f, 2, map[string]string{"b": "1"}, 0)
	f.SetHold(2, true)
	run(t, q, c, 2*time.Minute)
	var buf bytes.Buffer
	q.Snapshot().WritePrometheus(&buf, "lane-0")
	for _, want := range []string{`buzzsaw_queue_held{lane="lane-0"} 1`, `buzzsaw_queue_queued{lane="lane-0"} 1`, "# TYPE buzzsaw_queue_builds_total counter"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, buf.String())
		}
	}
}

var _ forge.RefLister = (*fake.Forge)(nil)

type simCase struct {
	name  string
	rig   func(t *testing.T) rig
	rate  float64
	bad   float64
	hours float64
}

// mixedEvery is the arrival interval of PRs that touch two areas, so they
// route to the mixed lane.
const mixedEvery = 5

// lanesIntRig runs n number-routed lanes plus the integration queue landing
// on the trunk.
func lanesIntRig(t *testing.T, cfg mergeq.Config, n int) rig {
	t.Helper()
	defs := make([]mergeq.Lane, n)
	bases := make([]string, n)
	for i := range defs {
		defs[i] = mergeq.Lane{Name: mergeq.LaneName(i), Base: mergeq.LaneName(i)}
		bases[i] = defs[i].Base
	}
	f, c, p, integ := intSetupDefs(t, defs, mergeq.ByNumber(n), cfg)
	return intRig(f, c, p, integ, defs, func(k int) string { return bases[k%n] })
}

// pathIntRig runs one lane per area plus a mixed lane, routed by the files a
// PR touches, plus the integration queue landing on the trunk. Every
// mixedEvery-th PR touches two areas and routes to the mixed lane.
func pathIntRig(t *testing.T, cfg mergeq.Config, areas int) rig {
	t.Helper()
	defs := make([]mergeq.Lane, areas+1)
	rules := make([]mergeq.PathPatternRule, 0, areas+1)
	for a := 0; a < areas; a++ {
		name := fmt.Sprintf("area-%d", a)
		defs[a] = mergeq.Lane{Name: name, Base: name}
		rules = append(rules, mergeq.PathPatternRule{Pattern: "/" + name + "/**", Lane: name})
	}
	const mixed = "mixed"
	defs[areas] = mergeq.Lane{Name: mixed, Base: mixed}
	rules = append(rules, mergeq.PathPatternRule{Pattern: "*", Lane: mixed})
	f, c, p, integ := intSetupDefs(t, defs, mergeq.ByPathPatterns(rules, mixed), cfg)
	baseOf := func(n int) string {
		if n%mixedEvery == 0 {
			return mixed
		}
		return defs[n%areas].Base
	}
	r := intRig(f, c, p, integ, defs, baseOf)
	r.fileFor = func(n int) map[string]string {
		files := map[string]string{fmt.Sprintf("area-%d/file-%d", n%areas, n): "x"}
		if n%mixedEvery == 0 {
			files[fmt.Sprintf("area-%d/file-%d", (n+1)%areas, n)] = "x"
		}
		return files
	}
	r.badFile = func(n int) string { return fmt.Sprintf("area-%d/bad-%d", n%areas, n) }
	return r
}

// intRig assembles a rig over lanes already built by intSetupDefs.
func intRig(f *fake.Forge, c *clock, p *mergeq.Partitioned, integ *mergeq.Integrator, defs []mergeq.Lane, baseOf func(int) string) rig {
	bases := make([]string, len(defs))
	for i, d := range defs {
		bases[i] = d.Base
	}
	sum := func() mergeq.Stats {
		var s mergeq.Stats
		for i := range defs {
			l := p.Queue(i).Stats()
			s.BatchesBuilt += l.BatchesBuilt
			s.Landed += l.Landed
		}
		s.BatchesBuilt += integ.Stats().BatchesBuilt
		return s
	}
	return rig{f: f, c: c,
		tick: func(ctx context.Context) error {
			if err := p.Tick(ctx); err != nil {
				return err
			}
			return integ.Tick(ctx)
		},
		baseOf: baseOf, bases: bases, stats: sum}
}

// TestSimulateTiers prints the simulated numbers quoted in the design doc.
// They are simulation on the in-memory host with a 12 minute CI wall, not
// measurements of a real repository.
func TestSimulateTiers(t *testing.T) {
	if os.Getenv(simTiersEnv) == "" {
		t.Skip("set " + simTiersEnv + "=1 to run the long tier simulations")
	}
	one := func(cfg mergeq.Config) func(*testing.T) rig { return func(*testing.T) rig { return singleRig(cfg) } }
	lanes := func(n int) func(*testing.T) rig {
		return func(t *testing.T) rig {
			return laneRig(t, mergeq.Config{BatchSize: 6, Depth: 5, MaxWait: maxWait}, n)
		}
	}
	plain := func(b, d int) mergeq.Config { return mergeq.Config{BatchSize: b, Depth: d, MaxWait: maxWait} }
	var cases []simCase
	for _, bad := range []float64{0.01, 0.03} {
		cases = append(cases,
			simCase{"250k B6D5", one(plain(6, 5)), 86, bad, 3},
			simCase{"250k B6D5 parallel-bisect", one(mergeq.Config{BatchSize: 6, Depth: 5, MaxWait: maxWait, ParallelBisect: true}), 86, bad, 3},
			simCase{"250k B6D5 adaptive", one(mergeq.Config{BatchSize: 6, Depth: 5, MaxWait: maxWait, AdaptiveBatch: true, MinBatch: 2}), 86, bad, 3},
			simCase{"1M B8D11 one lane", one(plain(8, 11)), 342, bad, 3},
			simCase{"1M 4 lanes of 250k", lanes(4), 342, bad, 3},
			simCase{"1M 4 lanes + integration", func(t *testing.T) rig { return lanesIntRig(t, plain(6, 5), 4) }, 342, bad, 3},
			simCase{"1M 4 path lanes + integration", func(t *testing.T) rig { return pathIntRig(t, plain(6, 5), 3) }, 342, bad, 3},
			simCase{"5M 20 lanes of 250k", lanes(20), 1712, bad, 3},
			simCase{"5M 20 lanes + integration", func(t *testing.T) rig { return lanesIntRig(t, plain(6, 5), 20) }, 1712, bad, 3})
	}
	for _, bad := range []float64{0, 0.002, 0.005} {
		cases = append(cases, simCase{"1M B8D11 one lane", one(plain(8, 11)), 342, bad, 3})
	}
	for _, c := range cases {
		rg := c.rig(t)
		rg.allowBacklog = true
		r := rg.simulate(t, c.rate, c.hours, c.bad)
		t.Logf("SIMULATED %-28s offered=%4.0f/hr post-CI-fail=%.1f%% merges/hr=%6.1f builds/merge=%.2f p90-wait=%s unmerged-after-6h-drain=%d",
			c.name, c.rate, c.bad*100, r.mergesPerHr, r.buildsPerMerge(), r.p90.Round(time.Minute), r.backlog)
	}
}
