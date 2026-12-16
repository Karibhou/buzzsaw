package diagnose

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/testutil"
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

func run(t *testing.T, opts Options) Diagnosis {
	t.Helper()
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
	fx := &testutil.FakeAdapter{RepoName: "o/r", Runs: runs, Merged: map[int]bool{1: true}, Files: map[int][]string{1: {"a.go"}}}
	rep, err := measure.Compute(context.Background(), runs, fx)
	if err != nil {
		t.Fatal(err)
	}
	rep.Repo = "o/r"
	d, err := Diagnose(context.Background(), fx, runs, rep, Options{MinSamples: 3})
	if err != nil {
		t.Fatal(err)
	}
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
