// Package panel shapes measure and diagnose output into the single read-only
// document a dashboard panel renders. It is deterministic and does no I/O.
package panel

import (
	"fmt"
	"math"
	"time"

	"github.com/hivecommons/buzzsaw/internal/capacity"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/history"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/reviewtime"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

const (
	SchemaVersion = "1"
	// MinAttributionCoverage is the coverage below which the panel warns.
	MinAttributionCoverage = 0.9
	// MaxEstimatedRunShare is the share of runs timed at run level above which
	// the panel warns that its minute figures understate matrix workflows.
	MaxEstimatedRunShare = 0.05
	// Pace line for the default 250k merges per year profile (3x peak factor).
	PaceAvgPerHr  = 28.5
	PacePeakPerHr = 86.0
	// TopSinks is how many minute sinks the panel lists.
	TopSinks         = 5
	decimals         = 2
	coverageDecimals = 3
)

// Pace is the merge-rate target line.
type Pace struct {
	AvgPerHr  float64 `json:"avg_per_hr"`
	PeakPerHr float64 `json:"peak_per_hr"`
	Profile   string  `json:"profile"`
}

// Dist is a p50/p90 pair.
type Dist struct {
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
}

// Sink is a minute sink per head.
type Sink struct {
	Name           string  `json:"name"`
	Kind           string  `json:"kind"` // workflow, job or review
	MinutesPerHead float64 `json:"minutes_per_head"`
	Share          float64 `json:"share_of_total"`
}

// Saving is an estimated or measured saving.
type Saving struct {
	Value float64 `json:"value"`
	Label string  `json:"label"`
}

// Card is one recommendation card.
type Card struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	Rule            string `json:"rule"`
	Size            string `json:"size"`
	MinutesSaved    Saving `json:"est_minutes_saved_per_head"`
	EvidenceSummary string `json:"evidence_summary"`
	ReplayStatus    string `json:"replay_status"`
	IssueURL        string `json:"issue_url,omitempty"`
}

// Panel is the /v1/panel document.
type Panel struct {
	SchemaVersion       string    `json:"schema_version"`
	Repo                string    `json:"repo"`
	Branch              string    `json:"branch,omitempty"`
	Since               time.Time `json:"since"`
	Until               time.Time `json:"until"`
	WindowHours         float64   `json:"window_hours"`
	Heads               int       `json:"heads"`
	MergedPRs           int       `json:"merged_prs"`
	MergesPerHr         float64   `json:"merges_per_hr"`
	Pace                Pace      `json:"pace"`
	MinutesPerMergedPR  Dist      `json:"minutes_per_merged_pr"`
	MinutesPerMergedAvg float64   `json:"minutes_per_merged_pr_mean"`
	HeadsPerMergedPR    float64   `json:"heads_per_merged_pr"`
	// MergedPRsSeen is merged PRs the API reports in the window; omitted when unknown.
	MergedPRsSeen *int `json:"merged_prs_seen,omitempty"`
	// MergedPRsAttributed is merged PRs with at least one run in the window (the sample behind the per-PR averages).
	MergedPRsAttributed *int `json:"merged_prs_attributed,omitempty"`
	// AttributionCoverage is merged_prs / merged_prs_seen, capped at 1.
	AttributionCoverage *float64 `json:"attribution_coverage,omitempty"`
	// AttributionWarning is set when coverage is below MinAttributionCoverage.
	AttributionWarning string `json:"attribution_warning,omitempty"`
	// MinutesEstimatedRuns is the runs whose minutes are an estimate (run wall time, one
	// job per run) because the per refresh job fetch budget ran out; a sharded workflow
	// is counted once, not once per shard, so these runs understate runner minutes.
	MinutesEstimatedRuns *int `json:"minutes_estimated_runs,omitempty"`
	// MinutesEstimatedShare is minutes_estimated_runs over the runs in the window.
	MinutesEstimatedShare *float64 `json:"minutes_estimated_share,omitempty"`
	// MinutesBasisWarning is set when the estimated share exceeds MaxEstimatedRunShare.
	MinutesBasisWarning string `json:"minutes_basis_warning,omitempty"`
	// Scoreboard is the impact view against the pace; set when merged PR times are known.
	Scoreboard *Scoreboard `json:"scoreboard,omitempty"`
	// Review is the reviewer capacity view; set when a review source is configured.
	Review *Review `json:"review,omitempty"`
	// QueueSeconds is runner queue wait (job created to started); null when no per job data was read.
	QueueSeconds       *Dist  `json:"queue_seconds"`
	QueueSecondsN      int    `json:"queue_seconds_n"`
	QueueSecondsDefine string `json:"queue_seconds_defined_as"`
	// ChangeCI is the per merged change split of CI time into waiting for a
	// runner and running; absent until min_samples merged changes with full
	// job timestamps are in the window. It is computed in the same refresh
	// as the rest of the panel, so reading it costs no extra calls.
	ChangeCI          *measure.ChangeCI `json:"change_ci,omitempty"`
	ChangeCIDefinedAs string            `json:"change_ci_defined_as"`
	// Capacity is the runner capacity detector status; absent when the detector is disabled.
	Capacity *capacity.Status `json:"capacity,omitempty"`
	// ReviewTime is reviewer wait and in review time per head; set when review evidence was read.
	ReviewTime *reviewtime.Summary `json:"review_time,omitempty"`
	// History is the hourly series behind the sparklines; absent when history is disabled.
	History *history.View `json:"history,omitempty"`
	// Inputs for review time cards, not serialized.
	ciMinutesPerHead, ciWallP50 float64
	Sinks                       []Sink `json:"sinks"`
	Recommendations             []Card `json:"recommendations"`
	// Serving metadata set by the cached /v1/panel handler.
	State      string     `json:"state,omitempty"` // warming, fresh or stale
	Phase      string     `json:"phase,omitempty"` // quick (run-level timing only) or full
	ComputedAt *time.Time `json:"computed_at,omitempty"`
	Refreshing bool       `json:"refreshing,omitempty"`
	LastError  string     `json:"last_error,omitempty"`
}

