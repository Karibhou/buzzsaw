// Package size implements the Buzzsaw capacity model: Little's law for work in
// flight, a two-stage queue (per-PR fast checks, per-batch full suite), and a
// base-churn model for what happens without a merge queue.
//
// Every default except Hive's measured 135 runner minutes per head is an
// unverified assumption. See docs/sizing-model.md.
package size

import (
	"fmt"
	"math"

	"github.com/hivecommons/buzzsaw/internal/stats"
)

// Calendar and conversion constants.
const (
	hoursPerYear  = 8760.0
	minPerHour    = 60.0
	livelockHeads = 10.0 // heads per PR above which a repo without a queue does not converge
	// lanePeakTarget is the per-lane peak merges/hr of the partitioned design (the 250k peak shape).
	lanePeakTarget = 86.0
)

// Queue kinds.
const (
	QueueBatched     = "batched"
	QueueSpeculative = "speculative_pipeline"
	QueuePartitioned = "partitioned_lanes"
)

// Tier names.
const (
	Tier250k = "250k"
	Tier1M   = "1m"
	Tier5M   = "5m"
)

// Reference job-count caps for common GitHub plans, for CLI help text only.
// The model takes --job-cap as a plain number because a plan's cap can change
// and an Enterprise org can request a higher one.
const (
	ReferenceJobCapTeam       = 60
	ReferenceJobCapEnterprise = 180
)

// fanOutHeadroomRatio: hosted demand at or above this share of the job cap is
// saturated, meaning no job-count headroom remains for more shard/job fan-out.
const fanOutHeadroomRatio = 0.9

// Params are the model inputs.
type Params struct {
	MergesPerYear float64 `json:"merges_per_year"`
	PeakFactor    float64 `json:"peak_factor"`
	QueueWaitMin  float64 `json:"queue_wait_min"`     // W
	H1            float64 `json:"h1_heads_per_pr"`    // PR-level heads with a queue
	M1            float64 `json:"m1_min_per_pr_head"` // PR-level fast checks, runner min
	M2            float64 `json:"m2_min_per_batch"`   // full suite per batch, runner min
	Batch         float64 `json:"batch_size"`         // B
	PassRate      float64 `json:"pass_rate"`          // p, per-PR pass rate
	BisectFactor  float64 `json:"bisect_c"`           // c
	Utilization   float64 `json:"utilization"`        // U
	NodeCostHr    float64 `json:"node_cost_per_hr"`
	CIWallMin     float64 `json:"ci_wall_min"`
	StaleProb     float64 `json:"stale_prob_per_landing"`
	Queue         string  `json:"queue"`
	DonorShare    float64 `json:"donor_share"`

	// Today's pipeline, for the comparison column.
	HeadsPerPR float64 `json:"heads_per_pr_today"`
	MinPerHead float64 `json:"min_per_head_today"`

	RunnerCPU    float64 `json:"runner_cpu"`
	RunnerMemGiB float64 `json:"runner_mem_gib"`
	NodeCPU      float64 `json:"node_cpu"`
	NodeMemGiB   float64 `json:"node_mem_gib"`
	// RunnersPerNode overrides the CPU/memory derived value when positive.
	RunnersPerNode int `json:"runners_per_node_override,omitempty"`

	// JobCap is the hosted plan's concurrent job-count limit (for example a
	// Team or Enterprise cap); 0 means the job cap is not modeled. A job cap
	// limits how many jobs run at once regardless of runner minutes spent, so
	// it is tracked separately from the runner-minutes cost above.
	JobCap int `json:"job_cap,omitempty"`
	// SelfHostedCapacity is the number of self-hosted runner slots available
	// to absorb peak demand above JobCap; those slots count against neither
	// the job cap nor hosted cost.
	SelfHostedCapacity int `json:"self_hosted_capacity,omitempty"`
	// ObservedPeakJobs is an optional measured cross-check: the actual peak
	// concurrent job count seen in history, for comparison against the
	// modeled estimate.
	ObservedPeakJobs int `json:"observed_peak_jobs,omitempty"`
}

