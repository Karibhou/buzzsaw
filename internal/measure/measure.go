// Package measure turns normalized runs into cost and latency metrics.
// Every number in a Report is measured from history, never estimated.
package measure

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

const (
	prWorkers = 8
	label     = "measured"
	decimals  = 2
	// rateDecimals keeps rates such as 0.0123 readable as percentages.
	rateDecimals = 4
)

// Dist is a latency distribution.
type Dist struct {
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	Max float64 `json:"max"`
	N   int     `json:"n"`
}

// Sink is a minute sink: a workflow or a job.
type Sink struct {
	Name           string  `json:"name"`
	Workflow       string  `json:"workflow,omitempty"`
	TotalMinutes   float64 `json:"total_minutes"`
	MinutesPerHead float64 `json:"minutes_per_head"`
	Jobs           int     `json:"jobs"`
	MeanMinutes    float64 `json:"mean_minutes"`
	P50Minutes     float64 `json:"p50_minutes"`
	P90Minutes     float64 `json:"p90_minutes"`
	FailureRate    float64 `json:"failure_rate"`
	CancelMinutes  float64 `json:"cancelled_minutes"`
}

// MergedPRs summarizes cost per merged PR.
type MergedPRs struct {
	Count           int     `json:"count"`
	HeadsPerPRMean  float64 `json:"heads_per_pr_mean"`
	MinutesPerPR    float64 `json:"minutes_per_pr_mean"`
	MinutesPerPRP50 float64 `json:"minutes_per_pr_p50"`
	MinutesPerPRP90 float64 `json:"minutes_per_pr_p90"`
}

// Report is the measure output. It is the JSON contract consumed by the HTTP
// API and, later, a Hive dashboard panel.
type Report struct {
	Label             string    `json:"label"`
	Backend           string    `json:"backend"`
	Repo              string    `json:"repo"`
	Branch            string    `json:"branch,omitempty"`
	Since             time.Time `json:"since,omitempty"`
	Until             time.Time `json:"until,omitempty"`
	Heads             int       `json:"heads"`
	Runs              int       `json:"runs"`
	Jobs              int       `json:"jobs"`
	RunsPerHead       float64   `json:"runs_per_head"`
	JobsPerHead       float64   `json:"jobs_per_head"`
	MinutesPerHead    float64   `json:"minutes_per_head_mean"`
	MinutesPerHeadP50 float64   `json:"minutes_per_head_p50"`
	TotalMinutes      float64   `json:"total_minutes"`
	WallMinutesP50    float64   `json:"wall_minutes_p50"`
	WallMinutesP90    float64   `json:"wall_minutes_p90"`
	QueueSeconds      Dist      `json:"queue_seconds"`
	JobFailureRate    float64   `json:"job_failure_rate"`
	JobCancelRate     float64   `json:"job_cancel_rate"`
	RunFailureRate    float64   `json:"run_failure_rate"`
	RunCancelRate     float64   `json:"run_cancel_rate"`
	CancelledShare    float64   `json:"cancelled_minutes_share"`
	Merged            MergedPRs `json:"merged_prs"`
	Workflows         []Sink    `json:"workflow_sinks"`
	JobSinks          []Sink    `json:"job_sinks"`
	// MinutesBasis explains minutes_per_head_mean when some runs in the
	// window were timed by run-level estimate; nil when none were.
	MinutesBasis *ci.MinutesBasis `json:"minutes_basis,omitempty"`
}

type head struct {
	minutes, cancelled float64
	runs, jobs, fails  int
	first, last        time.Time
}

// PRSource resolves merge state; ci.Adapter satisfies it.
type PRSource interface {
	PullRequest(ctx context.Context, number int) (ci.PullRequest, error)
}

// Heads groups runs by head SHA and returns per-head minute totals; it is
// shared with diagnose.
func headsOf(runs []ci.Run) map[string]*head {
	hs := map[string]*head{}
	for _, r := range runs {
		h := hs[r.HeadSHA]
		if h == nil {
			h = &head{}
			hs[r.HeadSHA] = h
		}
		h.runs++
		for _, j := range r.Jobs {
			if !j.Ran() {
				continue
			}
			m := j.Minutes()
			h.minutes += m
			h.jobs++
			if j.Conclusion == ci.ConclusionCancelled {
				h.cancelled += m
			}
			if j.Conclusion == ci.ConclusionFailure {
				h.fails++
			}
			if h.first.IsZero() || j.StartedAt.Before(h.first) {
				h.first = j.StartedAt
			}
			if j.CompletedAt.After(h.last) {
				h.last = j.CompletedAt
			}
		}
	}
	return hs
}

