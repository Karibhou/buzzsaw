package reviewtime

import (
	"time"

	"github.com/hivecommons/buzzsaw/internal/stats"
)

const (
	// LabelMeasured marks numbers taken from review start timestamps.
	LabelMeasured = "measured"
	// LabelEstimate marks numbers where any review start came from a comment
	// timestamp instead of a start-of-review timestamp.
	LabelEstimate = "estimate"
	decimals      = 2
	shareDecimals = 4
)

// Dist is a p50/p90 pair in minutes over N heads.
type Dist struct {
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	N   int     `json:"n"`
}

// Summary aggregates closed head clocks. Open clocks are counted but left out
// of the distributions, since their end is not known yet.
type Summary struct {
	Label string `json:"label"`
	// Heads is the number of head clocks with known CI end.
	Heads int `json:"heads"`
	Open  int `json:"open"`
	// WaitMinutes is review_pending time (whole wait when the throttle split is unknown).
	WaitMinutes Dist `json:"wait_minutes"`
	// ThrottledMinutes is review_throttled time over heads with a known split.
	ThrottledMinutes Dist `json:"throttled_minutes"`
	InReviewMinutes  Dist `json:"in_review_minutes"`
	// ThrottledShare is throttled time over total wait, null when no head has a known split.
	ThrottledShare *float64 `json:"throttled_share"`
	// WaitPerHead and InReviewPerHead are mean minutes over closed heads, used as minute sinks.
	WaitPerHead     float64 `json:"wait_minutes_per_head"`
	InReviewPerHead float64 `json:"in_review_minutes_per_head"`
	Estimated       int     `json:"estimated_heads"`
	// Coverage notes, set by the ingestion layer.
	PRsSampled int `json:"prs_sampled"`
	PRsTotal   int `json:"prs_total"`
}

func mins(d time.Duration) float64 { return d.Minutes() }

func dist(xs []float64) Dist {
	return Dist{P50: stats.Round(stats.Percentile(xs, 0.5), decimals), P90: stats.Round(stats.Percentile(xs, 0.9), decimals), N: len(xs)}
}

// Summarize aggregates clocks. It returns false when no head has any known
// review time, so callers report unknown rather than zero.
func Summarize(clocks []Clock) (Summary, bool) {
	s := Summary{Label: LabelMeasured}
	var wait, thr, inr, total []float64
	var thrSum, thrWaitSum float64
	for _, c := range clocks {
		if c.EligibleAt == nil {
			continue
		}
		s.Heads++
		if c.Open {
			s.Open++
			continue
		}
		if c.Estimated {
			s.Estimated++
		}
		if c.Wait != nil {
			wait = append(wait, mins(*c.Wait))
			total = append(total, mins(*c.Total()))
		}
		if c.Throttled != nil {
			thr = append(thr, mins(*c.Throttled))
			thrSum += mins(*c.Throttled)
			thrWaitSum += mins(*c.Total())
		}
		if c.InReview != nil {
			inr = append(inr, mins(*c.InReview))
		}
	}
	if len(wait) == 0 && len(inr) == 0 {
		return s, false
	}
	if s.Estimated > 0 {
		s.Label = LabelEstimate
	}
	s.WaitMinutes, s.ThrottledMinutes, s.InReviewMinutes = dist(wait), dist(thr), dist(inr)
	s.WaitPerHead = stats.Round(stats.Mean(total), decimals)
	s.InReviewPerHead = stats.Round(stats.Mean(inr), decimals)
	if thrWaitSum > 0 {
		v := stats.Round(thrSum/thrWaitSum, shareDecimals)
		s.ThrottledShare = &v
	} else if len(thr) > 0 {
		var zero float64
		s.ThrottledShare = &zero
	}
	return s, true
}
