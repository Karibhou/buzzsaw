package panel

import (
	"bytes"
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/history"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/reviewtime"
)

func summary(wait, thr, inr float64, share *float64) reviewtime.Summary {
	return reviewtime.Summary{
		Label: reviewtime.LabelMeasured, Heads: 10,
		WaitMinutes: reviewtime.Dist{P50: wait, P90: wait * 2, N: 10}, ThrottledMinutes: reviewtime.Dist{P50: thr, N: 10},
		InReviewMinutes: reviewtime.Dist{P50: inr, P90: inr * 2, N: 10}, ThrottledShare: share,
		WaitPerHead: wait + thr, InReviewPerHead: inr,
	}
}

func f(v float64) *float64 { return &v }

func TestQueueIsNullWithoutSamples(t *testing.T) {
	var p Panel
	p.WithQueue(measure.Dist{})
	if p.QueueSeconds != nil || p.QueueSecondsN != 0 {
		t.Fatalf("no samples must be null, got %+v", p.QueueSeconds)
	}
	p.WithQueue(measure.Dist{P50: 12, P90: 40, N: 3})
	if p.QueueSeconds == nil || p.QueueSeconds.P50 != 12 || p.QueueSecondsN != 3 {
		t.Fatalf("%+v", p.QueueSeconds)
	}
}

func TestWithReviewTimeSinksAndCards(t *testing.T) {
	tests := []struct {
		name      string
		s         reviewtime.Summary
		ciWall    float64
		wantRules []string
	}{
		{"wait under CI and low throttle", summary(5, 0, 8, f(0.05)), 20, nil},
		{"wait exceeds CI", summary(30, 0, 8, f(0.05)), 20, []string{RuleReviewWaitExceedsCI}},
		{"throttled share over 20 percent", summary(5, 4, 8, f(0.25)), 20, []string{RuleReviewThrottledShare}},
		{"exactly 20 percent does not fire", summary(5, 1, 8, f(0.20)), 20, nil},
		{"unknown share does not fire", summary(5, 0, 8, nil), 20, nil},
		{"both", summary(30, 10, 8, f(0.5)), 20, []string{RuleReviewWaitExceedsCI, RuleReviewThrottledShare}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := Panel{Sinks: []Sink{{Name: "tests", Kind: "workflow", MinutesPerHead: 10, Share: 1}}, ciMinutesPerHead: 10, ciWallP50: tc.ciWall, Recommendations: []Card{}}
			p.WithReviewTime(tc.s, true)
			var got []string
			for _, c := range p.Recommendations {
				got = append(got, c.Rule)
			}
			if strings.Join(got, ",") != strings.Join(tc.wantRules, ",") {
				t.Fatalf("rules %v want %v", got, tc.wantRules)
			}
			kinds := map[string]bool{}
			var share float64
			for _, s := range p.Sinks {
				kinds[s.Name] = true
				share += s.Share
			}
			if !kinds[SinkReviewWait] || !kinds[SinkInReview] || share < 0.99 || share > 1.01 {
				t.Fatalf("sinks %+v", p.Sinks)
			}
		})
	}
}

func TestWithReviewTimeUnknownLeavesPanelAlone(t *testing.T) {
	p := Panel{Sinks: []Sink{}, Recommendations: []Card{}}
	p.WithReviewTime(reviewtime.Summary{}, false)
	if p.ReviewTime != nil || len(p.Sinks) != 0 {
		t.Fatalf("%+v", p)
	}
}

func TestHistoryValuesOmitUnknown(t *testing.T) {
	p := Panel{MergesPerHr: 0}
	v := p.HistoryValues()
	if x, ok := v[history.MergesPerHr]; !ok || x != 0 || len(v) != 1 {
		t.Fatalf("only merges_per_hr (a real zero) expected: %v", v)
	}
}

func TestWriteMetrics(t *testing.T) {
	p := Panel{Repo: "o/r", ReviewTime: ptrSummary(summary(5, 1, 8, f(0.1)))}
	var b bytes.Buffer
	p.WriteMetrics(&b)
	out := b.String()
	for _, want := range []string{`buzzsaw_review_wait_minutes{repo="o/r",quantile="0.9"} 10`, `buzzsaw_in_review_minutes{repo="o/r",quantile="0.5"} 8`, `buzzsaw_review_throttled_share{repo="o/r"} 0.1`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "runner_queue") || strings.Count(out, "# TYPE buzzsaw_review_wait_minutes") != 1 {
		t.Errorf("unexpected output:\n%s", out)
	}
}

func ptrSummary(s reviewtime.Summary) *reviewtime.Summary { return &s }