// Compute builds a Report from runs. prs may be nil, which skips the merged-PR
// section.
func Compute(ctx context.Context, runs []ci.Run, prs PRSource) (Report, error) {
	hs := headsOf(runs)
	rep := Report{Label: label, Heads: len(hs), Runs: len(runs)}

	var perHead, wall []float64
	var cancelled, total float64
	var failedJobs, cancelledJobs, jobs int
	for _, h := range hs {
		perHead = append(perHead, h.minutes)
		total += h.minutes
		cancelled += h.cancelled
		jobs += h.jobs
		failedJobs += h.fails
		if !h.first.IsZero() {
			wall = append(wall, h.last.Sub(h.first).Minutes())
		}
	}
	rep.Jobs = jobs
	rep.TotalMinutes = total
	if rep.Heads > 0 {
		rep.RunsPerHead = float64(rep.Runs) / float64(rep.Heads)
		rep.JobsPerHead = float64(jobs) / float64(rep.Heads)
		rep.MinutesPerHead = total / float64(rep.Heads)
		rep.MinutesPerHeadP50 = stats.Median(perHead)
	}
	rep.WallMinutesP50 = stats.Percentile(wall, 0.5)
	rep.WallMinutesP90 = stats.Percentile(wall, 0.9)
	if total > 0 {
		rep.CancelledShare = cancelled / total
	}

	var queue []float64
	var runFail, runCancel int
	for _, r := range runs {
		switch r.Conclusion {
		case ci.ConclusionFailure:
			runFail++
		case ci.ConclusionCancelled:
			runCancel++
		}
		for _, j := range r.Jobs {
			if q, ok := j.QueueSeconds(); ok {
				queue = append(queue, q)
			}
			if j.Ran() && j.Conclusion == ci.ConclusionCancelled {
				cancelledJobs++
			}
		}
	}
	rep.QueueSeconds = Dist{P50: stats.Percentile(queue, 0.5), P90: stats.Percentile(queue, 0.9), Max: stats.Max(queue), N: len(queue)}
	if jobs > 0 {
		rep.JobFailureRate = float64(failedJobs) / float64(jobs)
		rep.JobCancelRate = float64(cancelledJobs) / float64(jobs)
	}
	if len(runs) > 0 {
		rep.RunFailureRate = float64(runFail) / float64(len(runs))
		rep.RunCancelRate = float64(runCancel) / float64(len(runs))
	}

	rep.Workflows, rep.JobSinks = sinks(runs, rep.Heads)

	if prs != nil {
		m, err := mergedPRs(ctx, runs, hs, prs)
		if err != nil {
			return rep, err
		}
		rep.Merged = m
	}
	// Count from the runs themselves, not an adapter-wide counter: the counter
	// is reset per ListRuns and says nothing about a filtered or overlapping
	// slice, so the share could skew or exceed 100%.
	if basis, hasBasis := ci.NewMinutesBasis(countEstimatedRuns(runs), len(runs)); hasBasis {
		rep.MinutesBasis = &basis
	}
	round(&rep)
	return rep, nil
}

func sinks(runs []ci.Run, heads int) (wf, jb []Sink) {
	type acc struct {
		s    Sink
		durs []float64
		fail int
	}
	wfs, jbs := map[string]*acc{}, map[string]*acc{}
	add := func(m map[string]*acc, key, name, workflow string, j ci.Job) {
		a := m[key]
		if a == nil {
			a = &acc{s: Sink{Name: name, Workflow: workflow}}
			m[key] = a
		}
		mins := j.Minutes()
		a.s.TotalMinutes += mins
		a.s.Jobs++
		a.durs = append(a.durs, mins)
		if j.Conclusion == ci.ConclusionFailure {
			a.fail++
		}
		if j.Conclusion == ci.ConclusionCancelled {
			a.s.CancelMinutes += mins
		}
	}
	for _, r := range runs {
		for _, j := range r.Jobs {
			if !j.Ran() {
				continue
			}
			add(wfs, r.Workflow, r.Workflow, "", j)
			add(jbs, r.Workflow+" / "+j.Name, j.Name, r.Workflow, j)
		}
	}
	finish := func(m map[string]*acc) []Sink {
		var out []Sink
		for _, a := range m {
			s := a.s
			if heads > 0 {
				s.MinutesPerHead = s.TotalMinutes / float64(heads)
			}
			s.MeanMinutes = stats.Mean(a.durs)
			s.P50Minutes = stats.Median(a.durs)
			s.P90Minutes = stats.Percentile(a.durs, 0.9)
			if s.Jobs > 0 {
				s.FailureRate = float64(a.fail) / float64(s.Jobs)
			}
			out = append(out, s)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].TotalMinutes != out[j].TotalMinutes {
				return out[i].TotalMinutes > out[j].TotalMinutes
			}
			return out[i].Workflow+out[i].Name < out[j].Workflow+out[j].Name
		})
		return out
	}
	return finish(wfs), finish(jbs)
}

