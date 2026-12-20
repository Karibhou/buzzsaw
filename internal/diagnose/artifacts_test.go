package diagnose

import (
	"context"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/testutil"
)

// artifactFake adds ci.ArtifactSource to the shared fixture.
type artifactFake struct {
	*testutil.FakeAdapter
	arts      []ci.Artifact
	truncated bool
}

func (f *artifactFake) ListArtifacts(context.Context, ci.Query) (ci.ArtifactList, error) {
	// Hand out a copy so a sink that sorts or mutates its input cannot
	// leak into the next assertion.
	return ci.ArtifactList{Artifacts: slices.Clone(f.arts), Truncated: f.truncated}, nil
}

const (
	day      = 24 * time.Hour
	halfGB   = 500_000_000
	twoGB    = 2_000_000_000
	threeGB  = 3_000_000_000
	windowDs = 10
)

func artifact(name, wf string, run int64, size int64, start time.Duration, days int) ci.Artifact {
	created := testutil.Epoch.Add(start)
	return ci.Artifact{Name: name, Workflow: wf, RunID: run, SizeBytes: size, CreatedAt: created, ExpiresAt: created.Add(time.Duration(days) * day)}
}

func artifactFixture() *artifactFake {
	fx := testutil.Fixture()
	debug := artifact("debug", "", 300, 1000, 0, 1)
	debug.Expired = true
	return &artifactFake{FakeAdapter: fx, arts: []ci.Artifact{
		// PR runs 1 and 4 of the fixture upload coverage with the 7 day default.
		artifact("coverage-1", "tests", 1, halfGB, 0, 7),
		artifact("coverage-2", "tests", 4, halfGB, 0, 7),
		// A non-PR workflow keeps big logs for 90 days: the sink to flag.
		artifact("build-logs", "nightly", 100, twoGB, day, 90),
		artifact("build-logs", "nightly", 101, twoGB, day, 90),
		// Release artifacts are kept on purpose and match the default allowlist.
		artifact("dist-linux", "release", 200, threeGB, day, 90),
		debug,
	}}
}

func runArtifacts(t *testing.T, opts Options) Diagnosis {
	t.Helper()
	return runArtifactFixture(t, artifactFixture(), opts)
}

