package mergeq_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
)

func TestByPathAndByOwnersRoute(t *testing.T) {
	const fallback = "lane-fallback"
	byPath := mergeq.ByPath([]mergeq.PathRule{
		{Prefix: "api/", Lane: "lane-api"},
		{Prefix: "web", Lane: "lane-web"},
	}, fallback)
	owners := `# comment
*            @org/core
/web/        @org/web
docs/        @org/docs
*.proto      @org/api
/api/db.go   @org/data
`
	byOwners := mergeq.ByOwners(owners, map[string]string{
		"@org/web": "lane-web", "@org/api": "lane-api", "@org/data": "lane-data", "@org/docs": "lane-docs",
	}, fallback)
	tests := []struct {
		name   string
		files  []string
		path   string
		owners string
	}{
		{"unknown files", nil, fallback, fallback},
		{"api file", []string{"api/x.go"}, "lane-api", fallback},
		{"web file", []string{"web/app.js"}, "lane-web", "lane-web"},
		{"web prefix is a dir not a name prefix", []string{"website/x"}, fallback, fallback},
		{"first rule wins across lanes", []string{"web/a", "api/b"}, "lane-api", "lane-web"},
		{"nested docs dir", []string{"pkg/docs/x.md"}, fallback, "lane-docs"},
		{"glob any depth", []string{"svc/a/b.proto"}, fallback, "lane-api"},
		{"exact path, last match wins", []string{"api/db.go"}, "lane-api", "lane-data"},
		{"catch-all owner unmapped", []string{"README.md"}, fallback, fallback},
	}
	for _, tc := range tests {
		pr := forge.PR{Number: 1, Files: tc.files}
		if got := byPath(pr); got != tc.path {
			t.Errorf("%s: ByPath = %s, want %s", tc.name, got, tc.path)
		}
		if got := byOwners(pr); got != tc.owners {
			t.Errorf("%s: ByOwners = %s, want %s", tc.name, got, tc.owners)
		}
	}
}

// integrationRig runs path-routed lanes and the integration lane on the fake host.
type integrationRig struct {
	f *fake.Forge
	c *clock
	p *mergeq.Partitioned
	g *mergeq.Integrator
}

