package measure

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/testutil"
)

// changeFixture is a recorded history for the change CI split: the runs one
// window held and the PRs that merged in it.
type changeFixture struct {
	Runs   []ci.Run `json:"runs"`
	Merged []int    `json:"merged"`
}

func loadChangeFixture(t *testing.T, name string) *testutil.FakeAdapter {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var fx changeFixture
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	merged := map[int]bool{}
	for _, n := range fx.Merged {
		merged[n] = true
	}
	return &testutil.FakeAdapter{RepoName: "acme/widgets", Runs: fx.Runs, Merged: merged}
}

// wantChangeCI fails the test when got differs from want beyond rounding.
func wantChangeCI(t *testing.T, got, want ChangeCI) {
	t.Helper()
	if got.N != want.N {
		t.Errorf("n = %d, want %d", got.N, want.N)
	}
	for _, c := range []struct {
		name       string
		have, want float64
	}{
		{"wall p50", got.WallMinutesP50, want.WallMinutesP50},
		{"wall p90", got.WallMinutesP90, want.WallMinutesP90},
		{"blocked p50", got.BlockedMinutesP50, want.BlockedMinutesP50},
		{"blocked p90", got.BlockedMinutesP90, want.BlockedMinutesP90},
		{"running p50", got.RunningMinutesP50, want.RunningMinutesP50},
		{"running p90", got.RunningMinutesP90, want.RunningMinutesP90},
		{"waiting share", got.WaitingShare, want.WaitingShare},
	} {
		if diff := math.Abs(c.have - c.want); diff > 0.01 {
			t.Errorf("%s: got %.4f want %.4f (off by %.4f)", c.name, c.have, c.want, diff)
		}
	}
}

// TestChangeCIFixtures covers the split on recorded histories: overlapping
// jobs (running is the union of the job intervals, not their sum, and only a
// queue with nothing running counts as blocked), a rerun (the wall spans both
// attempts; the gap between them is neither waiting nor running), and a job
// that never started (it is queued until the change's CI ended).
func TestChangeCIFixtures(t *testing.T) {
	tests := []struct {
		name    string
		fixture string
		want    ChangeCI
	}{
		{"overlapping jobs", "change-overlap.json", ChangeCI{
			N: 1, WallMinutesP50: 40, WallMinutesP90: 40,
			BlockedMinutesP50: 10, BlockedMinutesP90: 10,
			RunningMinutesP50: 30, RunningMinutesP90: 30,
			WaitingShare: 0.25,
		}},
		{"rerun across attempts", "change-rerun.json", ChangeCI{
			N: 1, WallMinutesP50: 90, WallMinutesP90: 90,
			BlockedMinutesP50: 3, BlockedMinutesP90: 3,
			RunningMinutesP50: 47, RunningMinutesP90: 47,
			WaitingShare: 0.0333,
		}},
		{"job that never started", "change-never-started.json", ChangeCI{
			N: 1, WallMinutesP50: 25, WallMinutesP90: 25,
			BlockedMinutesP50: 15, BlockedMinutesP90: 15,
			RunningMinutesP50: 10, RunningMinutesP90: 10,
			WaitingShare: 0.6,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fx := loadChangeFixture(t, tt.fixture)
			rep, err := Compute(context.Background(), fx.Runs, fx, Options{MinSamples: 1})
			if err != nil {
				t.Fatal(err)
			}
			if rep.ChangeCI == nil {
				t.Fatalf("change_ci is null, want a split from one merged change")
			}
			wantChangeCI(t, *rep.ChangeCI, tt.want)
		})
	}
}

// TestChangeCIFixtureHistory checks the split against the shared fixture
// history: PR 2 has two heads and the split must use the head that merged
// (b2, the later one), and PR 3's rerun head spans both attempts.
func TestChangeCIFixtureHistory(t *testing.T) {
	fx := testutil.Fixture()
	rep, err := Compute(context.Background(), fx.Runs, fx, Options{MinSamples: 2})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ChangeCI == nil {
		t.Fatal("change_ci is null, want a split from three merged changes")
	}
	// PR 1: wall 10m30s (first queue 30s before the start), running 10m,
	// blocked 30s. PR 2 on head b2: wall 12m12s, running 12m, blocked 12s.
	// PR 3 on head c1 across both attempts: wall 25m12s, running 20m,
	// blocked 22s.
	wantChangeCI(t, *rep.ChangeCI, ChangeCI{
		N: 3, WallMinutesP50: 12.2, WallMinutesP90: 25.2,
		BlockedMinutesP50: 0.37, BlockedMinutesP90: 0.5,
		RunningMinutesP50: 12, RunningMinutesP90: 20,
		WaitingShare: 0.0164,
	})
}