// Preset returns the parameters of a tier. Tier-specific values (H1, M1, M2,
// B, p, queue) reproduce the plan's R of about 68, 52 and 39 runner minutes
// per merged PR; the rest are shared defaults.
func Preset(tier string) (Params, error) {
	p := Params{
		PeakFactor: 3, QueueWaitMin: 8, BisectFactor: 1, Utilization: 0.7,
		NodeCostHr: 0.054, CIWallMin: 12, StaleProb: 0.0525,
		HeadsPerPR: 2.7, MinPerHead: 135,
		RunnerCPU: 1.75, RunnerMemGiB: 3.5, NodeCPU: 3.9, NodeMemGiB: 16,
		M2: 50,
	}
	switch tier {
	case Tier250k:
		p.MergesPerYear, p.H1, p.M1, p.Batch, p.PassRate, p.Queue = 250_000, 1.25, 42.3, 4, 0.95, QueueBatched
	case Tier1M:
		p.MergesPerYear, p.H1, p.M1, p.Batch, p.PassRate, p.Queue = 1_000_000, 1.2, 35.0, 6, 0.97, QueueSpeculative
	case Tier5M:
		p.MergesPerYear, p.H1, p.M1, p.Batch, p.PassRate, p.Queue = 5_000_000, 1.1, 29.3, 8, 0.99, QueuePartitioned
	default:
		return p, fmt.Errorf("unknown tier %q (want %s, %s or %s)", tier, Tier250k, Tier1M, Tier5M)
	}
	return p, nil
}

// TierFor picks the nearest tier preset for an arbitrary merge rate.
func TierFor(mergesPerYear float64) string {
	switch {
	case mergesPerYear <= 500_000:
		return Tier250k
	case mergesPerYear <= 2_500_000:
		return Tier1M
	default:
		return Tier5M
	}
}

// Validate rejects inputs that would divide by zero or be meaningless.
func (p Params) Validate() error {
	checks := []struct {
		name string
		v    float64
		ok   bool
	}{
		{"merges-per-year", p.MergesPerYear, p.MergesPerYear > 0},
		{"peak-factor", p.PeakFactor, p.PeakFactor >= 1},
		{"batch", p.Batch, p.Batch >= 1},
		{"pass-rate", p.PassRate, p.PassRate > 0 && p.PassRate <= 1},
		{"utilization", p.Utilization, p.Utilization > 0 && p.Utilization <= 1},
		{"runner-cpu", p.RunnerCPU, p.RunnerCPU > 0},
		{"node-cpu", p.NodeCPU, p.NodeCPU > 0},
		{"runner-mem-gib", p.RunnerMemGiB, p.RunnerMemGiB > 0},
		{"node-mem-gib", p.NodeMemGiB, p.NodeMemGiB > 0},
		{"donor-share", p.DonorShare, p.DonorShare >= 0 && p.DonorShare <= 1},
		{"queue-wait-min", p.QueueWaitMin, p.QueueWaitMin > 0},
		{"h1", p.H1, p.H1 > 0},
		{"m1", p.M1, p.M1 > 0},
		{"m2", p.M2, p.M2 >= 0},
		{"ci-wall-min", p.CIWallMin, p.CIWallMin > 0},
		{"stale-prob", p.StaleProb, p.StaleProb >= 0 && p.StaleProb < 1},
		{"node-cost-hr", p.NodeCostHr, p.NodeCostHr >= 0},
		{"heads-per-pr", p.HeadsPerPR, p.HeadsPerPR >= 1},
		{"min-per-head", p.MinPerHead, p.MinPerHead > 0},
	}
	for _, c := range checks {
		if !c.ok || math.IsNaN(c.v) || math.IsInf(c.v, 0) {
			return fmt.Errorf("invalid %s: %v", c.name, c.v)
		}
	}
	if p.RunnersPerNode < 0 {
		return fmt.Errorf("invalid runners-per-node: %d", p.RunnersPerNode)
	}
	if p.JobCap < 0 {
		return fmt.Errorf("invalid job-cap: %d", p.JobCap)
	}
	if p.SelfHostedCapacity < 0 {
		return fmt.Errorf("invalid self-hosted-capacity: %d", p.SelfHostedCapacity)
	}
	if p.ObservedPeakJobs < 0 {
		return fmt.Errorf("invalid observed-peak-jobs: %d", p.ObservedPeakJobs)
	}
	return nil
}

