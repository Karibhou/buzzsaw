package panel

import (
	"context"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/testutil"
)

func TestBuild(t *testing.T) {
	fx := testutil.Fixture()
	rep, err := measure.Compute(context.Background(), fx.Runs, fx)
	if err != nil {
		t.Fatal(err)
	}
	rep.Repo = "acme/widgets"
	rep.Since = testutil.Epoch
	rep.Until = testutil.Epoch.Add(10 * time.Hour)
	rep.Merged.Count = 5
	d, err := diagnose.Diagnose(context.Background(), fx, fx.Runs, rep, diagnose.Options{MinSamples: 2})
	if err != nil || len(d.Recommendations) == 0 {
		t.Fatalf("diagnose: %v %d", err, len(d.Recommendations))
	}
	id := d.Recommendations[0].ID
	p := Build(rep, d, map[string]string{id: "https://github.com/acme/widgets/issues/9"})

	if p.MergesPerHr != 0.5 || p.WindowHours != 10 {
		t.Errorf("rate %v over %v h", p.MergesPerHr, p.WindowHours)
	}
	if p.Pace.AvgPerHr != 28.5 || p.Pace.PeakPerHr != 86 {
		t.Errorf("pace %+v", p.Pace)
	}
	if len(p.Sinks) == 0 || len(p.Sinks) > TopSinks {
		t.Errorf("sinks %d", len(p.Sinks))
	}
	if p.Recommendations[0].IssueURL == "" {
		t.Error("issue link missing for known id")
	}
	for _, c := range p.Recommendations[1:] {
		if c.IssueURL != "" {
			t.Errorf("unexpected link on %s", c.ID)
		}
	}
}

func TestBuildEmptyWindowIsSafe(t *testing.T) {
	p := Build(measure.Report{}, diagnose.Diagnosis{Recommendations: []recommend.Recommendation{}}, nil)
	if p.MergesPerHr != 0 || p.Sinks == nil || p.Recommendations == nil {
		t.Errorf("%+v", p)
	}
}

func TestWithMinutesBasisWarnsWhenEstimated(t *testing.T) {
	p := Panel{}
	p.WithMinutesBasis(600, 1000)
	if p.MinutesBasisWarning == "" || *p.MinutesEstimatedShare != 0.6 || *p.MinutesEstimatedRuns != 600 {
		t.Fatalf("want warning, got %+v", p)
	}
	q := Panel{}
	q.WithMinutesBasis(10, 1000)
	if q.MinutesBasisWarning != "" || q.MinutesEstimatedShare == nil {
		t.Fatalf("unexpected warning: %+v", q)
	}
	r := Panel{}
	r.WithMinutesBasis(0, 0)
	if r.MinutesEstimatedShare != nil {
		t.Fatal("no runs must leave the basis unset")
	}
}

func TestWithCoverageWarnsBelowThreshold(t *testing.T) {
	p := Panel{MergedPRs: 7}
	p.WithCoverage(46)
	if p.AttributionWarning == "" || *p.AttributionCoverage >= MinAttributionCoverage {
		t.Fatalf("want warning, got %+v", p)
	}
	q := Panel{MergedPRs: 45}
	q.WithCoverage(46)
	if q.AttributionWarning != "" {
		t.Fatalf("unexpected warning: %s", q.AttributionWarning)
	}
}

func TestWithCoverageUsesAPIMergedCount(t *testing.T) {
	p := Panel{MergedPRs: 115, Since: time.Unix(0, 0), Until: time.Unix(0, 0).Add(24 * time.Hour)}
	p.WithCoverage(148)
	if p.MergedPRs != 148 || *p.MergedPRsAttributed != 115 || p.MergesPerHr != 6.17 {
		t.Fatalf("%+v", p)
	}
}