// TestChangeCIMinSamples covers the sample gate: fewer changes than the
// minimum leave the section out rather than reporting noise, and the shared
// fixture's three merged PRs stay under the default of five.
func TestChangeCIMinSamples(t *testing.T) {
	fx := loadChangeFixture(t, "change-overlap.json")
	def, err := Compute(context.Background(), fx.Runs, fx)
	if err != nil {
		t.Fatal(err)
	}
	if def.ChangeCI != nil {
		t.Errorf("one change below the default minimum: change_ci = %+v, want null", def.ChangeCI)
	}
	hist, err := Compute(context.Background(), testutil.Fixture().Runs, testutil.Fixture())
	if err != nil {
		t.Fatal(err)
	}
	if hist.ChangeCI != nil {
		t.Errorf("three changes below the default minimum: change_ci = %+v, want null", hist.ChangeCI)
	}
	raised, err := Compute(context.Background(), fx.Runs, fx, Options{MinSamples: 2})
	if err != nil {
		t.Fatal(err)
	}
	if raised.ChangeCI != nil {
		t.Errorf("one change below min_samples 2: change_ci = %+v, want null", raised.ChangeCI)
	}
}

// TestChangeCIMissingTimestamps covers the absent-not-zero rule: a change
// whose runs were timed at run level (the estimate placeholder job carries no
// queue timestamp) is not counted, so with no other change the section is
// null, not a zero split.
func TestChangeCIMissingTimestamps(t *testing.T) {
	fx := loadChangeFixture(t, "change-overlap.json")
	runs := testutil.EstimateRuns(fx.Runs, 1)
	rep, err := Compute(context.Background(), runs, fx, Options{MinSamples: 1})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ChangeCI != nil {
		t.Errorf("change timed at run level: change_ci = %+v, want null (no queue timestamp to measure the wait from)", rep.ChangeCI)
	}
}

// TestChangeCISkippedJobs covers requiredness: a skipped job never waits for
// a runner, so it neither extends the wall to its own queue time nor adds
// blocked time.
func TestChangeCISkippedJobs(t *testing.T) {
	pr := []ci.PRRef{{Number: 1, BaseRef: "main"}}
	runs := []ci.Run{{
		ID: 1, Workflow: "tests", Conclusion: "success", HeadSHA: "h1", Attempt: 1,
		CreatedAt: testutil.Epoch, PRs: pr,
		Jobs: []ci.Job{
			{Name: "docs", Conclusion: ci.ConclusionSkipped, CreatedAt: testutil.Epoch},
			testutil.Job("unit", ci.ConclusionSuccess, 10, 10, 0),
		},
	}}
	fx := &testutil.FakeAdapter{RepoName: "acme/widgets", Runs: runs, Merged: map[int]bool{1: true}}
	rep, err := Compute(context.Background(), runs, fx, Options{MinSamples: 1})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ChangeCI == nil {
		t.Fatal("change_ci is null, want a split")
	}
	if got := rep.ChangeCI.WallMinutesP50; got != 10 {
		t.Errorf("wall = %.2f, want 10 (the skipped job's queue time must not extend it)", got)
	}
	if got := rep.ChangeCI.BlockedMinutesP50; got != 0 {
		t.Errorf("blocked = %.2f, want 0 (the skipped job adds no wait)", got)
	}
}

// TestChangeSamplesExposed covers the per-change samples the repo-stats store
// records: every merged change with full job timestamps carries its PR number,
// head SHA and CI end, and the report JSON keeps them out (the report is a
// window summary; the samples feed the learned stage durations).
func TestChangeSamplesExposed(t *testing.T) {
	fx := testutil.Fixture()
	rep, err := Compute(context.Background(), fx.Runs, fx, Options{MinSamples: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.ChangeSamples) != 3 {
		t.Fatalf("samples = %d, want 3 (one per merged PR): %+v", len(rep.ChangeSamples), rep.ChangeSamples)
	}
	byPR := map[int]ChangeSample{}
	for _, s := range rep.ChangeSamples {
		byPR[s.PR] = s
	}
	// PR 1 merges on head a1, PR 2 on b2 (the later head) and PR 3 on c1.
	for pr, sha := range map[int]string{1: "a1", 2: "b2", 3: "c1"} {
		s, ok := byPR[pr]
		if !ok {
			t.Errorf("PR %d has no sample: %+v", pr, rep.ChangeSamples)
			continue
		}
		if s.HeadSHA != sha {
			t.Errorf("PR %d sample head = %q, want %q", pr, s.HeadSHA, sha)
		}
		if s.At.Before(testutil.Epoch) || s.At.IsZero() {
			t.Errorf("PR %d sample CI end = %v, want the last job completion", pr, s.At)
		}
		if s.Wall <= 0 || s.Blocked < 0 || s.Running <= 0 {
			t.Errorf("PR %d sample = %+v, want a positive split", pr, s)
		}
	}
	if _, ok := byPR[4]; ok {
		t.Error("unmerged PR 4 has a sample")
	}
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "change_samples") || strings.Contains(string(b), "ChangeSamples") {
		t.Error("report JSON serializes the per-change samples; they are an input to the learned durations, not part of the report")
	}
}
