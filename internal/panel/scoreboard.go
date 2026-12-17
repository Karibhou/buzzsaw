package panel

import (
	"math"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/reviewtime"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

const (
	// RecentShortHours and RecentLongHours are the trailing windows for the
	// current merge rate, which moves faster than the 24h average.
	RecentShortHours = 1
	RecentLongHours  = 6
	pctScale         = 100.0
	// ReasonNoLedger explains a null rescued count.
	ReasonNoLedger = "no unstick ledger source configured"
	// ReasonNoQueueMarker explains a null queue split.
	ReasonNoQueueMarker = "queue marker search unavailable"
)

// MergePaths splits merged PRs by how they reached the base branch.
type MergePaths struct {
	QueueAdmitted int `json:"queue_admitted"`
	Direct        int `json:"direct"`
	// Source states how queue admission is detected, so the number can be audited.
	Source string `json:"source"`
}

// Rescued counts merged PRs that unstick or the loop pushed (rerun failed
// jobs, update branch) before they merged. Count is null when no ledger exists.
type Rescued struct {
	Count  *int   `json:"count"`
	Reason string `json:"reason,omitempty"`
}

// Scoreboard is the impact view: where the merge rate is against the pace.
// Every field is derived from merged PR timestamps from the API, not from runs.
type Scoreboard struct {
	MergesPerHr     float64 `json:"merges_per_hr"`
	Last1hPerHr     float64 `json:"last_1h_per_hr"`
	Last6hPerHr     float64 `json:"last_6h_per_hr"`
	PeakHourMerges  int     `json:"peak_hour_merges"`
	PctOfAvgPace    float64 `json:"pct_of_avg_pace"`
	PctOfPeakPace   float64 `json:"pct_of_peak_pace"`
	GapToAvgPerHr   float64 `json:"gap_to_avg_per_hr"`
	GapToPeakPerHr  float64 `json:"gap_to_peak_per_hr"`
	BuildsPerMerge  float64 `json:"builds_per_merge"`
	BuildsDefinedAs string  `json:"builds_defined_as"`
	// MinutesToMerge is PR opened to merged. It includes human wait, so read
	// it as lead time, not CI time.
	MinutesToMerge Dist        `json:"minutes_to_merge"`
	MergePaths     *MergePaths `json:"merge_paths"`
	Rescued        Rescued     `json:"rescued_by_unstick"`
	// Review is set when a review source is configured; see Review.
	Review *Review `json:"review,omitempty"`
	// ReviewTime is set when review evidence was read; see reviewtime.Summary.
	ReviewTime *reviewtime.Summary `json:"review_time,omitempty"`
}

// WithScoreboard derives the scoreboard from the merged PR list. queue is the
// set of PR numbers the queue marker was found on; nil means unknown. The API
// list is authoritative for throughput, so it also feeds the coverage fields.
func (p *Panel) WithScoreboard(prs []ci.MergedPR, queue map[int]bool, queueSource string) {
	p.WithCoverage(len(prs))
	hours := p.Until.Sub(p.Since).Hours()
	sb := Scoreboard{
		MergesPerHr:     p.MergesPerHr,
		BuildsPerMerge:  p.HeadsPerMergedPR,
		BuildsDefinedAs: "head commits built per merged PR (heads_per_merged_pr)",
		Rescued:         Rescued{Reason: ReasonNoLedger},
	}
	sb.Last1hPerHr = recent(prs, p.Until, RecentShortHours, hours)
	sb.Last6hPerHr = recent(prs, p.Until, RecentLongHours, hours)
	buckets := map[int64]int{}
	var ttm []float64
	for _, m := range prs {
		b := int64(p.Until.Sub(m.MergedAt) / time.Hour)
		buckets[b]++
		if buckets[b] > sb.PeakHourMerges {
			sb.PeakHourMerges = buckets[b]
		}
		if !m.CreatedAt.IsZero() && m.MergedAt.After(m.CreatedAt) {
			ttm = append(ttm, m.MergedAt.Sub(m.CreatedAt).Minutes())
		}
	}
	sb.MinutesToMerge = Dist{P50: stats.Round(stats.Percentile(ttm, 0.5), decimals), P90: stats.Round(stats.Percentile(ttm, 0.9), decimals)}
	sb.PctOfAvgPace = stats.Round(sb.MergesPerHr/PaceAvgPerHr*pctScale, 1)
	sb.PctOfPeakPace = stats.Round(sb.MergesPerHr/PacePeakPerHr*pctScale, 1)
	sb.GapToAvgPerHr = stats.Round(math.Max(0, PaceAvgPerHr-sb.MergesPerHr), decimals)
	sb.GapToPeakPerHr = stats.Round(math.Max(0, PacePeakPerHr-sb.MergesPerHr), decimals)
	if queue != nil {
		mp := MergePaths{Source: queueSource}
		for _, m := range prs {
			if queue[m.Number] {
				mp.QueueAdmitted++
			}
		}
		mp.Direct = len(prs) - mp.QueueAdmitted
		sb.MergePaths = &mp
	}
	p.Scoreboard = &sb
}

// WithRescued records the number of unstick rescues, or why it is unknown.
func (p *Panel) WithRescued(count *int, reason string) {
	if p.Scoreboard == nil {
		return
	}
	p.Scoreboard.Rescued = Rescued{Count: count, Reason: reason}
	if count != nil {
		p.Scoreboard.Rescued.Reason = ""
	}
}

// recent is the merge rate over the trailing h hours, or the window rate when
// the window is shorter than h.
func recent(prs []ci.MergedPR, until time.Time, h, windowHours float64) float64 {
	if windowHours < h {
		h = windowHours
	}
	if h <= 0 {
		return 0
	}
	cut := until.Add(-time.Duration(h * float64(time.Hour)))
	n := 0
	for _, m := range prs {
		if m.MergedAt.After(cut) {
			n++
		}
	}
	return stats.Round(float64(n)/h, decimals)
}
