package diagnose

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

// Job concurrency thresholds.
const (
	// DefaultSelfHostedLabel is the runs-on label GitHub gives every
	// self-hosted runner. Pools that do not carry it (for example an ARC
	// scale set named only by its set name) need --self-hosted-labels.
	DefaultSelfHostedLabel = "self-hosted"
	// capSaturationRatio is the share of the job cap at which hosted demand is
	// saturated: little or no room remains for more shard or job fan-out. It
	// matches the size model's fan-out headroom ratio.
	capSaturationRatio = 0.9
	// maxFanOutLanes bounds the fan-out lanes cited in the job-cap evidence.
	maxFanOutLanes = 5
	secondsPerMin  = 60
	percentile50   = 0.5
	percentile90   = 0.9
)

// PoolLoad is the measured load of one side of the hosted/self-hosted split.
type PoolLoad struct {
	Jobs           int     `json:"jobs"`
	Minutes        float64 `json:"minutes"`
	MinutesPerHead float64 `json:"minutes_per_head"`
	// PeakConcurrentJobs is the most jobs of this side running at one instant.
	PeakConcurrentJobs int     `json:"peak_concurrent_jobs"`
	QueueSecondsP50    float64 `json:"queue_seconds_p50"`
	QueueSecondsP90    float64 `json:"queue_seconds_p90"`
	QueueN             int     `json:"queue_n"`
}

// Concurrency splits job history into hosted and self-hosted runners and
// compares the measured hosted peak against the plan's job-count cap. The cap
// limits how many jobs run at once, not how many runner minutes they spend, so
// it is reported apart from every minutes figure. Self-hosted minutes are
// never counted as hosted.
type Concurrency struct {
	Label            string   `json:"label"`
	SelfHostedLabels []string `json:"self_hosted_labels"`
	Hosted           PoolLoad `json:"hosted"`
	SelfHosted       PoolLoad `json:"self_hosted"`
	// JobCap is the hosted plan's concurrent job limit; 0 when not given.
	JobCap int `json:"job_cap,omitempty"`
	// HeadroomJobs is JobCap minus the hosted peak; nil when JobCap is 0.
	HeadroomJobs *int `json:"headroom_jobs,omitempty"`
	// Saturated is true when the hosted peak reaches capSaturationRatio of JobCap.
	Saturated bool `json:"saturated"`
	// Verdict is the fan-out guidance; empty when JobCap is 0.
	Verdict string `json:"verdict,omitempty"`
}

// selfHostedSet returns the lowercased self-hosted label set, defaulting to
// DefaultSelfHostedLabel.
func selfHostedSet(labels []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		if l != "" && !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		out = []string{DefaultSelfHostedLabel}
	}
	sort.Strings(out)
	return out
}

// isSelfHosted reports whether any runs-on label of j is a self-hosted label.
// A job with no labels counts as hosted.
func isSelfHosted(j ci.Job, set []string) bool {
	for _, l := range j.Labels {
		l = strings.ToLower(l)
		for _, s := range set {
			if l == s {
				return true
			}
		}
	}
	return false
}

type interval struct{ start, end time.Time }

// peakConcurrent returns the most intervals open at one instant. An interval
// ending exactly when another starts does not overlap it.
func peakConcurrent(iv []interval) int {
	type edge struct {
		at    time.Time
		delta int
	}
	edges := make([]edge, 0, 2*len(iv))
	for _, i := range iv {
		edges = append(edges, edge{i.start, 1}, edge{i.end, -1})
	}
	slices.SortFunc(edges, func(a, b edge) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.delta, b.delta)) })
	cur, peak := 0, 0
	for _, e := range edges {
		cur += e.delta
		peak = max(peak, cur)
	}
	return peak
}

type poolAcc struct {
	load  PoolLoad
	iv    []interval
	waits []float64
}

func (p *poolAcc) add(j ci.Job) {
	if q, ok := j.QueueSeconds(); ok {
		p.waits = append(p.waits, q)
	}
	if !j.Ran() {
		return
	}
	p.load.Jobs++
	p.load.Minutes += j.Minutes()
	p.iv = append(p.iv, interval{j.StartedAt, j.CompletedAt})
}