// Build assembles the panel. issueURLs maps a recommendation ID to the URL of
// its labeled GitHub issue; it may be nil.
func Build(rep measure.Report, d diagnose.Diagnosis, issueURLs map[string]string) Panel {
	hours := rep.Until.Sub(rep.Since).Hours()
	p := Panel{
		SchemaVersion: SchemaVersion, Repo: rep.Repo, Branch: rep.Branch, Since: rep.Since, Until: rep.Until,
		WindowHours: stats.Round(hours, decimals), Heads: rep.Heads, MergedPRs: rep.Merged.Count,
		Pace:                Pace{AvgPerHr: PaceAvgPerHr, PeakPerHr: PacePeakPerHr, Profile: "250k"},
		MinutesPerMergedPR:  Dist{P50: rep.Merged.MinutesPerPRP50, P90: rep.Merged.MinutesPerPRP90},
		MinutesPerMergedAvg: rep.Merged.MinutesPerPR,
		HeadsPerMergedPR:    rep.Merged.HeadsPerPRMean,
		QueueSecondsDefine:  QueueDefinedAs,
		ChangeCI:            rep.ChangeCI,
		ChangeCIDefinedAs:   ChangeCIDefinedAs,
		ciMinutesPerHead:    rep.MinutesPerHead, ciWallP50: rep.WallMinutesP50,
		Sinks: []Sink{}, Recommendations: []Card{},
	}
	p.WithQueue(rep.QueueSeconds)
	if hours > 0 {
		p.MergesPerHr = stats.Round(float64(rep.Merged.Count)/hours, decimals)
	}
	for _, s := range d.Sinks {
		if len(p.Sinks) == TopSinks {
			break
		}
		p.Sinks = append(p.Sinks, Sink{Name: s.Name, Kind: s.Kind, MinutesPerHead: s.MinutesPerHead, Share: s.Share})
	}
	for _, r := range d.Recommendations {
		p.Recommendations = append(p.Recommendations, Card{
			ID: r.ID, Title: r.Title, Rule: r.Rule, Size: r.Size,
			MinutesSaved:    Saving{Value: r.EstMinutesSaved.Value, Label: r.EstMinutesSaved.Label},
			EvidenceSummary: r.Evidence.Summary, ReplayStatus: r.SafetyCheck.Replay.Status,
			IssueURL: issueURLs[r.ID],
		})
	}
	return p
}

// WithMinutesBasis records how many of the window's runs were timed by estimate
// rather than measured per job, and warns when the estimate is a large share so
// the minutes figures are not read as measured runner minutes.
func (p *Panel) WithMinutesBasis(estimated, runs int) {
	if runs <= 0 {
		return
	}
	share := stats.Round(float64(estimated)/float64(runs), coverageDecimals)
	p.MinutesEstimatedRuns = &estimated
	p.MinutesEstimatedShare = &share
	if share > MaxEstimatedRunShare {
		p.MinutesBasisWarning = fmt.Sprintf("estimate: %d of %d runs were timed as one job (run wall time) because the job fetch budget ran out; minutes per merged PR understate sharded workflows", estimated, runs)
	}
}

// WithCoverage records how many merged PRs the API saw in the window and flags
// low attribution so a dashboard card can warn that the counts undercount.
func (p *Panel) WithCoverage(seen int) {
	p.MergedPRsSeen = &seen
	if seen <= 0 {
		return
	}
	attributed := p.MergedPRs
	p.MergedPRsAttributed = &attributed
	// The API count is authoritative for throughput; runs only feed per-PR averages.
	if seen > p.MergedPRs {
		p.MergedPRs = seen
		if h := p.Until.Sub(p.Since).Hours(); h > 0 {
			p.MergesPerHr = stats.Round(float64(seen)/h, decimals)
		}
	}
	c := math.Min(1, float64(attributed)/float64(seen))
	c = stats.Round(c, coverageDecimals)
	p.AttributionCoverage = &c
	if c < MinAttributionCoverage {
		p.AttributionWarning = fmt.Sprintf("only %d of %d merged PRs in the window had runs to attribute; per-PR averages cover that subset", attributed, seen)
	}
}
