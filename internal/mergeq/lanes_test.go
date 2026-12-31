package mergeq_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
)

// listRecorder counts the ListQueued calls a lane's forge wrapper sees.
type listRecorder struct {
	forge.Forge
	bases []string
}

func (l *listRecorder) ListQueued(ctx context.Context, base string) ([]forge.PR, error) {
	l.bases = append(l.bases, base)
	return l.Forge.ListQueued(ctx, base)
}

// laneSetup builds a fake host with n lane branches at the trunk tip.
func laneSetup(n int) (*fake.Forge, *clock, []mergeq.Lane) {
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	f := fake.New(base, c.now, ciDelay)
	root, _ := f.BaseTip(context.Background(), base)
	var defs []mergeq.Lane
	for i := 0; i < n; i++ {
		name := mergeq.LaneName(i)
		f.CreateRef(name, root)
		defs = append(defs, mergeq.Lane{Name: name, Base: name})
	}
	return f, c, defs
}

func TestNewPartitionedFuncWrapsEachLaneWithItsOwnForge(t *testing.T) {
	const n = 3
	f, c, defs := laneSetup(n)
	wrappers := map[string]*listRecorder{}
	for _, d := range defs {
		wrappers[d.Name] = &listRecorder{Forge: f}
	}
	cfg := mergeq.Config{BatchSize: 2, Depth: 1, MaxWait: time.Minute, Now: c.now}
	p, err := mergeq.NewPartitionedFunc(func(l mergeq.Lane) forge.Forge { return wrappers[l.Name] },
		mergeq.ByNumber(n), defs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for name, w := range wrappers {
		if len(w.bases) != 1 || w.bases[0] != name {
			t.Errorf("lane %s saw ListQueued on %v, want its own base exactly once", name, w.bases)
		}
	}
	if _, err := mergeq.NewPartitionedFunc(nil, mergeq.ByNumber(2),
		[]mergeq.Lane{{Name: "a", Base: "x"}}, mergeq.Config{}); err == nil {
		t.Fatal("a nil forge factory must be rejected")
	}
}

func TestPartitionedPrometheusLabelsEachLaneOncePerFamily(t *testing.T) {
	const n = 2
	f, c, defs := laneSetup(n)
	cfg := mergeq.Config{BatchSize: 2, Depth: 1, MaxWait: time.Minute, Now: c.now}
	p, err := mergeq.NewPartitioned(f, mergeq.ByNumber(n), defs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	// PR 1 routes to lane-1, PR 2 to lane-0; each lane gets one member.
	f.AddPR(1, defs[1].Base, map[string]string{"a": "1"}, 0)
	f.AddPR(2, defs[0].Base, map[string]string{"b": "1"}, 0)
	f.Enqueue(1)
	f.Enqueue(2)
	for end := c.t.Add(time.Hour); c.t.Before(end); c.t = c.t.Add(tick) {
		if err := p.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for _, pr := range []int{1, 2} {
		if !f.Merged(pr, defs[pr%n].Base) {
			t.Fatalf("PR %d not merged on its lane", pr)
		}
	}
	var buf bytes.Buffer
	p.WritePrometheus(&buf)
	out := buf.String()
	for _, want := range []string{
		`buzzsaw_queue_landed_total{lane="lane-0"} 1`,
		`buzzsaw_queue_landed_total{lane="lane-1"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if got := strings.Count(out, "# HELP buzzsaw_queue_landed_total"); got != 1 {
		t.Errorf("landed_total documented %d times, want 1 (one family):\n%s", got, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "buzzsaw_queue_landed_total ") {
			t.Errorf("unlabelled sample must not appear when lanes run: %q", line)
		}
	}
}

// reportingForge reports fixed retry and rate readings, so a lane snapshot
// proves the lane wrapper forwarded them.
type reportingForge struct {
	*fake.Forge
	retries forge.RetryStats
	budget  forge.RateBudget
}

func (r reportingForge) RetryStats() forge.RetryStats         { return r.retries }
func (r reportingForge) RateBudget() (forge.RateBudget, bool) { return r.budget, true }

// Every production wiring hands each lane a recorder over the shared adapter,
// and the lane wrapper sits between that recorder and the queue. The optional
// interfaces must survive both wrappers: without the forwarders, a lane
// snapshot carried no forge_rate_* or retry series, so the rate budget alert
// could not fire for lanes.
func TestLaneSnapshotsCarryTheAdaptersReadings(t *testing.T) {
	const n = 2
	f, c, defs := laneSetup(n)
	inner := reportingForge{Forge: f,
		retries: forge.RetryStats{NotFoundRetries: 7, NotFoundExhausted: 2},
		budget:  forge.RateBudget{Remaining: 4223}}
	cfg := mergeq.Config{BatchSize: 2, Depth: 1, MaxWait: time.Minute, Now: c.now}
	p, err := mergeq.NewPartitionedFunc(func(mergeq.Lane) forge.Forge {
		return obs.NewRecorder(inner, io.Discard, "lane")
	}, mergeq.ByNumber(n), defs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range defs {
		s := p.Queue(i).Snapshot()
		if !s.HasRetries || s.ForgeRetries != inner.retries {
			t.Errorf("%s snapshot retries = %+v (reported %t), want the adapter's %+v",
				d.Name, s.ForgeRetries, s.HasRetries, inner.retries)
		}
		if !s.HasRate || s.ForgeRate.Remaining != inner.budget.Remaining {
			t.Errorf("%s snapshot rate = %+v (reported %t), want the adapter's %+v",
				d.Name, s.ForgeRate, s.HasRate, inner.budget)
		}
	}
}

// A crashed run leaves its temporary branches under the lane prefixes; each
// lane queue must delete its own through the lane wrapper, which needs the
// branch listing the wrapper used to hide.
func TestLaneQueuesCleanOrphanLaneBranches(t *testing.T) {
	const n = 2
	f, c, defs := laneSetup(n)
	tip, err := f.BaseTip(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range defs {
		f.CreateRef("buzzsaw/queue/"+d.Name+"/crashed", tip)
	}
	f.CreateRef("other/keep", tip)
	cfg := mergeq.Config{BatchSize: 2, Depth: 1, MaxWait: time.Minute, Now: c.now}
	p, err := mergeq.NewPartitioned(f, mergeq.ByNumber(n), defs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i, d := range defs {
		if got := p.Queue(i).Stats().OrphansRemoved; got != 1 {
			t.Errorf("%s removed %d orphans, want 1", d.Name, got)
		}
	}
	for _, r := range f.Refs() {
		if strings.HasPrefix(r, "buzzsaw/queue/") {
			t.Errorf("temp branch left behind: %s", r)
		}
	}
	if _, ok := f.RefSHA("other/keep"); !ok {
		t.Error("branches outside the queue prefix must not be touched")
	}
}

// Every production wiring hands each lane a recorder over the shared
// adapter, and the lane wrapper sits between that recorder and the queue.
// The dispatch and cause notifications must survive the wrapper: without
// the forwarders a lane's trail showed no build line at all, and its
// cancels named no cause, the same way it used to lose the adapter's
// readings.
func TestLaneTrailKeepsDispatchSemantics(t *testing.T) {
	// buildTrail runs one lane queue per recorder over the shared fake and
	// returns the parsed event log. When ticksFail is set the tick error is
	// expected (a broken trigger fails every lane) and ignored.
	buildTrail := func(t *testing.T, cfg mergeq.Config, ticksFail bool) []obs.Event {
		t.Helper()
		const n = 2
		f, c, defs := laneSetup(n)
		cfg.Now = c.now
		var buf bytes.Buffer
		p, err := mergeq.NewPartitionedFunc(func(l mergeq.Lane) forge.Forge {
			return obs.NewRecorder(f, &buf, l.Name)
		}, mergeq.ByNumber(n), defs, cfg)
		if err != nil {
			t.Fatal(err)
		}
		// PR 1 routes to lane-1, PR 2 to lane-0; each lane gets one member.
		f.AddPR(1, defs[1].Base, map[string]string{"a": "1"}, 0)
		f.AddPR(2, defs[0].Base, map[string]string{"b": "1"}, 0)
		f.Enqueue(1)
		f.Enqueue(2)
		for end := c.t.Add(5 * time.Minute); c.t.Before(end); c.t = c.t.Add(tick) {
			if err := p.Tick(context.Background()); err != nil && !ticksFail {
				t.Fatal(err)
			}
		}
		evs, _, err := obs.Read(&buf)
		if err != nil {
			t.Fatal(err)
		}
		return evs
	}
	cfg := mergeq.Config{BatchSize: 2, Depth: 1, MaxWait: time.Minute}
	t.Run("build waits for the dispatch", func(t *testing.T) {
		evs := buildTrail(t, cfg, false)
		lanes := map[string]bool{}
		for _, e := range evs {
			if e.Ev == obs.EvBuild {
				lanes[e.Variant] = true
			}
		}
		for _, name := range []string{"lane-0", "lane-1"} {
			if !lanes[name] {
				t.Errorf("%s wrote no build event, want one per dispatched build:\n%+v", name, evs)
			}
		}
	})
	t.Run("cancel names its cause", func(t *testing.T) {
		errTrigger := errors.New("workflow_dispatch: 422")
		causeCfg := cfg
		causeCfg.Trigger = failTrigger{errTrigger}
		evs := buildTrail(t, causeCfg, true)
		var cancels int
		for _, e := range evs {
			if e.Ev == obs.EvCancel {
				cancels++
				assertDispatchFailureDetail(t, e.Detail, errTrigger)
			}
		}
		if cancels == 0 {
			t.Fatal("no cancel events, want one per attempted dispatch per lane")
		}
	})
}