func (p *poolAcc) finish(heads int) PoolLoad {
	l := p.load
	l.Minutes = round(l.Minutes)
	if heads > 0 {
		l.MinutesPerHead = round(p.load.Minutes / float64(heads))
	}
	l.PeakConcurrentJobs = peakConcurrent(p.iv)
	l.QueueN = len(p.waits)
	l.QueueSecondsP50 = round(stats.Percentile(p.waits, percentile50))
	l.QueueSecondsP90 = round(stats.Percentile(p.waits, percentile90))
	return l
}

// measureConcurrency builds the hosted/self-hosted split over runs.
func measureConcurrency(runs []ci.Run, heads int, opts Options) Concurrency {
	set := selfHostedSet(opts.SelfHostedLabels)
	var hosted, self poolAcc
	for _, r := range runs {
		for _, j := range r.Jobs {
			if isSelfHosted(j, set) {
				self.add(j)
			} else {
				hosted.add(j)
			}
		}
	}
	c := Concurrency{Label: recommend.LabelMeasured, SelfHostedLabels: set, Hosted: hosted.finish(heads), SelfHosted: self.finish(heads), JobCap: opts.JobCap}
	if opts.JobCap > 0 {
		h := opts.JobCap - c.Hosted.PeakConcurrentJobs
		c.HeadroomJobs = &h
		c.Saturated = float64(c.Hosted.PeakConcurrentJobs) >= float64(opts.JobCap)*capSaturationRatio
		c.Verdict = capVerdict(c)
	}
	return c
}

func capVerdict(c Concurrency) string {
	if c.Saturated {
		return fmt.Sprintf("Saturated: hosted jobs peaked at %d of a %d job cap. Use internal parallelism (test runner workers in one job) or a larger runner before adding shards or jobs, and move heavy lanes to self-hosted runners before fanning out.", c.Hosted.PeakConcurrentJobs, c.JobCap)
	}
	return fmt.Sprintf("Headroom: hosted jobs peaked at %d of a %d job cap, %d jobs free. Shard or job fan-out is fine; a lane that needs isolation (for example a GUI lane) may keep a dedicated runner.", c.Hosted.PeakConcurrentJobs, c.JobCap, *c.HeadroomJobs)
}

// fanOutLane is a hosted job name that runs as several jobs per run.
type fanOutLane struct {
	workflow, job string
	perRun        float64
	minutes       float64
}

// fanOutLanes ranks hosted lanes by mean jobs per run, keeping those with at
// least minShards jobs per run.
func (a *analysis) fanOutLanes(set []string) []fanOutLane {
	type acc struct {
		runs, jobs int
		mins       float64
	}
	g := map[[2]string]*acc{}
	for _, r := range a.runs {
		per := map[string]int{}
		mins := map[string]float64{}
		for _, j := range r.Jobs {
			if !j.Ran() || isSelfHosted(j, set) {
				continue
			}
			n := Normalize(j.Name)
			per[n]++
			mins[n] += j.Minutes()
		}
		for n, c := range per {
			k := [2]string{r.Workflow, n}
			x := g[k]
			if x == nil {
				x = &acc{}
				g[k] = x
			}
			x.runs++
			x.jobs += c
			x.mins += mins[n]
		}
	}
	var out []fanOutLane
	for k, x := range g {
		if per := float64(x.jobs) / float64(x.runs); per >= minShards {
			out = append(out, fanOutLane{workflow: k[0], job: k[1], perRun: per, minutes: x.mins})
		}
	}
	slices.SortFunc(out, func(a, b fanOutLane) int {
		return cmp.Or(cmp.Compare(b.perRun, a.perRun), cmp.Compare(a.workflow, b.workflow), cmp.Compare(a.job, b.job))
	})
	if len(out) > maxFanOutLanes {
		out = out[:maxFanOutLanes]
	}
	return out
}

