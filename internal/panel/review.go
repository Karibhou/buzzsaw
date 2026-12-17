package panel

import (
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

// ReviewLabel marks the review numbers as read from the review source.
const ReviewLabel = "measured"

// Review is the review capacity view: how many open PRs wait for reviews on
// their current head and whether the reviewer pool is throttled. It is read
// from the review source (hive), not derived from CI runs.
type Review struct {
	Label   string `json:"label"`
	Pending int    `json:"pending"`
	// Throttled counts waiting PRs with no review dispatched because reviewer
	// provider headroom is below the floor.
	Throttled         int     `json:"throttled"`
	Ready             int     `json:"ready"`
	OldestWaitSeconds float64 `json:"oldest_wait_seconds"`
	// HeadroomPct is null when the source reports no reading.
	HeadroomPct    *float64 `json:"headroom_pct"`
	MinHeadroomPct float64  `json:"min_headroom_pct"`
	PoolThrottled  bool     `json:"pool_throttled"`
}

// ReviewFromReport summarises a review report as of now.
func ReviewFromReport(r review.Report, now time.Time) Review {
	out := Review{Label: ReviewLabel, MinHeadroomPct: r.Capacity.MinHeadroomPct, PoolThrottled: r.Capacity.Throttled}
	if r.Capacity.HeadroomPct >= 0 {
		v := r.Capacity.HeadroomPct
		out.HeadroomPct = &v
	}
	var oldest time.Duration
	for _, e := range r.Entries {
		switch e.State {
		case review.Ready:
			out.Ready++
			continue
		case review.Throttled:
			out.Throttled++
		default:
			out.Pending++
		}
		if !e.WaitingSince.IsZero() && now.Sub(e.WaitingSince) > oldest {
			oldest = now.Sub(e.WaitingSince)
		}
	}
	out.OldestWaitSeconds = stats.Round(oldest.Seconds(), decimals)
	return out
}

// WithReview attaches the review view to the panel and its scoreboard.
func (p *Panel) WithReview(r Review) {
	p.Review = &r
	if p.Scoreboard != nil {
		p.Scoreboard.Review = &r
	}
}
