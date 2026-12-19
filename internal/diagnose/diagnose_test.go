package diagnose

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/heads"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/testutil"
	"github.com/hivecommons/buzzsaw/internal/waste"
)

func TestNormalize(t *testing.T) {
	tests := map[string]string{
		"unit (1)":                  "unit",
		"test shard 3":              "test",
		"test 2/4":                  "test",
		"build (linux/amd64, true)": "build",
		"lint":                      "lint",
		"1":                         "1",
	}
	for in, want := range tests {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q)=%q want %q", in, got, want)
		}
	}
}

func TestIsDocPath(t *testing.T) {
	tests := map[string]bool{"docs/a.go": true, "README.md": true, "src/a.go": false, "a/b.txt": true, "Makefile": false, "LICENSE": true, "docs.go": false}
	for p, want := range tests {
		if got := IsDocPath(p); got != want {
			t.Errorf("IsDocPath(%q)=%v want %v", p, got, want)
		}
	}
}

// fixtureNow dates cache access ages in the fixture.
var fixtureNow = testutil.Epoch.Add(20 * 24 * time.Hour)

func run(t *testing.T, opts Options) Diagnosis {
	t.Helper()
	opts.Now = func() time.Time { return fixtureNow }
	fx := testutil.Fixture()
	rep, err := measure.Compute(context.Background(), fx.Runs, fx)
	if err != nil {
		t.Fatal(err)
	}
	rep.Repo, rep.Backend = fx.Repo(), fx.Name()
	d, err := Diagnose(context.Background(), fx, fx.Runs, rep, opts)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDiagnoseFixtureRules(t *testing.T) {
	d := run(t, Options{MinSamples: 2})
	got := map[string]recommend.Recommendation{}
	for _, r := range d.Recommendations {
		got[r.Rule+"|"+r.ProposedChange.Target.Job+"|"+r.ProposedChange.Target.Workflow] = r
	}
	r, ok := got["docs-only-skip|unit|tests"]
	if !ok {
		t.Fatalf("docs-only-skip for unit not found: %v", keys(got))
	}
	// PR 1 is the only docs-only PR: unit (1),(2) passed 10 min each, over 5 heads.
	if r.EstMinutesSaved.Value != 4 || r.EstMinutesSaved.Label != recommend.LabelMeasured || r.SafetyCheck.Replay.Status != recommend.ReplayPass || r.SafetyCheck.Replay.PRsChecked != 3 {
		t.Errorf("unexpected docs-only rec: %+v", r)
	}
	if _, ok := got["retry-inflated-heads||"]; ok {
		t.Error("retry rule must not fire with MinSamples above merged count")
	}
	for _, r := range d.Recommendations {
		if r.EstMinutesSaved.Label != recommend.LabelEstimate && r.EstMinutesSaved.Label != recommend.LabelMeasured {
			t.Errorf("bad label on %s", r.ID)
		}
		if !strings.HasPrefix(r.ID, "bz-") || len(r.Labels) == 0 || r.Labels[0] != recommend.BaseLabel {
			t.Errorf("bad id or labels: %+v", r)
		}
	}
}

func TestDocsOnlyReplayFailureSuppresses(t *testing.T) {
	fx := testutil.Fixture()
	// A failure on a docs-only head means the job is not safe to skip.
	fx.Runs[0].Jobs[0].Conclusion = "failure"
	rep, _ := measure.Compute(context.Background(), fx.Runs, fx)
	d, err := Diagnose(context.Background(), fx, fx.Runs, rep, Options{MinSamples: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range d.Recommendations {
		if r.Rule == recommend.RuleDocsOnlySkip && r.ProposedChange.Target.Job == "unit" {
			t.Fatalf("unit must not be recommended for skipping: %+v", r)
		}
	}
}

func TestDiagnoseDeterministicGolden(t *testing.T) {
	a, b := run(t, Options{MinSamples: 2}), run(t, Options{MinSamples: 2})
	ja, _ := json.MarshalIndent(a, "", "  ")
	jb, _ := json.MarshalIndent(b, "", "  ")
	if string(ja) != string(jb) {
		t.Fatal("diagnose output is not deterministic")
	}
	testutil.Golden(t, "diagnosis.golden.json", string(ja))
	var sb strings.Builder
	WriteIssues(&sb, a.Issues())
	testutil.Golden(t, "issues.golden.md", sb.String())
	var tb strings.Builder
	a.WriteTable(&tb)
	testutil.Golden(t, "table.golden", tb.String())
}

// TestDuplicateLanesIgnoresEstimatedPlaceholder covers the false positive
// from https://github.com/hivecommons/buzzsaw/issues/134: when the adapter
// runs out of per-job fetch budget (common with many nested or reusable
// workflow runs on one head), it approximates a whole run as a single job
// named "(run)" (ci.Job.Estimated). That placeholder name is identical
// across every budget-approximated run regardless of workflow, so without a
// guard it reads as the same job duplicated in every workflow on the head.
// A genuinely duplicated job name must still be flagged.
func TestDuplicateLanesIgnoresEstimatedPlaceholder(t *testing.T) {
	ctx := context.Background()
	pr := []ci.PRRef{{Number: 1, BaseRef: "main"}}
	start := testutil.Epoch
	estimated := ci.Job{Name: "(run)", Conclusion: "success", StartedAt: start, CompletedAt: start.Add(5 * time.Minute), Estimated: true}
	real := ci.Job{Name: "deploy", Conclusion: "success", StartedAt: start, CompletedAt: start.Add(3 * time.Minute)}
	runs := []ci.Run{
		{ID: 1, Workflow: "ci", Conclusion: "success", HeadSHA: "x", Attempt: 1, PRs: pr, Jobs: []ci.Job{estimated, real}},
		{ID: 2, Workflow: "release", Conclusion: "success", HeadSHA: "x", Attempt: 1, PRs: pr, Jobs: []ci.Job{estimated, real}},
	}
	fx := fakeOneDoc(runs)
	rep, err := measure.Compute(ctx, runs, fx)
	if err != nil {
		t.Fatal(err)
	}
	rep.Repo = "o/r"
	d, err := Diagnose(ctx, fx, runs, rep, Options{MinSamples: 1})
	if err != nil {
		t.Fatal(err)
	}
	var sawEstimated, sawReal bool
	for _, r := range d.Recommendations {
		if r.Rule != recommend.RuleDuplicateLanes {
			continue
		}
		switch r.ProposedChange.Target.Job {
		case "(run)":
			sawEstimated = true
		case "deploy":
			sawReal = true
		}
	}
	if sawEstimated {
		t.Error("a run-level estimate placeholder must not be flagged as a duplicate lane")
	}
	if !sawReal {
		t.Error("a genuinely duplicated job name across workflows must still be flagged")
	}
}

// TestDuplicateLanesNestedReusableWorkflows pins the intended behavior for
// reusable workflows (issue #134). GitHub names their jobs "caller / called".
// Normalize deliberately keeps that full name: the caller job id is part of
// the identity, so the same "build / test" in two workflows is a real
// duplicate, while "a / test" and "b / test" (different callers of one
// reusable workflow) are distinct lanes and must not be merged.
func TestDuplicateLanesNestedReusableWorkflows(t *testing.T) {
	ctx := context.Background()
	pr := []ci.PRRef{{Number: 1, BaseRef: "main"}}
	start := testutil.Epoch
	job := func(name string) ci.Job {
		return ci.Job{Name: name, Conclusion: "success", StartedAt: start, CompletedAt: start.Add(4 * time.Minute)}
	}
	run := func(id int64, wf string, jobs ...ci.Job) ci.Run {
		return ci.Run{ID: id, Workflow: wf, Conclusion: "success", HeadSHA: "x", Attempt: 1, PRs: pr, Jobs: jobs}
	}
	runs := []ci.Run{
		run(1, "ci", job("build / test"), job("a / lint")),
		run(2, "release", job("build / test"), job("b / lint")),
	}
	fx := fakeOneDoc(runs)
	rep, err := measure.Compute(ctx, runs, fx)
	if err != nil {
		t.Fatal(err)
	}
	rep.Repo = "o/r"
	d, err := Diagnose(ctx, fx, runs, rep, Options{MinSamples: 1})
	if err != nil {
		t.Fatal(err)
	}
	var sawBuild, sawLint bool
	for _, r := range d.Recommendations {
		if r.Rule != recommend.RuleDuplicateLanes {
			continue
		}
		switch strings.ToLower(r.ProposedChange.Target.Job) {
		case "build / test":
			sawBuild = true
		case "a / lint", "b / lint":
			sawLint = true
		}
	}
	if !sawBuild {
		t.Error("the same caller / called job in two workflows must be flagged as a duplicate lane")
	}
	if sawLint {
		t.Error("jobs with different caller ids must not be merged into one lane")
	}
}

// TestDiagnoseCarriesMinutesBasis checks that diagnose reports the same
// estimated-run basis measure computed, so a measure and a diagnose run
// over one fetch explain minutes_per_head the same way; a separate fetch
// can still report a different basis, since the job-fetch budget is spent
// independently each time.
func TestDiagnoseCarriesMinutesBasis(t *testing.T) {
	ctx := context.Background()
	fx := testutil.Fixture()
	runs := testutil.EstimateRuns(fx.Runs, 1)
	rep, err := measure.Compute(ctx, runs, fx)
	if err != nil {
		t.Fatal(err)
	}
	rep.Repo, rep.Backend = fx.Repo(), fx.Name()
	d, err := Diagnose(ctx, fx, runs, rep, Options{MinSamples: 2})
	if err != nil {
		t.Fatal(err)
	}
	if d.MinutesBasis == nil || d.MinutesBasis.EstimatedRuns != 1 {
		t.Fatalf("diagnose must carry the measure basis through unchanged, got %+v", d.MinutesBasis)
	}
}

// fakeOneDoc builds a FakeAdapter for repo "o/r" with PR 1 merged and its
// only changed file a non-doc Go source, shared by tests that only need
// Diagnose to see merged PR 1 as not docs-only.
func fakeOneDoc(runs []ci.Run) *testutil.FakeAdapter {
	return &testutil.FakeAdapter{RepoName: "o/r", Runs: runs, Merged: map[int]bool{1: true}, Files: map[int][]string{1: {"a.go"}}}
}

func keys[V any](m map[string]V) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	return k
}

func TestOtherRules(t *testing.T) {
	var runs []ci.Run
	pr := []ci.PRRef{{Number: 1, BaseRef: "main"}}
	for i := range 6 {
		sha := string(rune('a' + i))
		attempt := 1
		if i < 3 {
			attempt = 2 // half the runs are reruns
		}
		runs = append(runs,
			// imbalanced shards: 20, 4, 4, 4
			ci.Run{ID: int64(i*10 + 1), Workflow: "tests", Conclusion: "success", HeadSHA: sha, Attempt: attempt, PRs: pr, Jobs: []ci.Job{
				testutil.Job("unit shard 1", "success", 0, 20, 5), testutil.Job("unit shard 2", "success", 0, 4, 5), testutil.Job("unit shard 3", "success", 0, 4, 5), testutil.Job("unit shard 4", "success", 0, 4, 5)}},
			// duplicate lint in two workflows, plus cancelled-heavy workflow
			ci.Run{ID: int64(i*10 + 2), Workflow: "ci", Conclusion: "success", HeadSHA: sha, Attempt: 1, PRs: pr, Jobs: []ci.Job{testutil.Job("lint", "success", 0, 3, 5), testutil.Job("build", "cancelled", 0, 6, 5)}},
			ci.Run{ID: int64(i*10 + 3), Workflow: "extra", Conclusion: "success", HeadSHA: sha, Attempt: 1, PRs: pr, Jobs: []ci.Job{testutil.Job("Lint", "success", 0, 4, 5)}},
		)
	}
	d := diagnoseRuns(t, runs)
	seen := map[string]bool{}
	for _, r := range d.Recommendations {
		seen[r.Rule] = true
		if r.Rule == recommend.RuleShardImbalance && (r.EstWallSaved == nil || r.EstWallSaved.Value <= 0) {
			t.Errorf("shard imbalance needs a wall saving: %+v", r)
		}
	}
	for _, rule := range []string{recommend.RuleShardImbalance, recommend.RuleDuplicateLanes, recommend.RuleCancelledWaste, recommend.RuleHighRerunRate} {
		if !seen[rule] {
			t.Errorf("rule %s did not fire; got %v", rule, seen)
		}
	}
}

func TestRetryInflatedCarriesHeadsAttribution(t *testing.T) {
	fx := testutil.Fixture()
	// Two more heads on PR 3 after its rerun, each a merge from base an hour apart.
	last := fx.Runs[6]
	for i, sha := range []string{"c2", "c3"} {
		r := last
		r.ID, r.Attempt, r.HeadSHA = int64(100+i), 1, sha
		r.CreatedAt = testutil.Epoch.Add(time.Duration(i+1) * time.Hour)
		r.HeadMessage = "Merge branch 'main' into feature"
		r.Jobs = []ci.Job{testutil.Job("unit (1)", "success", 60*float64(i+1), 10, 5)}
		fx.Runs = append(fx.Runs, r)
	}
	rep, err := measure.Compute(context.Background(), fx.Runs, fx)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Diagnose(context.Background(), fx, fx.Runs, rep, Options{MinSamples: 1})
	if err != nil {
		t.Fatal(err)
	}
	if d.HeadsByCause == nil || d.HeadsByCause.ByCause(heads.CauseStaleBase).Heads != 2 {
		t.Fatalf("heads attribution missing stale base heads: %+v", d.HeadsByCause)
	}
	var rec *recommend.Recommendation
	for i := range d.Recommendations {
		if d.Recommendations[i].Rule == recommend.RuleRetryInflatedHds {
			rec = &d.Recommendations[i]
		}
	}
	if rec == nil {
		t.Fatalf("retry rule did not fire: %+v", d.Recommendations)
	}
	if !strings.Contains(rec.Evidence.Summary, "stale_base 2 heads") || !strings.Contains(rec.Outcome, "Queue verdict (estimate): "+d.HeadsByCause.Queue.Verdict) {
		t.Errorf("recommendation lacks attribution: %q / %q", rec.Evidence.Summary, rec.Outcome)
	}
	want := map[string]string{heads.VerdictNative: "native_merge_queue", heads.VerdictBuzzsaw: "buzzsaw_queue", heads.VerdictNoQueue: "batch_pushes"}[d.HeadsByCause.Queue.Verdict]
	if rec.ProposedChange.Kind != want {
		t.Errorf("kind %q, want %q for verdict %s", rec.ProposedChange.Kind, want, d.HeadsByCause.Queue.Verdict)
	}
	names := map[string]bool{}
	for _, m := range rec.Evidence.Metrics {
		names[m.Name] = true
	}
	for _, n := range []string{"extra heads: stale_base", "native queue minutes per PR (estimate)", "buzzsaw queue minutes per PR (estimate)", "batching minutes saved per PR (estimate)"} {
		if !names[n] {
			t.Errorf("metric %q missing from %v", n, keys(names))
		}
	}
}

func TestWasteClassRulesCiteEvidence(t *testing.T) {
	pr := []ci.PRRef{{Number: 1, BaseRef: "main"}}
	var runs []ci.Run
	for i := range 4 {
		sha := string(rune('a' + i))
		runs = append(runs,
			// Timed out e2e dominates "slow"; a wait job idles in "ci"; the same "ci" head is triggered twice.
			ci.Run{ID: int64(i*10 + 1), Workflow: "slow", Conclusion: "failure", HeadSHA: sha, Attempt: 1, CreatedAt: testutil.Epoch, PRs: pr, Jobs: []ci.Job{testutil.Job("e2e", ci.ConclusionTimedOut, 0, 60, 5), testutil.Job("unit", "success", 0, 5, 5)}},
			ci.Run{ID: int64(i*10 + 2), Workflow: "ci", Conclusion: "success", HeadSHA: sha, Attempt: 1, CreatedAt: testutil.Epoch, PRs: pr, Jobs: []ci.Job{testutil.Job("Wait for check", "success", 0, 4, 5), testutil.Job("build", "success", 0, 6, 5)}},
			ci.Run{ID: int64(i*10 + 3), Workflow: "ci", Conclusion: "success", HeadSHA: sha, Attempt: 1, CreatedAt: testutil.Epoch.Add(time.Minute), PRs: pr, Jobs: []ci.Job{testutil.Job("Wait for check", "success", 1, 4, 5), testutil.Job("build", "success", 1, 6, 5)}},
		)
	}
	d := diagnoseRuns(t, runs)
	if d.Waste.WasteMinutes > d.Waste.TotalMinutes || d.Waste.Label != recommend.LabelMeasured {
		t.Fatalf("waste table %+v", d.Waste)
	}
	cases := []struct {
		rule, workflow, class string
		perHead               float64
	}{
		{recommend.RuleTimedOut, "slow", "timed-out", 60},
		{recommend.RuleWaitPolling, "ci", "wait-polling", 4},
		{recommend.RuleDuplicateEvent, "ci", "duplicate-event", 10},
	}
	for _, c := range cases {
		t.Run(c.rule, func(t *testing.T) {
			var found *recommend.Recommendation
			for i := range d.Recommendations {
				r := &d.Recommendations[i]
				if r.Rule == c.rule && r.ProposedChange.Target.Workflow == c.workflow {
					found = r
				}
			}
			if found == nil {
				t.Fatalf("rule %s for %s did not fire", c.rule, c.workflow)
			}
			if found.EstMinutesSaved.Value != c.perHead || found.EstMinutesSaved.Label != recommend.LabelEstimate {
				t.Errorf("saving %+v want %.1f estimate", found.EstMinutesSaved, c.perHead)
			}
			if !strings.Contains(found.Evidence.Summary, c.class+" waste class") || !strings.Contains(found.Evidence.Summary, "run ") {
				t.Errorf("evidence does not cite the class and example runs: %s", found.Evidence.Summary)
			}
			if !strings.Contains(found.ProposedChange.Description, c.workflow) {
				t.Errorf("proposed change not targeted: %s", found.ProposedChange.Description)
			}
		})
	}
	for _, r := range d.Recommendations {
		if r.Rule == recommend.RuleCancelledWaste || r.Rule == recommend.RuleRedRerun || r.Rule == recommend.RuleUnchangedSched {
			t.Errorf("rule %s fired without evidence", r.Rule)
		}
	}
}

// diagnoseRuns measures and diagnoses synthetic runs for repo o/r with PR 1 merged.
func diagnoseRuns(t *testing.T, runs []ci.Run) Diagnosis {
	t.Helper()
	return diagnoseWith(t, runs, Options{MinSamples: 3})
}

// diagnoseWith is diagnoseRuns with explicit options.
func diagnoseWith(t *testing.T, runs []ci.Run, opts Options) Diagnosis {
	t.Helper()
	fx := fakeOneDoc(runs)
	rep, err := measure.Compute(context.Background(), runs, fx)
	if err != nil {
		t.Fatal(err)
	}
	rep.Repo = "o/r"
	d, err := Diagnose(context.Background(), fx, runs, rep, opts)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestWasteTableHonoursAdapterEventScope: an adapter that lists pull_request
// runs only (the GitHub adapter) must not present unchanged-schedule as a
// measured zero.
func TestWasteTableHonoursAdapterEventScope(t *testing.T) {
	fx := testutil.Fixture()
	fx.Events = []string{ci.EventPullRequest}
	rep, err := measure.Compute(context.Background(), fx.Runs, fx)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Diagnose(context.Background(), fx, fx.Runs, rep, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Waste.Events; len(got) != 1 || got[0] != ci.EventPullRequest {
		t.Fatalf("events_listed %v", got)
	}
	if c := d.Waste.Class(waste.ClassUnchangedSchedule); c.Observed || c.Coverage == "" {
		t.Errorf("unchanged-schedule %+v should be marked not observed", c)
	}
	if c := d.Waste.Class(waste.ClassCancelled); !c.Observed || c.Minutes != 8 {
		t.Errorf("cancelled %+v should still be measured", c)
	}
}