// RunnersPerNodeCount is limited by CPU and memory, or the override.
func (p Params) RunnersPerNodeCount() (int, error) {
	if p.RunnersPerNode > 0 {
		return p.RunnersPerNode, nil
	}
	n := int(math.Min(math.Floor(p.NodeCPU/p.RunnerCPU), math.Floor(p.NodeMemGiB/p.RunnerMemGiB)))
	if n < 1 {
		return 0, fmt.Errorf("a runner (%.2f CPU, %.2f GiB) does not fit on a node (%.2f CPU, %.2f GiB)", p.RunnerCPU, p.RunnerMemGiB, p.NodeCPU, p.NodeMemGiB)
	}
	return n, nil
}

// Result is the size output and JSON contract.
type Result struct {
	Label          string   `json:"label"`
	Tier           string   `json:"tier"`
	Params         Params   `json:"params"`
	Notes          []string `json:"notes"`
	MergesPerHrAvg float64  `json:"merges_per_hr_avg"`
	MergesPerHrPk  float64  `json:"merges_per_hr_peak"`
	MergeIntervalS struct {
		Avg  float64 `json:"avg"`
		Peak float64 `json:"peak"`
	} `json:"merge_interval_seconds"`

	// Little's law and queue.
	InFlightPRs      float64 `json:"in_flight_prs"`
	QueueDepth       float64 `json:"queue_depth_batches"`
	BatchIntervalMin float64 `json:"batch_interval_min"`
	ConcurrentBatch  int     `json:"concurrent_batches"`
	MergeQueue       string  `json:"merge_queue"`
	Lanes            int     `json:"lanes"`

	// Two-stage cost.
	BisectK      float64 `json:"batch_failure_factor_k"`
	Stage1Min    float64 `json:"stage1_min_per_merged_pr"`
	Stage2Min    float64 `json:"stage2_min_per_merged_pr"`
	RPerMergedPR float64 `json:"runner_min_per_merged_pr"`
	Stage1Share  float64 `json:"stage1_share"`
	PeakRunners  float64 `json:"peak_runners"`
	AvgRunners   float64 `json:"avg_runners"`
	OwnedRunners float64 `json:"owned_runners"`
	RunnersPerNd int     `json:"runners_per_node"`
	PeakNodes    int     `json:"peak_nodes"`
	ComputePerYr float64 `json:"compute_cost_per_year_usd"`

	// Base churn without a queue.
	LandingsPerWall float64 `json:"merges_landing_per_ci_wall_at_peak"`
	HeadsNoQueue    float64 `json:"heads_per_pr_without_queue"`
	NoQueueConverge bool    `json:"without_queue_converges"`

	Today Today `json:"today"`

	// JobCapacity is nil when Params.JobCap is not set: the job-count cap is
	// not modeled.
	JobCapacity *JobCapacity `json:"job_capacity,omitempty"`
}

// JobCapacity compares modeled peak concurrent runner demand (PeakRunners)
// against a hosted plan's job-count cap. A job cap limits how many jobs run
// at once no matter how few runner minutes they spend, so saturating it calls
// for internal parallelism (fewer, bigger jobs) or self-hosted capacity
// before adding more shards or jobs. Self-hosted runners absorb demand above
// the cap up to SelfHostedCapacity; their minutes are reported separately
// here and are never counted toward Result's hosted cost fields.
type JobCapacity struct {
	JobCap             int `json:"job_cap"`
	SelfHostedCapacity int `json:"self_hosted_capacity"`
	// ObservedPeakJobs is measured; everything else here is estimate.
	ObservedPeakJobs      int     `json:"observed_peak_jobs,omitempty"`
	PeakRunnersHosted     float64 `json:"peak_runners_hosted"`
	PeakRunnersSelfHosted float64 `json:"peak_runners_self_hosted"`
	// HeadroomJobs is JobCap minus PeakRunnersHosted; negative means the
	// hosted pool alone would exceed the cap even after self-hosted offload.
	HeadroomJobs float64 `json:"headroom_jobs"`
	// Saturated is true when hosted demand leaves little or no room under the
	// cap for more shard or job fan-out.
	Saturated bool `json:"saturated"`
	// SelfHostedMinPerMergedPR and HostedMinPerMergedPR split
	// Result.RPerMergedPR by where the peak demand runs. They are reported
	// separately and are not part of Result.ComputePerYr, which prices only
	// the hosted-equivalent pool.
	SelfHostedMinPerMergedPR float64 `json:"self_hosted_min_per_merged_pr"`
	HostedMinPerMergedPR     float64 `json:"hosted_min_per_merged_pr"`
	Recommendation           string  `json:"recommendation"`
}

