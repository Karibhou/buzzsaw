package diagnose

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/recommend"
)

var c0 = time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

func cmin(m float64) time.Time { return c0.Add(time.Duration(m * float64(time.Minute))) }

// capRuns builds runs heads apart by an hour. Each run fans out shards hosted
// jobs of "test" (10 min, 2 min queue) at once and one 30 min self-hosted
// "build" job on the bihar pool (no queue).
func capRuns(heads, shards int) []ci.Run {
	var runs []ci.Run
	for h := 0; h < heads; h++ {
		base := float64(h * 60)
		r := ci.Run{ID: int64(h + 1), Workflow: "ci", Event: ci.EventPullRequest, HeadSHA: fmt.Sprintf("sha%d", h), Conclusion: ci.ConclusionSuccess, Attempt: 1, CreatedAt: cmin(base), PRs: []ci.PRRef{{Number: 1}}}
		for s := 0; s < shards; s++ {
			r.Jobs = append(r.Jobs, ci.Job{Name: fmt.Sprintf("test (%d)", s+1), Conclusion: ci.ConclusionSuccess, CreatedAt: cmin(base), StartedAt: cmin(base + 2), CompletedAt: cmin(base + 12), Labels: []string{"ubuntu-latest"}})
		}
		r.Jobs = append(r.Jobs, ci.Job{Name: "build", Conclusion: ci.ConclusionSuccess, CreatedAt: cmin(base), StartedAt: cmin(base), CompletedAt: cmin(base + 30), Labels: []string{"Bihar"}})
		runs = append(runs, r)
	}
	return runs
}

func capRec(d Diagnosis) *recommend.Recommendation {
	for i := range d.Recommendations {
		if d.Recommendations[i].Rule == recommend.RuleJobCapSaturated {
			return &d.Recommendations[i]
		}
	}
	return nil
}

// TestJobCapSaturationVsHeadroom: the same history with 56 concurrent hosted
// jobs saturates a 60 job cap (Team) but has headroom under 180 (Enterprise),
// and the guidance differs.
func TestJobCapSaturationVsHeadroom(t *testing.T) {
	runs := capRuns(5, 56)
	selfHosted := []string{"bihar", "karnataka"}
	cases := []struct {
		name      string
		cap       int
		saturated bool
		headroom  int
		verdict   string
	}{
		{"team 60 cap saturated", 60, true, 4, "internal parallelism"},
		{"enterprise 180 cap headroom", 180, false, 124, "fan-out is fine"},
	}
	verdicts := map[string]bool{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := diagnoseWith(t, runs, Options{MinSamples: 3, JobCap: c.cap, SelfHostedLabels: selfHosted})
			cc := d.Concurrency
			if cc.Hosted.PeakConcurrentJobs != 56 || cc.SelfHosted.PeakConcurrentJobs != 1 {
				t.Fatalf("peaks hosted %d self-hosted %d", cc.Hosted.PeakConcurrentJobs, cc.SelfHosted.PeakConcurrentJobs)
			}
			if cc.Saturated != c.saturated || cc.HeadroomJobs == nil || *cc.HeadroomJobs != c.headroom {
				t.Fatalf("saturated %v headroom %v, want %v %d", cc.Saturated, cc.HeadroomJobs, c.saturated, c.headroom)
			}
			if !strings.Contains(cc.Verdict, c.verdict) {
				t.Errorf("verdict %q lacks %q", cc.Verdict, c.verdict)
			}
			verdicts[cc.Verdict] = true
			r := capRec(d)
			if (r != nil) != c.saturated {
				t.Fatalf("job-cap rule fired %v, want %v", r != nil, c.saturated)
			}
			if r == nil {
				return
			}
			if r.EstMinutesSaved.Value != 0 || r.EstMinutesSaved.Label != recommend.LabelEstimate || r.EstWallSaved == nil || r.EstWallSaved.Value != 2 {
				t.Errorf("savings %+v wall %+v", r.EstMinutesSaved, r.EstWallSaved)
			}
			if !strings.Contains(r.Evidence.Summary, `"test" (ci) 56.0 jobs per run`) || !strings.Contains(r.ProposedChange.Description, "self-hosted") {
				t.Errorf("evidence lacks fan-out lane or self-hosted guidance: %s / %s", r.Evidence.Summary, r.ProposedChange.Description)
			}
		})
	}
	if len(verdicts) != 2 {
		t.Errorf("60 and 180 caps gave the same verdict")
	}
}

// TestSelfHostedMinutesSeparate: self-hosted minutes and queue waits are
// reported apart from hosted ones and never added to them.
func TestSelfHostedMinutesSeparate(t *testing.T) {
	runs := capRuns(4, 3)
	cases := []struct {
		name                 string
		labels               []string
		hostedMin, selfMin   float64
		hostedJobs, selfJobs int
		hostedQ90            float64
	}{
		{"bihar labelled self-hosted", []string{"bihar"}, 120, 120, 12, 4, 120},
		{"default label leaves bihar hosted", nil, 240, 0, 16, 0, 120},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cc := diagnoseWith(t, runs, Options{MinSamples: 3, SelfHostedLabels: c.labels}).Concurrency
			if cc.Hosted.Minutes != c.hostedMin || cc.SelfHosted.Minutes != c.selfMin || cc.Hosted.Jobs != c.hostedJobs || cc.SelfHosted.Jobs != c.selfJobs {
				t.Fatalf("hosted %+v self-hosted %+v", cc.Hosted, cc.SelfHosted)
			}
			if cc.Hosted.QueueSecondsP90 != c.hostedQ90 || cc.Label != recommend.LabelMeasured {
				t.Errorf("hosted queue p90 %v label %q", cc.Hosted.QueueSecondsP90, cc.Label)
			}
			if cc.JobCap != 0 || cc.HeadroomJobs != nil || cc.Verdict != "" || cc.Saturated {
				t.Errorf("no cap given but got %+v", cc)
			}
		})
	}
}

func TestPeakConcurrent(t *testing.T) {
	iv := func(a, b float64) interval { return interval{cmin(a), cmin(b)} }
	cases := []struct {
		name string
		in   []interval
		want int
	}{
		{"empty", nil, 0},
		{"back to back do not overlap", []interval{iv(0, 10), iv(10, 20)}, 1},
		{"nested", []interval{iv(0, 30), iv(5, 10), iv(6, 8)}, 3},
		{"staggered", []interval{iv(0, 10), iv(5, 15), iv(12, 20)}, 2},
	}
	for _, c := range cases {
		if got := peakConcurrent(c.in); got != c.want {
			t.Errorf("%s: peak %d, want %d", c.name, got, c.want)
		}
	}
}

func TestSelfHostedSet(t *testing.T) {
	if got := selfHostedSet([]string{" Bihar", "", "bihar", "karnataka"}); strings.Join(got, ",") != "bihar,karnataka" {
		t.Errorf("set %v", got)
	}
	if got := selfHostedSet(nil); len(got) != 1 || got[0] != DefaultSelfHostedLabel {
		t.Errorf("default %v", got)
	}
}
