package mergeq_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
)

// intSetupDefs builds a fake host with the lane branches at the trunk tip, the
// lane queues and the integration queue landing on the trunk.
func intSetupDefs(t *testing.T, defs []mergeq.Lane, route mergeq.Router, cfg mergeq.Config) (*fake.Forge, *clock, *mergeq.Partitioned, *mergeq.Integrator) {
	t.Helper()
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	f := fake.New(base, c.now, ciDelay)
	root, _ := f.BaseTip(context.Background(), base)
	for _, d := range defs {
		f.CreateRef(d.Base, root)
	}
	cfg.Now = c.now
	p, err := mergeq.NewPartitioned(f, route, defs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	integ, err := mergeq.NewIntegrator(f, base, defs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return f, c, p, integ
}

// intSetup is intSetupDefs with n lanes named lane-0..lane-(n-1).
func intSetup(t *testing.T, n int, route mergeq.Router) (*fake.Forge, *clock, *mergeq.Partitioned, *mergeq.Integrator, []mergeq.Lane) {
	t.Helper()
	var defs []mergeq.Lane
	for i := 0; i < n; i++ {
		defs = append(defs, mergeq.Lane{Name: mergeq.LaneName(i), Base: mergeq.LaneName(i)})
	}
	f, c, p, integ := intSetupDefs(t, defs, route, mergeq.Config{BatchSize: 2, Depth: 2, MaxWait: time.Minute})
	return f, c, p, integ, defs
}

// tickBoth advances the lanes and the integration queue one tick at a time.
func tickBoth(t *testing.T, p *mergeq.Partitioned, integ *mergeq.Integrator, c *clock, d time.Duration) {
	t.Helper()
	for end := c.t.Add(d); c.t.Before(end); c.t = c.t.Add(tick) {
		if err := p.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := integ.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPathRoutedLanesAndIntegrationLandEverything is the issue 69 acceptance
// slice at small scale: PRs routed by the files they touch land on lane
// branches, and the integration queue merges the lane branches into the trunk.
func TestPathRoutedLanesAndIntegrationLandEverything(t *testing.T) {
	r := pathIntRig(t, mergeq.Config{BatchSize: 2, Depth: 2, MaxWait: time.Minute}, 2)
	const prs = 10
	for n := 1; n <= prs; n++ {
		r.f.AddPR(n, r.baseOf(n), r.fileFor(n), 0)
		r.f.Enqueue(n)
	}
	for end := r.c.t.Add(3 * time.Hour); r.c.t.Before(end); r.c.t = r.c.t.Add(tick) {
		if err := r.tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= prs; n++ {
		if !r.f.Merged(n, base) {
			t.Fatalf("PR %d (files %v) never reached the trunk through its lane", n, r.fileFor(n))
		}
	}
}

func TestIntegratorMergesLaneBranchesIntoTheTrunk(t *testing.T) {
	const n = 2
	f, c, p, integ, defs := intSetup(t, n, mergeq.ByNumber(n))
	for i := 1; i <= 6; i++ {
		lane := defs[i%n]
		f.AddPR(i, lane.Base, map[string]string{fmt.Sprintf("f%d", i): "x"}, 0)
		f.Enqueue(i)
	}
	tickBoth(t, p, integ, c, 2*time.Hour)
	for i := 1; i <= 6; i++ {
		if !f.Merged(i, base) {
			t.Fatalf("PR %d never reached the trunk through its lane", i)
		}
	}
	if s := integ.Stats(); s.Landed == 0 || s.GreenBatches == 0 {
		t.Fatalf("integration queue never landed a lane batch: %+v", s)
	}
	for _, r := range f.Refs() {
		if strings.HasPrefix(r, "buzzsaw/queue/") {
			t.Fatalf("temp branch left behind: %s", r)
		}
	}
}

func TestIntegratorParksARedLaneUntilItsBranchMoves(t *testing.T) {
	const n = 2
	f, c, p, integ, defs := intSetup(t, n, mergeq.ByNumber(n))
	// Lane 0 holds a change that is green alone but red once lane 1 lands.
	f.Fail = func(files map[string]string) bool {
		return files["only"] == "1" && files["together"] == "1"
	}
	f.AddPR(2, defs[0].Base, map[string]string{"only": "1"}, 0) // 2 % 2 = 0: lane 0
	f.AddPR(1, defs[1].Base, map[string]string{"together": "1"}, 0)
	f.Enqueue(1)
	f.Enqueue(2)
	tickBoth(t, p, integ, c, 3*time.Hour)
	// Each lane landed its PR; together they are red, so the integration
	// queue bisects, lands one lane and parks the other.
	if !f.Merged(1, defs[1].Base) || !f.Merged(2, defs[0].Base) {
		t.Fatal("both PRs must land on their lane branches")
	}
	merged1, merged2 := f.Merged(1, base), f.Merged(2, base)
	if merged1 == merged2 {
		t.Fatalf("exactly one lane must be integrated, got %v and %v", merged1, merged2)
	}
	s := integ.Stats()
	if s.RedBatches == 0 || s.Ejected == 0 {
		t.Fatalf("the red combination must be bisected and a lane parked: %+v", s)
	}
	// A new change on the parked lane moves its branch, so integration retries.
	parked := defs[0]
	if merged2 {
		parked = defs[1]
	}
	f.AddPR(3, parked.Base, map[string]string{"fresh": "1"}, 0)
	f.Enqueue(3)
	tickBoth(t, p, integ, c, 3*time.Hour)
	// The retry is still red against the landed lane, so it parks again.
	if f.Merged(3, base) {
		t.Fatal("the retried lane is still red with the landed lane and must stay parked")
	}
}

func TestIntegratorRejectsCollidingLanes(t *testing.T) {
	f, _, _, _, defs := intSetup(t, 2, mergeq.ByNumber(2))
	if _, err := mergeq.NewIntegrator(nil, base, defs, mergeq.Config{}); err == nil {
		t.Fatal("a nil forge must be rejected")
	}
	integration := mergeq.Lane{Name: "integration", Base: "x"}
	if _, err := mergeq.NewIntegrator(f, base, append(defs, integration), mergeq.Config{}); err == nil {
		t.Fatal("a lane named integration must be rejected: its temp branches would collide")
	}
	if _, err := mergeq.NewIntegrator(f, base, []mergeq.Lane{{Name: "a", Base: "x"}, {Name: "a", Base: "y"}}, mergeq.Config{}); err == nil {
		t.Fatal("duplicate lane names must be rejected")
	}
}