func runArtifactFixture(t *testing.T, fx *artifactFake, opts Options) Diagnosis {
	t.Helper()
	rep, err := measure.Compute(context.Background(), fx.Runs, fx)
	if err != nil {
		t.Fatal(err)
	}
	rep.Since, rep.Until = testutil.Epoch, testutil.Epoch.Add(windowDs*day)
	d, err := Diagnose(context.Background(), fx, fx.Runs, rep, opts)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestArtifactReport(t *testing.T) {
	d := runArtifacts(t, Options{MinSamples: 2})
	r := d.Artifacts
	if r == nil {
		t.Fatal("artifact source present but no artifact report")
	}
	if r.Label != recommend.LabelMeasured || r.Truncated || r.Count != 6 || r.GB != 8 || r.Expired != 1 {
		t.Errorf("totals: %+v", *r)
	}
	// 2 PR-run uploads over 5 heads; 1.33 heads per merged PR in the fixture.
	if r.UploadsPerHead != 0.4 || r.UploadsPerMergedPR.Value != 0.53 || r.UploadsPerMergedPR.Label != recommend.LabelEstimate {
		t.Errorf("uploads: %v %+v", r.UploadsPerHead, r.UploadsPerMergedPR)
	}
	// GB-days: 0.5*7*2 + 2*90*2 + 3*90 = 637 over a 10 day window, 30 day month, $0.008/GB/day.
	if r.EstMonthlyCostUSD.Value != 15.29 || r.EstMonthlyCostUSD.Label != recommend.LabelEstimate {
		t.Errorf("cost: %+v", r.EstMonthlyCostUSD)
	}
	wantBuckets := []RetentionBucket{{Days: 1, Count: 1, GB: 0}, {Days: 7, Count: 2, GB: 1}, {Days: 90, Count: 3, GB: 7}}
	if len(r.RetentionDays) != len(wantBuckets) {
		t.Fatalf("retention buckets: %+v", r.RetentionDays)
	}
	for i, want := range wantBuckets {
		if r.RetentionDays[i] != want {
			t.Errorf("bucket %d = %+v want %+v", i, r.RetentionDays[i], want)
		}
	}
	tests := []struct {
		list []ArtifactSink
		want []ArtifactSink
	}{
		{r.ByWorkflow, []ArtifactSink{
			{Name: "nightly", Kind: ArtifactKindWorkflow, Count: 2, GB: 4, RetentionDaysP50: 90, RetentionDaysMax: 90},
			{Name: "release", Kind: ArtifactKindWorkflow, Count: 1, GB: 3, RetentionDaysP50: 90, RetentionDaysMax: 90, Allowlisted: true},
			{Name: "tests", Kind: ArtifactKindWorkflow, Count: 2, GB: 1, RetentionDaysP50: 7, RetentionDaysMax: 7},
			{Name: unknownWorkflow, Kind: ArtifactKindWorkflow, Count: 1, GB: 0, RetentionDaysP50: 1, RetentionDaysMax: 1},
		}},
		{r.ByName, []ArtifactSink{
			{Name: "build-logs", Kind: ArtifactKindName, Count: 2, GB: 4, RetentionDaysP50: 90, RetentionDaysMax: 90},
			{Name: "dist-linux", Kind: ArtifactKindName, Count: 1, GB: 3, RetentionDaysP50: 90, RetentionDaysMax: 90, Allowlisted: true},
			{Name: "coverage-N", Kind: ArtifactKindName, Count: 2, GB: 1, RetentionDaysP50: 7, RetentionDaysMax: 7},
			{Name: "debug", Kind: ArtifactKindName, Count: 1, GB: 0, RetentionDaysP50: 1, RetentionDaysMax: 1},
		}},
	}
	for _, tc := range tests {
		if len(tc.list) != len(tc.want) {
			t.Fatalf("sinks = %+v, want %+v", tc.list, tc.want)
		}
		for i := range tc.want {
			if tc.list[i] != tc.want[i] {
				t.Errorf("sink %d = %+v, want %+v", i, tc.list[i], tc.want[i])
			}
		}
	}
	var sb strings.Builder
	d.WriteTable(&sb)
	for _, want := range []string{"Artifacts (measured): 6 uploaded, 8.00 GB, 1 expired", "$15.29/month (estimate)", "retention: 1d x1 (0.00 GB) 7d x2 (1.00 GB) 90d x3 (7.00 GB)", "[workflow] nightly", "[workflow] release  (allowlisted)", "[name] coverage-N"} {
		if !strings.Contains(sb.String(), want) {
			t.Errorf("table lacks %q:\n%s", want, sb.String())
		}
	}
}

// TestArtifactReportTruncated: a list cut off at the API ceiling is reported
// as an estimate with the truncation visible in JSON and in the table.
func TestArtifactReportTruncated(t *testing.T) {
	fx := artifactFixture()
	fx.truncated = true
	d := runArtifactFixture(t, fx, Options{MinSamples: 2})
	r := d.Artifacts
	if !r.Truncated || r.Label != recommend.LabelEstimate || r.Count != 6 {
		t.Fatalf("truncated list must be labelled estimate with the counted lower bound: %+v", *r)
	}
	var b strings.Builder
	d.WriteTable(&b)
	if !strings.Contains(b.String(), "Artifacts (estimate)") || !strings.Contains(b.String(), "truncated:") {
		t.Fatalf("table must say the section is a truncated estimate:\n%s", b.String())
	}
}

func TestArtifactRetentionRule(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		want []string // workflows the rule fires on
	}{
		{"default threshold and allowlist", Options{MinSamples: 2}, []string{"nightly"}},
		{"allowlist disabled flags release too", Options{MinSamples: 1, ArtifactAllow: []string{}}, []string{"nightly", "release"}},
		{"explicit allowlist by name", Options{MinSamples: 2, ArtifactAllow: []string{"build-*"}}, nil},
		{"threshold at the observed retention", Options{MinSamples: 2, RetentionDays: 90}, nil},
		{"min samples above the count", Options{MinSamples: 3}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := runArtifacts(t, tc.opts)
			var got []string
			for _, r := range d.Recommendations {
				if r.Rule == recommend.RuleArtifactRetention {
					got = append(got, r.ProposedChange.Target.Workflow)
				}
			}
			sort.Strings(got)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("fired on %v, want %v", got, tc.want)
			}
		})
	}
	d := runArtifacts(t, Options{MinSamples: 2})
	for _, r := range d.Recommendations {
		if r.Rule != recommend.RuleArtifactRetention {
			continue
		}
		// nightly: 360 GB-days now, 28 at a 7 day cap, over 10 days at $0.008/GB/day for 30 days.
		if r.EstMinutesSaved.Value != 0 || r.EstMinutesSaved.Label != recommend.LabelEstimate || r.Size != recommend.SizeS {
			t.Errorf("saving/size: %+v", r)
		}
		var now, after float64
		for _, m := range r.Evidence.Metrics {
			switch m.Name {
			case "est monthly storage cost now (estimate)":
				now = m.Value
			case "est monthly storage cost at threshold (estimate)":
				after = m.Value
			}
		}
		if now != 8.64 || after != 0.67 {
			t.Errorf("cost metrics now=%v after=%v", now, after)
		}
		if !strings.Contains(r.ProposedChange.Description, "*release*") {
			t.Errorf("description should name the allowlist: %s", r.ProposedChange.Description)
		}
	}
}

func TestArtifactPattern(t *testing.T) {
	tests := map[string]string{
		"build-123":            "build-N",
		"dist-linux":           "dist-linux",
		"logs-deadbeefcafe":    "logs-<sha>",
		"coverage-2026-12-01":  "coverage-N-N-N",
		"artifact (1, ubuntu)": "artifact (N, ubuntu)",
	}
	for in, want := range tests {
		if got := ArtifactPattern(in); got != want {
			t.Errorf("ArtifactPattern(%q)=%q want %q", in, got, want)
		}
	}
}

func TestParseAllow(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{{"", []string{}}, {"*Release*, dist-*", []string{"*release*", "dist-*"}}}
	for _, tc := range tests {
		got := ParseAllow(tc.in)
		if got == nil || strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("ParseAllow(%q)=%v want %v", tc.in, got, tc.want)
		}
	}
}