// Today is the same load at the current per-PR cost.
type Today struct {
	RPerMergedPR float64 `json:"runner_min_per_merged_pr"`
	PeakRunners  float64 `json:"peak_runners"`
	PeakNodes    int     `json:"peak_nodes"`
	ComputePerYr float64 `json:"compute_cost_per_year_usd"`
}

// UnverifiedNote is printed with every result.
const UnverifiedNote = "Defaults are unverified assumptions, except 135 runner minutes per head measured on Hive. Replace them with `buzzsaw measure` output before relying on these numbers."

// Compute evaluates the model.
func Compute(p Params) (Result, error) {
	var r Result
	if err := p.Validate(); err != nil {
		return r, err
	}
	rpn, err := p.RunnersPerNodeCount()
	if err != nil {
		return r, err
	}
	r.Label = "estimate"
	r.Params = p
	r.Notes = []string{UnverifiedNote}
	r.MergesPerHrAvg = p.MergesPerYear / hoursPerYear
	r.MergesPerHrPk = r.MergesPerHrAvg * p.PeakFactor
	r.MergeIntervalS.Avg = 3600 / r.MergesPerHrAvg
	r.MergeIntervalS.Peak = 3600 / r.MergesPerHrPk

	// Little's law: PRs in flight = arrival rate x wait.
	r.InFlightPRs = r.MergesPerHrPk * p.QueueWaitMin / minPerHour
	r.QueueDepth = r.InFlightPRs / p.Batch
	r.BatchIntervalMin = minPerHour * p.Batch / r.MergesPerHrPk
	r.ConcurrentBatch = int(math.Ceil(p.CIWallMin / r.BatchIntervalMin))
	r.MergeQueue = p.Queue
	if p.Queue == QueuePartitioned {
		r.Lanes = int(math.Ceil(r.MergesPerHrPk / lanePeakTarget))
	}

	// Two-stage cost per merged PR.
	r.BisectK = 1 + (1-math.Pow(p.PassRate, p.Batch))*p.BisectFactor
	r.Stage1Min = p.H1 * p.M1
	r.Stage2Min = p.M2 / p.Batch * r.BisectK
	r.RPerMergedPR = r.Stage1Min + r.Stage2Min
	r.Stage1Share = r.Stage1Min / r.RPerMergedPR

	// Donors may absorb stage 1 only; the owned floor never drops below stage 2.
	owned := r.Stage2Min + r.Stage1Min*(1-p.DonorShare)
	r.PeakRunners = r.MergesPerHrPk * r.RPerMergedPR / minPerHour / p.Utilization
	r.OwnedRunners = r.MergesPerHrPk * owned / minPerHour / p.Utilization
	r.AvgRunners = r.MergesPerHrAvg * r.RPerMergedPR / minPerHour / p.Utilization
	r.RunnersPerNd = rpn
	r.PeakNodes = int(math.Ceil(r.OwnedRunners / float64(rpn)))
	r.ComputePerYr = p.MergesPerYear * owned / minPerHour * p.NodeCostHr / float64(rpn) / p.Utilization

	// Base churn: each landing during a CI wall makes a PR stale with
	// probability q; expected heads is the inverse of the survival chance.
	r.LandingsPerWall = r.MergesPerHrPk * p.CIWallMin / minPerHour
	r.HeadsNoQueue = math.Pow(1-p.StaleProb, -r.LandingsPerWall)
	r.NoQueueConverge = r.HeadsNoQueue <= livelockHeads

	r.Today = today(p, r.MergesPerHrPk, rpn)
	r.JobCapacity = jobCapacity(p, r.PeakRunners, r.RPerMergedPR)
	if p.ObservedPeakJobs > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf(
			"Observed peak jobs (measured): %d vs modeled peak concurrent runners (estimate): %.0f.",
			p.ObservedPeakJobs, r.PeakRunners))
	}
	roundResult(&r)
	return r, nil
}