func newIntegrationRig(t *testing.T, n int) integrationRig {
	t.Helper()
	f, c, defs := laneSetup(n)
	rules := []mergeq.PathRule{{Prefix: "a/", Lane: defs[0].Name}, {Prefix: "b/", Lane: defs[1].Name}, {Prefix: "c/", Lane: defs[2].Name}}
	cfg := mergeq.Config{BatchSize: 2, Depth: 2, MaxWait: time.Minute, Now: c.now}
	p, err := mergeq.NewPartitioned(f, mergeq.ByPath(rules, defs[0].Name), defs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	g, err := mergeq.NewIntegrator(f, defs, mergeq.IntegratorConfig{Trunk: base, Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	return integrationRig{f, c, p, g}
}

func (r integrationRig) run(t *testing.T, d time.Duration) {
	t.Helper()
	for end := r.c.t.Add(d); r.c.t.Before(end); r.c.t = r.c.t.Add(tick) {
		if err := r.p.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := r.g.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPathRoutedLanesIntegrateIntoTrunk(t *testing.T) {
	const n = 3
	r := newIntegrationRig(t, n)
	dirs := []string{"a", "b", "c"}
	heads := map[int]string{}
	for i := 1; i <= 9; i++ {
		d := dirs[i%n]
		heads[i] = r.f.AddPR(i, mergeq.LaneName(i%n), map[string]string{d + "/f" + string(rune('0'+i)): "x"}, 0)
		r.f.Enqueue(i)
	}
	r.run(t, 4*time.Hour)
	trunk, _ := r.f.BaseTip(context.Background(), base)
	for i, h := range heads {
		if !r.f.Merged(i, mergeq.LaneName(i%n)) {
			t.Errorf("PR %d not merged on its lane", i)
		}
		if !r.f.Contains(trunk, h) {
			t.Errorf("PR %d never reached the trunk", i)
		}
	}
	if r.g.Stats().Integrations == 0 {
		t.Fatal("integration lane recorded no integrations")
	}
	for _, ref := range r.f.Refs() {
		if strings.HasPrefix(ref, "buzzsaw/integrate/") {
			t.Fatalf("integration branch left behind: %s", ref)
		}
	}
}

func TestIntegratorSkipsConflictingLaneAndLandsTheRest(t *testing.T) {
	r := newIntegrationRig(t, 3)
	// Lanes a and b both rewrite the same file, so they cannot both reach the trunk.
	ha := r.f.AddPR(1, mergeq.LaneName(0), map[string]string{"a/x": "1", "shared": "from-a"}, 0)
	hb := r.f.AddPR(2, mergeq.LaneName(1), map[string]string{"b/x": "1", "shared": "from-b"}, 0)
	hc := r.f.AddPR(3, mergeq.LaneName(2), map[string]string{"c/x": "1"}, 0)
	for i := 1; i <= 3; i++ {
		r.f.Enqueue(i)
	}
	r.run(t, 4*time.Hour)
	trunk, _ := r.f.BaseTip(context.Background(), base)
	if !r.f.Contains(trunk, ha) || !r.f.Contains(trunk, hc) {
		t.Fatal("the non-conflicting lanes must reach the trunk")
	}
	if r.f.Contains(trunk, hb) {
		t.Fatal("the conflicting lane must not reach the trunk")
	}
	if r.g.Stats().Conflicts == 0 {
		t.Fatal("expected a recorded conflict")
	}
}

func TestIntegratorRejectsEmptyConfig(t *testing.T) {
	f, _, defs := laneSetup(1)
	if _, err := mergeq.NewIntegrator(f, defs, mergeq.IntegratorConfig{}); err == nil {
		t.Fatal("a missing trunk must be rejected")
	}
	if _, err := mergeq.NewIntegrator(f, nil, mergeq.IntegratorConfig{Trunk: base}); err == nil {
		t.Fatal("no lanes must be rejected")
	}
}

// failTrigger declines every CI dispatch, the way a revoked workflow token or
// a misconfigured trigger URL does.
type failTrigger struct{ err error }

func (ft failTrigger) Trigger(context.Context, citrigger.Target) error { return ft.err }

// flakyDelete fails the first n DeleteRef calls, the way a forge hiccup does.
type flakyDelete struct {
	*fake.Forge
	fails int
}

func (d *flakyDelete) DeleteRef(ctx context.Context, name string) error {
	if d.fails > 0 {
		d.fails--
		return errDown
	}
	return d.Forge.DeleteRef(ctx, name)
}

// A restart while an integration build is in flight must delete the crashed
// run's temp branches on the first tick, not leak them forever.
func TestIntegratorDeletesEarlierRunRefsOnFirstTick(t *testing.T) {
	f, c, defs := laneSetup(2)
	root, _ := f.BaseTip(context.Background(), base)
	const old = "buzzsaw/integrate/lastrun"
	if !f.CreateRef(old+"-1", root) || !f.CreateRef(old+"-2", root) {
		t.Fatal("cannot plant the earlier run's branches")
	}
	g, err := mergeq.NewIntegrator(f, defs, mergeq.IntegratorConfig{Trunk: base, Now: c.now, RunID: "thisrun"})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{old + "-1", old + "-2"} {
		if _, ok := f.RefSHA(n); ok {
			t.Errorf("earlier run's branch %s survived the first tick", n)
		}
	}
	if n := g.Stats().OrphansRemoved; n != 2 {
		t.Fatalf("orphans removed %d, want 2", n)
	}
}

// When the CI dispatch fails and the temp branch delete fails too, the counter
// climbs, the trigger error still propagates and the leaked branch is named in
// the tick error (which the loop logs with a timestamp); once the delete
// succeeds again the counter stops climbing. The failed dispatch is counted in
// TriggerErrors and not in Builds, so builds_total keeps counting only builds
// CI actually started.
func TestIntegratorTriggerCleanupErrorCounted(t *testing.T) {
	f, c, defs := laneSetup(1)
	// Move the lane tip off the trunk so a build starts.
	head := f.AddPR(1, defs[0].Base, map[string]string{"a/f1": "x"}, 0)
	if _, ok := f.MergeInto(defs[0].Base, head); !ok {
		t.Fatal("cannot move the lane tip")
	}
	errTrigger := errors.New("workflow_dispatch: 403")
	df := &flakyDelete{Forge: f, fails: 1}
	g, err := mergeq.NewIntegrator(df, defs, mergeq.IntegratorConfig{
		Trunk: base, Now: c.now, RunID: "thisrun", Trigger: failTrigger{errTrigger}})
	if err != nil {
		t.Fatal(err)
	}
	err = g.Tick(context.Background())
	if !errors.Is(err, errTrigger) {
		t.Fatalf("tick error %v, want the trigger error", err)
	}
	if !strings.Contains(err.Error(), "delete buzzsaw/integrate/thisrun-1") {
		t.Fatalf("tick error %v, want the failed delete named", err)
	}
	st := g.Stats()
	if st.CleanupErrors != 1 {
		t.Fatalf("cleanup errors %d, want 1", st.CleanupErrors)
	}
	if st.TriggerErrors != 1 || st.Builds != 0 {
		t.Fatalf("trigger errors %d builds %d, want 1 and 0: a failed dispatch must not count as a build", st.TriggerErrors, st.Builds)
	}
	var sb strings.Builder
	g.Snapshot().WritePrometheus(&sb)
	wantExposition(t, sb.String(),
		"buzzsaw_queue_integrate_cleanup_errors_total 1\n",
		"buzzsaw_queue_integrate_trigger_errors_total 1\n",
		"buzzsaw_queue_integrate_builds_total 0\n")
	if _, ok := f.RefSHA("buzzsaw/integrate/thisrun-1"); !ok {
		t.Fatal("the branch the failed delete left behind should still exist")
	}
	// The next tick builds a fresh branch; its delete succeeds, so the error
	// is the trigger's alone and the counter stops climbing.
	err = g.Tick(context.Background())
	if !errors.Is(err, errTrigger) {
		t.Fatalf("second tick error %v, want the trigger error", err)
	}
	if strings.Contains(err.Error(), "delete ") {
		t.Fatalf("second tick error %v, want no delete failure", err)
	}
	st = g.Stats()
	if st.CleanupErrors != 1 {
		t.Fatalf("cleanup errors %d after a good delete, want 1", st.CleanupErrors)
	}
	if st.TriggerErrors != 2 || st.Builds != 0 {
		t.Fatalf("trigger errors %d builds %d after a good delete, want 2 and 0", st.TriggerErrors, st.Builds)
	}
	if _, ok := f.RefSHA("buzzsaw/integrate/thisrun-2"); ok {
		t.Fatal("the second branch should have been deleted")
	}
}

// flakyLand fails the first n FastForward calls with an error that is not a
// moved base, the way a 502 or a still computing mergeability check does.
type flakyLand struct {
	*fake.Forge
	fails int
}

func (l *flakyLand) FastForward(ctx context.Context, trunk, sha string) error {
	if l.fails > 0 {
		l.fails--
		return errDown
	}
	return l.Forge.FastForward(ctx, trunk, sha)
}

// wantLanded checks that head reached the trunk in one integration that took
// the given number of builds.
func wantLanded(t *testing.T, f *fake.Forge, g *mergeq.Integrator, head string, builds int) {
	t.Helper()
	trunk, _ := f.BaseTip(context.Background(), base)
	if !f.Contains(trunk, head) {
		t.Fatal("the lane tip never reached the trunk")
	}
	if st := g.Stats(); st.Builds != builds || st.Integrations != 1 {
		t.Fatalf("builds %d integrations %d, want %d and 1", st.Builds, st.Integrations, builds)
	}
}

// A landing that fails for a transient reason must be retried with the green
// build in hand, not abandoned: abandoning it leaks the temp branch and spends
// a second CI build on the same tips.
func TestIntegratorRetriesLandingWithoutRebuilding(t *testing.T) {
	f, c, defs := laneSetup(1)
	head := f.AddPR(1, defs[0].Base, map[string]string{"a/f1": "x"}, 0)
	if _, ok := f.MergeInto(defs[0].Base, head); !ok {
		t.Fatal("cannot move the lane tip")
	}
	g, err := mergeq.NewIntegrator(&flakyLand{Forge: f, fails: 1}, defs, mergeq.IntegratorConfig{
		Trunk: base, Now: c.now, RunID: "thisrun"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := g.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(time.Hour) // let the fake CI finish
	if err := g.Tick(ctx); !errors.Is(err, errDown) {
		t.Fatalf("landing tick error %v, want the forge error", err)
	}
	if err := g.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	wantLanded(t, f, g, head, 1)
	if _, ok := f.RefSHA("buzzsaw/integrate/thisrun-1"); ok {
		t.Fatal("the integration branch was left behind")
	}
}

// racedLand pushes to the trunk just before the first landing, as someone
// merging by hand while the integration build runs does.
type racedLand struct {
	*fake.Forge
	raced bool
}

func (l *racedLand) FastForward(ctx context.Context, trunk, sha string) error {
	if !l.raced {
		l.raced = true
		l.ExternalPush(trunk, map[string]string{"hotfix": "y"})
	}
	return l.Forge.FastForward(ctx, trunk, sha)
}

// A green build whose trunk moved can never land: it must be dropped, its
// temp branch deleted, and the lanes rebuilt on the new trunk.
func TestIntegratorRebuildsWhenTrunkMovesBeforeLanding(t *testing.T) {
	f, c, defs := laneSetup(1)
	head := f.AddPR(1, defs[0].Base, map[string]string{"a/f1": "x"}, 0)
	if _, ok := f.MergeInto(defs[0].Base, head); !ok {
		t.Fatal("cannot move the lane tip")
	}
	g, err := mergeq.NewIntegrator(&racedLand{Forge: f}, defs, mergeq.IntegratorConfig{
		Trunk: base, Now: c.now, RunID: "thisrun"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := g.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(time.Hour) // let the fake CI finish
	if err := g.Tick(ctx); err != nil {
		t.Fatalf("a moved trunk is not a tick error: %v", err)
	}
	if _, ok := f.RefSHA("buzzsaw/integrate/thisrun-1"); ok {
		t.Fatal("the stale integration branch was left behind")
	}
	for i := 0; i < 2; i++ { // rebuild, then land
		if err := g.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		c.t = c.t.Add(time.Hour)
	}
	wantLanded(t, f, g, head, 2)
}

// A lane tip that fails alone is skipped while ticks still succeed, so the
// gauge and the log line are all that say its PRs are not reaching the trunk.
func TestIntegratorReportsSkippedLaneUntilItReachesTheTrunk(t *testing.T) {
	for _, tc := range []struct {
		name string
		push map[string]string // pushed to the lane after it is reset to the trunk
	}{
		{name: "lane reset to the trunk"},
		{name: "fixed tip integrated", push: map[string]string{"b/fix": "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) { testSkippedLaneReport(t, tc.push) })
	}
}

func testSkippedLaneReport(t *testing.T, push map[string]string) {
	t.Helper()
	r := newIntegrationRig(t, 3)
	var logged []string
	r.g.SkippedLaneLog = func(lane, tip, cause string) { logged = append(logged, lane+" "+cause) }
	r.f.AddPR(1, mergeq.LaneName(0), map[string]string{"a/x": "1", "shared": "from-a"}, 0)
	r.f.AddPR(2, mergeq.LaneName(1), map[string]string{"b/x": "1", "shared": "from-b"}, 0)
	r.f.Enqueue(1)
	r.f.Enqueue(2)
	r.run(t, 4*time.Hour)
	if n := r.g.Snapshot().SkippedLanes; n != 1 {
		t.Fatalf("skipped lanes %d, want 1", n)
	}
	want := mergeq.LaneName(1) + " merge conflict with the trunk"
	if len(logged) != 1 || logged[0] != want {
		t.Fatalf("logged %q, want one %q", logged, want)
	}
	var b strings.Builder
	r.g.Snapshot().WritePrometheus(&b)
	if !strings.Contains(b.String(), "buzzsaw_queue_integrate_skipped_lanes 1\n") {
		t.Fatalf("gauge missing from exposition:\n%s", b.String())
	}
	// The operator resets the lane to the trunk, dropping what conflicted.
	trunk, _ := r.f.BaseTip(context.Background(), base)
	if err := r.f.DeleteRef(context.Background(), mergeq.LaneName(1)); err != nil {
		t.Fatal(err)
	}
	if !r.f.CreateRef(mergeq.LaneName(1), trunk) {
		t.Fatal("cannot reset the lane")
	}
	if push != nil {
		r.f.ExternalPush(mergeq.LaneName(1), push)
	}
	r.run(t, time.Hour)
	if n := r.g.Snapshot().SkippedLanes; n != 0 {
		t.Fatalf("skipped lanes %d after the lane returned to the trunk, want 0", n)
	}
}

// The integration lane's trail keeps the dispatch semantics a queue's has:
// a build line only once the CI dispatch started, and a teardown that names
// the dispatch failure, so a broken trigger cannot read as build progress
// there either.
func TestIntegratorTrailKeepsDispatchSemantics(t *testing.T) {
	f, c, defs := laneSetup(1)
	// Move the lane tip off the trunk so a build starts.
	head := f.AddPR(1, defs[0].Base, map[string]string{"a/f1": "x"}, 0)
	if _, ok := f.MergeInto(defs[0].Base, head); !ok {
		t.Fatal("cannot move the lane tip")
	}
	var buf bytes.Buffer
	rec := obs.NewRecorder(f, &buf, "integrate")
	rec.Now = c.now
	errTrigger := errors.New("workflow_dispatch: 502")
	tr := &onceTrigger{err: errTrigger}
	g, err := mergeq.NewIntegrator(rec, defs, mergeq.IntegratorConfig{
		Trunk: base, Now: c.now, RunID: "thisrun", Trigger: tr})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Tick(context.Background()); !errors.Is(err, errTrigger) {
		t.Fatalf("tick error %v, want the trigger error", err)
	}
	// The once trigger dispatches from here on, so the retry builds.
	if err := g.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	evs, _, err := obs.Read(&buf)
	if err != nil {
		t.Fatal(err)
	}
	var builds, cancels int
	for _, e := range evs {
		switch e.Ev {
		case obs.EvBuild:
			builds++
		case obs.EvCancel:
			cancels++
			assertDispatchFailureDetail(t, e.Detail, errTrigger)
		}
	}
	if builds != 1 {
		t.Fatalf("%d build events, want exactly the dispatched one", builds)
	}
	if cancels != 1 {
		t.Fatalf("%d cancel events, want the failed dispatch's teardown", cancels)
	}
}

// assertDispatchFailureDetail fails the test unless a cancel event's detail
// names both the dispatch failure and the underlying trigger error.
func assertDispatchFailureDetail(t *testing.T, detail string, cause error) {
	t.Helper()
	if !strings.Contains(detail, "dispatch failed") || !strings.Contains(detail, cause.Error()) {
		t.Errorf("cancel detail %q, want the dispatch failure and its error named", detail)
	}
}
