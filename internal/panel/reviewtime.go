package panel

import (
	"fmt"
	"io"
	"sort"

	"github.com/hivecommons/buzzsaw/internal/history"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/reviewtime"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

const (
	// ThrottledShareLimit is the throttled share of review wait above which
	// the panel recommends acting on reviewer capacity.
	ThrottledShareLimit = 0.20
	// KindReview marks the review minute sinks.
	KindReview = "review"
	// Recommendation rule ids for the review time cards.
	RuleReviewWaitExceedsCI  = "review-wait-exceeds-ci"
	RuleReviewThrottledShare = "review-throttled-share"
	SinkReviewWait           = "review wait"
	SinkInReview             = "in review"
	pct                      = 100
)

// QueueDefinedAs states what queue_seconds measures.
const QueueDefinedAs = "runner queue wait: job created_at to started_at, from per job data (measured); null when no job data was read"

// WithQueue sets the queue time card from the measured distribution. With no
// samples (the quick phase reads run level data only) it is null, not 0.
func (p *Panel) WithQueue(d measure.Dist) {
	p.QueueSecondsN, p.QueueSeconds = d.N, nil
	if d.N > 0 {
		p.QueueSeconds = &Dist{P50: d.P50, P90: d.P90}
	}
}

// WithReviewTime attaches the review time summary, adds review wait and in
// review as minute sinks per head next to the CI sinks, and adds the review
// time recommendation cards. ok false (no data) leaves the panel unchanged.
func (p *Panel) WithReviewTime(s reviewtime.Summary, ok bool) {
	if !ok {
		return
	}
	p.ReviewTime = &s
	if p.Scoreboard != nil {
		p.Scoreboard.ReviewTime = &s
	}
	total := p.ciMinutesPerHead + s.WaitPerHead + s.InReviewPerHead
	if total > 0 {
		scale := p.ciMinutesPerHead / total
		for i := range p.Sinks {
			p.Sinks[i].Share = stats.Round(p.Sinks[i].Share*scale, coverageDecimals)
		}
		p.Sinks = append(p.Sinks,
			Sink{Name: SinkReviewWait, Kind: KindReview, MinutesPerHead: s.WaitPerHead, Share: stats.Round(s.WaitPerHead/total, coverageDecimals)},
			Sink{Name: SinkInReview, Kind: KindReview, MinutesPerHead: s.InReviewPerHead, Share: stats.Round(s.InReviewPerHead/total, coverageDecimals)})
		sort.SliceStable(p.Sinks, func(i, j int) bool { return p.Sinks[i].MinutesPerHead > p.Sinks[j].MinutesPerHead })
	}
	p.reviewCards(s)
}

func (p *Panel) reviewCards(s reviewtime.Summary) {
	wait := s.WaitMinutes.P50 + s.ThrottledMinutes.P50
	if s.WaitMinutes.N > 0 && p.ciWallP50 > 0 && wait > p.ciWallP50 {
		p.Recommendations = append(p.Recommendations, Card{
			ID: RuleReviewWaitExceedsCI, Rule: RuleReviewWaitExceedsCI, Size: "M",
			Title:           "Review wait exceeds CI time",
			MinutesSaved:    Saving{Value: stats.Round(wait-p.ciWallP50, decimals), Label: "estimate"},
			EvidenceSummary: fmt.Sprintf("Median review wait is %.1f min against %.1f min of CI wall time on %d heads (%s). Heads wait longer for a reviewer than for CI; add reviewer capacity or review heads sooner after CI is green. Saving is an estimate of the excess wait per head.", wait, p.ciWallP50, s.WaitMinutes.N, s.Label),
			ReplayStatus:    "not_applicable",
		})
	}
	if s.ThrottledShare != nil && *s.ThrottledShare > ThrottledShareLimit {
		p.Recommendations = append(p.Recommendations, Card{
			ID: RuleReviewThrottledShare, Rule: RuleReviewThrottledShare, Size: "M",
			Title:           "Reviews are throttled by provider headroom",
			MinutesSaved:    Saving{Value: stats.Round(s.ThrottledMinutes.P50, decimals), Label: "estimate"},
			EvidenceSummary: fmt.Sprintf("%.0f%% of review wait was spent throttled for provider headroom (limit %.0f%%), %d heads with a known split. Add provider quota or spread reviewer load; the saving is an estimate of the median throttled minutes per head.", *s.ThrottledShare*pct, ThrottledShareLimit*pct, s.ThrottledMinutes.N),
			ReplayStatus:    "not_applicable",
		})
	}
}

// HistoryValues returns the current values of the tracked stats for the
// history store. Stats with no data are absent (stored as null, not zero).
func (p *Panel) HistoryValues() map[string]float64 {
	v := map[string]float64{history.MergesPerHr: p.MergesPerHr}
	if p.MergedPRs > 0 {
		v[history.MinutesPerPR] = p.MinutesPerMergedPR.P50
		v[history.HeadsPerPR] = p.HeadsPerMergedPR
	}
	if p.QueueSeconds != nil {
		v[history.QueueP50] = p.QueueSeconds.P50
		v[history.QueueP90] = p.QueueSeconds.P90
	}
	if c := p.Capacity; c != nil && c.QueuedChecks != nil {
		v[history.QueuedChecks] = float64(*c.QueuedChecks)
	}
	if r := p.ReviewTime; r != nil {
		if r.WaitMinutes.N > 0 {
			v[history.ReviewWaitP50] = r.WaitMinutes.P50 + r.ThrottledMinutes.P50
		}
		if r.InReviewMinutes.N > 0 {
			v[history.InReviewP50] = r.InReviewMinutes.P50
		}
		if r.ThrottledShare != nil {
			v[history.ThrottledPct] = *r.ThrottledShare
		}
	}
	return v
}

// WithHistory attaches the sparkline history.
func (p *Panel) WithHistory(v history.View) { p.History = &v }

// WriteMetrics writes the panel as Prometheus text. Review series appear only
// when review time is known; nothing is written as 0 for unknown data. The
// capacity state gauge appears when the detector is enabled and reports
// unknown as a real value, not as missing data.
func (p Panel) WriteMetrics(w io.Writer) {
	repo := fmt.Sprintf("repo=%q", p.Repo)
	seen := map[string]bool{}
	gauge := func(name, help string, labels string, v float64) {
		if !seen[name] {
			seen[name] = true
			fmt.Fprintf(w, "# HELP buzzsaw_%s %s\n# TYPE buzzsaw_%s gauge\n", name, help, name)
		}
		fmt.Fprintf(w, "buzzsaw_%s{%s%s} %g\n", name, repo, labels, v)
	}
	gauge("panel_merges_per_hr", "Merged PRs per hour in the window.", "", p.MergesPerHr)
	if p.QueueSeconds != nil {
		gauge("panel_runner_queue_seconds", "Runner queue wait (job created to started), p50 and p90.", `,quantile="0.5"`, p.QueueSeconds.P50)
		gauge("panel_runner_queue_seconds", "Runner queue wait (job created to started), p50 and p90.", `,quantile="0.9"`, p.QueueSeconds.P90)
	}
	if c := p.Capacity; c != nil {
		gauge("capacity_state", "Runner capacity detector state (0 ok, 1 watching, 2 shortfall, 3 unknown).", "", capacityStateValue(c.State))
	}
	r := p.ReviewTime
	if r == nil {
		return
	}
	for _, d := range []struct {
		name string
		d    reviewtime.Dist
	}{{"review_wait_minutes", r.WaitMinutes}, {"review_throttled_minutes", r.ThrottledMinutes}, {"in_review_minutes", r.InReviewMinutes}} {
		if d.d.N == 0 {
			continue
		}
		gauge(d.name, "Reviewer time per head in minutes ("+r.Label+").", `,quantile="0.5"`, d.d.P50)
		gauge(d.name, "Reviewer time per head in minutes ("+r.Label+").", `,quantile="0.9"`, d.d.P90)
	}
	if r.ThrottledShare != nil {
		gauge("review_throttled_share", "Throttled share of review wait (0 to 1).", "", *r.ThrottledShare)
	}
}