// jobCapSaturated fires when measured hosted concurrency reaches the job cap.
func (a *analysis) jobCapSaturated() []recommend.Recommendation {
	c := a.conc
	if c.JobCap <= 0 || !c.Saturated || c.Hosted.Jobs < a.opts.MinSamples {
		return nil
	}
	lanes := a.fanOutLanes(c.SelfHostedLabels)
	r := a.base(recommend.RuleJobCapSaturated, fmt.Sprintf("Hosted jobs saturate the %d job cap: parallelize inside jobs before fanning out", c.JobCap), recommend.Target{})
	metrics := []recommend.Metric{
		metric("job cap", float64(c.JobCap), "jobs"),
		metric("peak concurrent hosted jobs", float64(c.Hosted.PeakConcurrentJobs), "jobs"),
		metric("peak concurrent self-hosted jobs", float64(c.SelfHosted.PeakConcurrentJobs), "jobs"),
		metric("hosted queue wait p90", c.Hosted.QueueSecondsP90, "s"),
		metric("self-hosted queue wait p90", c.SelfHosted.QueueSecondsP90, "s"),
		metric("hosted minutes per head", c.Hosted.MinutesPerHead, "min"),
		metric("self-hosted minutes per head", c.SelfHosted.MinutesPerHead, "min"),
	}
	var names []string
	for _, l := range lanes {
		names = append(names, fmt.Sprintf("%q (%s) %.1f jobs per run", l.job, l.workflow, l.perRun))
		metrics = append(metrics, metric("jobs per run: "+l.workflow+" / "+l.job, l.perRun, "jobs"))
	}
	laneText := fmt.Sprintf("none at or above %d jobs per run", minShards)
	if len(names) > 0 {
		laneText = strings.Join(names, ", ")
	}
	r.Evidence = recommend.Evidence{
		Summary: fmt.Sprintf("Hosted jobs peaked at %d concurrent against a job cap of %d (%.0f%% saturation threshold). The cap limits jobs at once, not runner minutes, so each extra shard queues behind it: hosted queue wait p90 is %.0f s against %.0f s on self-hosted runners. Hosted lanes that fan out most: %s.", c.Hosted.PeakConcurrentJobs, c.JobCap, capSaturationRatio*100, c.Hosted.QueueSecondsP90, c.SelfHosted.QueueSecondsP90, laneText),
		Metrics: metrics,
	}
	r.ProposedChange.Kind = "internal_parallelism"
	r.ProposedChange.Description = "Before adding shards or matrix jobs, run tests in parallel inside one job (test runner workers) or on a larger runner, merge thin shards of the lanes above, and move heavy lanes to self-hosted runners. A lane that needs isolation (for example a GUI lane) may keep a dedicated runner when the slots freed elsewhere fund it."
	r.Outcome = fmt.Sprintf("Peak concurrent hosted jobs fall below %.0f%% of the %d job cap, so hosted jobs stop queueing on the cap.", capSaturationRatio*100, c.JobCap)
	r.AcceptanceCriteria = []string{
		fmt.Sprintf("Peak concurrent hosted jobs stay below %d over a window of 20 or more heads.", int(float64(c.JobCap)*capSaturationRatio)),
		"Hosted queue wait p90 falls, measured by buzzsaw diagnose.",
		"Total runner minutes per head do not increase.",
	}
	r.EstMinutesSaved = recommend.Saving{Value: 0, Label: recommend.LabelEstimate, Basis: "The job cap limits concurrency, not runner minutes; this change moves work into fewer jobs and does not cut minutes."}
	w := recommend.Saving{Value: round(c.Hosted.QueueSecondsP50 / secondsPerMin), Label: recommend.LabelEstimate, Basis: "Median measured hosted queue wait per job, an upper bound on the wall time recovered if the cap stops binding."}
	r.EstWallSaved = &w
	r.SafetyCheck.Description = "Consolidating shards changes how tests are scheduled, not which tests run; verify the merged job runs the full test set and that required check names still resolve."
	r.SafetyCheck.Replay = notApplicable("Concurrency change; no history replay applies. Verified after merge by re-measuring peak concurrent hosted jobs.")
	r.Rollback = "Restore the previous shard or matrix layout and runs-on labels."
	r.Size = recommend.SizeM
	return []recommend.Recommendation{r}
}