// PRHeads maps each PR number to the head SHAs seen for it.
func PRHeads(runs []ci.Run) map[int]map[string]bool {
	m := map[int]map[string]bool{}
	for _, r := range runs {
		for _, p := range r.PRs {
			if m[p.Number] == nil {
				m[p.Number] = map[string]bool{}
			}
			m[p.Number][r.HeadSHA] = true
		}
	}
	return m
}

// MergedSet resolves which PRs merged, in parallel.
func MergedSet(ctx context.Context, nums []int, prs PRSource) (map[int]bool, error) {
	merged := make(map[int]bool, len(nums))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, prWorkers)
	var firstErr error
	for _, n := range nums {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			pr, err := prs.PullRequest(ctx, n)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			merged[n] = pr.Merged
		}()
	}
	wg.Wait()
	return merged, firstErr
}

func mergedPRs(ctx context.Context, runs []ci.Run, hs map[string]*head, prs PRSource) (MergedPRs, error) {
	prh := PRHeads(runs)
	nums := make([]int, 0, len(prh))
	for n := range prh {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	merged, err := MergedSet(ctx, nums, prs)
	if err != nil {
		return MergedPRs{}, err
	}
	var mins, heads []float64
	for _, n := range nums {
		if !merged[n] {
			continue
		}
		m := 0.0
		for sha := range prh[n] {
			if h := hs[sha]; h != nil {
				m += h.minutes
			}
		}
		mins = append(mins, m)
		heads = append(heads, float64(len(prh[n])))
	}
	return MergedPRs{Count: len(mins), HeadsPerPRMean: stats.Mean(heads), MinutesPerPR: stats.Mean(mins), MinutesPerPRP50: stats.Median(mins), MinutesPerPRP90: stats.Percentile(mins, 0.9)}, nil
}

func round(r *Report) {
	f := func(p *float64) { *p = stats.Round(*p, decimals) }
	for _, p := range []*float64{&r.RunsPerHead, &r.JobsPerHead, &r.MinutesPerHead, &r.MinutesPerHeadP50, &r.TotalMinutes, &r.WallMinutesP50, &r.WallMinutesP90,
		&r.QueueSeconds.P50, &r.QueueSeconds.P90, &r.QueueSeconds.Max,
		&r.Merged.HeadsPerPRMean, &r.Merged.MinutesPerPR, &r.Merged.MinutesPerPRP50, &r.Merged.MinutesPerPRP90} {
		f(p)
	}
	for _, p := range []*float64{&r.JobFailureRate, &r.JobCancelRate, &r.RunFailureRate, &r.RunCancelRate, &r.CancelledShare} {
		*p = stats.Round(*p, rateDecimals)
	}
	for _, list := range [][]Sink{r.Workflows, r.JobSinks} {
		for i := range list {
			s := &list[i]
			for _, p := range []*float64{&s.TotalMinutes, &s.MinutesPerHead, &s.MeanMinutes, &s.P50Minutes, &s.P90Minutes, &s.CancelMinutes} {
				f(p)
			}
			s.FailureRate = stats.Round(s.FailureRate, rateDecimals)
		}
	}
}

// countEstimatedRuns counts runs timed by a run-level estimate: those holding
// a ci.Job marked Estimated.
func countEstimatedRuns(runs []ci.Run) int {
	n := 0
	for _, r := range runs {
		for _, j := range r.Jobs {
			if j.Estimated {
				n++
				break
			}
		}
	}
	return n
}