// jobCapacity compares peakRunners against Params.JobCap; nil when no cap is
// modeled. Self-hosted capacity absorbs demand above the cap first, up to
// SelfHostedCapacity, before the remainder counts as hosted.
func jobCapacity(p Params, peakRunners, rPerMergedPR float64) *JobCapacity {
	if p.JobCap <= 0 {
		return nil
	}
	jc := &JobCapacity{JobCap: p.JobCap, SelfHostedCapacity: p.SelfHostedCapacity, ObservedPeakJobs: p.ObservedPeakJobs}
	overflow := math.Max(peakRunners-float64(p.JobCap), 0)
	jc.PeakRunnersSelfHosted = math.Min(overflow, float64(p.SelfHostedCapacity))
	jc.PeakRunnersHosted = peakRunners - jc.PeakRunnersSelfHosted
	jc.HeadroomJobs = float64(p.JobCap) - jc.PeakRunnersHosted
	jc.Saturated = jc.PeakRunnersHosted >= float64(p.JobCap)*fanOutHeadroomRatio
	if peakRunners > 0 {
		jc.SelfHostedMinPerMergedPR = jc.PeakRunnersSelfHosted / peakRunners * rPerMergedPR
		jc.HostedMinPerMergedPR = rPerMergedPR - jc.SelfHostedMinPerMergedPR
	}
	jc.Recommendation = jobCapRecommendation(*jc)
	return jc
}

func jobCapRecommendation(jc JobCapacity) string {
	if jc.Saturated {
		return fmt.Sprintf(
			"Hosted demand (%.0f runners) leaves little or no headroom under the %d-job cap. "+
				"Use internal parallelism (parallel test runners inside one job) or a larger runner before adding shards; "+
				"move heavy lanes to self-hosted runners before fanning out into more jobs.",
			jc.PeakRunnersHosted, jc.JobCap)
	}
	return fmt.Sprintf(
		"Hosted demand (%.0f runners) has %.0f jobs of headroom under the %d-job cap; shard or job fan-out is fine. "+
			"Lanes that need isolation (for example a GUI lane) may still keep dedicated runners, funded by savings elsewhere.",
		jc.PeakRunnersHosted, jc.HeadroomJobs, jc.JobCap)
}

func today(p Params, peak float64, rpn int) Today {
	rr := p.HeadsPerPR * p.MinPerHead
	runners := peak * rr / minPerHour / p.Utilization
	return Today{
		RPerMergedPR: rr,
		PeakRunners:  runners,
		PeakNodes:    int(math.Ceil(runners / float64(rpn))),
		ComputePerYr: p.MergesPerYear * rr / minPerHour * p.NodeCostHr / float64(rpn) / p.Utilization,
	}
}

func roundResult(r *Result) {
	rd := func(x *float64, n int) { *x = stats.Round(*x, n) }
	for _, x := range []*float64{&r.MergesPerHrAvg, &r.MergesPerHrPk, &r.MergeIntervalS.Avg, &r.MergeIntervalS.Peak, &r.InFlightPRs, &r.QueueDepth, &r.BatchIntervalMin, &r.BisectK, &r.Stage1Min, &r.Stage2Min, &r.RPerMergedPR, &r.PeakRunners, &r.OwnedRunners, &r.AvgRunners, &r.LandingsPerWall, &r.HeadsNoQueue, &r.Today.RPerMergedPR, &r.Today.PeakRunners} {
		rd(x, 2)
	}
	rd(&r.Stage1Share, 3)
	rd(&r.ComputePerYr, 0)
	rd(&r.Today.ComputePerYr, 0)
	if r.JobCapacity != nil {
		jc := r.JobCapacity
		for _, x := range []*float64{&jc.PeakRunnersHosted, &jc.PeakRunnersSelfHosted, &jc.HeadroomJobs, &jc.SelfHostedMinPerMergedPR, &jc.HostedMinPerMergedPR} {
			rd(x, 2)
		}
	}
}
