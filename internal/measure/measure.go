// Package measure turns normalized runs into cost and latency metrics.
// Every number in a Report is measured from history, never estimated.
package measure

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/panics"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

const (
	prWorkers = 8
	label     = "measured"
	decimals  = 2
	// rateDecimals keeps rates such as 0.0123 readable as percentages.
	rateDecimals = 4
	// DefaultMinSamples is the fewest merged changes the change CI split
	// (Report.ChangeCI) needs before it is reported.
	DefaultMinSamples = 5
)

// Options tune Compute. The zero value uses every default.
type Options struct {
	// MinSamples is the fewest merged changes behind the change CI split
	// before that section is reported; zero uses DefaultMinSamples.
	MinSamples int
}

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

// ChangeCI splits a merged change's CI time into waiting for a runner and
// running. A change is a merged PR; its CI time is measured on the head that
// merged, across every attempt on that head, from the first job queued to the
// last job completed. Wall time is that whole span. Blocked waiting is the
// part of it during which at least one job was queued and none was running;
// running is the part during which at least one job was running. The two need
// not sum to the wall: between attempts, with nothing queued and nothing
// running, time is neither. Every figure comes from job timestamps; changes
// whose jobs lack a timestamp the adapter could not supply (a run timed at
// run level, for example) are not counted, so N can be below
// MergedPRs.Count. Skipped jobs are not required jobs: they never wait for a
// runner and are excluded.
type ChangeCI struct {
	// N is the number of merged changes the figures are based on.
	N                 int     `json:"n"`
	WallMinutesP50    float64 `json:"wall_minutes_p50"`
	WallMinutesP90    float64 `json:"wall_minutes_p90"`
	BlockedMinutesP50 float64 `json:"blocked_waiting_minutes_p50"`
	BlockedMinutesP90 float64 `json:"blocked_waiting_minutes_p90"`
	RunningMinutesP50 float64 `json:"running_minutes_p50"`
	RunningMinutesP90 float64 `json:"running_minutes_p90"`
	// WaitingShare is the median over changes of blocked waiting as a share
	// of that change's wall time.
	WaitingShare float64 `json:"waiting_share"`
}

// round makes the split's JSON stable: minutes to two decimals, the share to
// four.
func (c *ChangeCI) round() {
	for _, p := range []*float64{&c.WallMinutesP50, &c.WallMinutesP90, &c.BlockedMinutesP50, &c.BlockedMinutesP90, &c.RunningMinutesP50, &c.RunningMinutesP90} {
		*p = stats.Round(*p, decimals)
	}
	c.WaitingShare = stats.Round(c.WaitingShare, rateDecimals)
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
	// ChangeCI is the per merged change wait/run split of CI time; nil when
	// no PR source resolved the merged set, or when fewer changes than the
	// minimum sample carry the job timestamps the split needs.
	ChangeCI *ChangeCI `json:"change_ci,omitempty"`
	// ChangeSamples are the per merged change CI splits behind ChangeCI and
	// its samples. Not serialized: the report is a window summary, while the
	// panel records these so per-repository stage durations can be learned
	// over a rolling window (see internal/repostats).
	ChangeSamples []ChangeSample `json:"-"`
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
// and change CI sections. opts tune the report; none uses every default.
func Compute(ctx context.Context, runs []ci.Run, prs PRSource, opts ...Options) (Report, error) {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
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
		m, samples, err := mergedPRs(ctx, runs, hs, prs)
		if err != nil {
			return rep, err
		}
		rep.Merged = m
		rep.ChangeSamples = samples
		rep.ChangeCI = newChangeCI(samples, o.MinSamples)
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
	// panicked holds each worker's recovered panic, folded into firstErr
	// after Wait: a panicking worker must not kill the process.
	panicked := make([]error, len(nums))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, prWorkers)
	var firstErr error
	for i, n := range nums {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer panics.Recover(&panicked[i], fmt.Sprintf("pull request %d", n))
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
	return merged, panics.First(firstErr, panicked...)
}

func mergedPRs(ctx context.Context, runs []ci.Run, hs map[string]*head, prs PRSource) (MergedPRs, []ChangeSample, error) {
	prh := PRHeads(runs)
	nums := make([]int, 0, len(prh))
	for n := range prh {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	merged, err := MergedSet(ctx, nums, prs)
	if err != nil {
		return MergedPRs{}, nil, err
	}
	byHead := map[string][]ci.Run{}
	for _, r := range runs {
		byHead[r.HeadSHA] = append(byHead[r.HeadSHA], r)
	}
	var mins, heads []float64
	var samples []ChangeSample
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
		if sha, ok := mergedHead(runs, prh[n]); ok {
			if s, ok := changeSplit(byHead[sha]); ok {
				s.PR, s.HeadSHA = n, sha
				samples = append(samples, s)
			}
		}
	}
	return MergedPRs{Count: len(mins), HeadsPerPRMean: stats.Mean(heads), MinutesPerPR: stats.Mean(mins), MinutesPerPRP50: stats.Median(mins), MinutesPerPRP90: stats.Percentile(mins, 0.9)}, samples, nil
}

// ChangeSample is one merged change's measured CI time split, in minutes. PR
// and HeadSHA name the change; At is its CI end (the last job completion on
// the head that merged), which a rolling window is measured against.
type ChangeSample struct {
	PR                     int
	HeadSHA                string
	At                     time.Time
	Wall, Blocked, Running float64
}

// mergedHead picks the head of a merged PR that the merge used: the head
// whose latest queue creation is latest. A PR's last pushed head is the one
// that merges, and with a merge queue the group head is a late head too and
// is the head that merges; heads pushed earlier were superseded by a push or
// a rebase, so their CI is not part of the change's final CI time. A head's
// push signal is the latest of its run's creation time and its jobs' queue
// times, so job timestamps decide whenever they are later than the run's
// creation; a history whose runs carry no creation time falls back to job
// queue times alone. ok is false when the PR has no head with a run.
func mergedHead(runs []ci.Run, heads map[string]bool) (string, bool) {
	best, bestAt := "", time.Time{}
	for _, r := range runs {
		if !heads[r.HeadSHA] {
			continue
		}
		at := r.CreatedAt
		for _, j := range r.Jobs {
			if j.CreatedAt.After(at) {
				at = j.CreatedAt
			}
		}
		if at.IsZero() {
			continue
		}
		if best == "" || at.After(bestAt) {
			best, bestAt = r.HeadSHA, at
		}
	}
	return best, best != ""
}

// changeSplit measures one change's CI time from the job timestamps of every
// attempt on one head: the wall from the first job queued to the last job
// completed, the part of that wall during which at least one job was queued
// and none was running (blocked waiting), and the part during which at least
// one job was running. A job that never started counts as queued until the
// change's CI ended, the last completion the timestamps show. ok is false
// when the timestamps the split needs are missing: a job with no queue time
// (a run timed at run level), or no job that completed.
func changeSplit(runs []ci.Run) (s ChangeSample, ok bool) {
	var queued, running []span
	var first, last time.Time
	sawCompletion := false
	for _, r := range runs {
		for _, j := range r.Jobs {
			if j.Conclusion == ci.ConclusionSkipped {
				continue
			}
			if j.CreatedAt.IsZero() {
				return s, false
			}
			if first.IsZero() || j.CreatedAt.Before(first) {
				first = j.CreatedAt
			}
			if j.Ran() {
				running = append(running, span{j.StartedAt, j.CompletedAt})
				queued = append(queued, span{j.CreatedAt, j.StartedAt})
				if j.CompletedAt.After(last) {
					last = j.CompletedAt
					sawCompletion = true
				}
			} else {
				// Never started: queued until the change's CI ended, which
				// is resolved once last is known below.
				queued = append(queued, span{j.CreatedAt, time.Time{}})
			}
		}
	}
	if first.IsZero() || !sawCompletion || !last.After(first) {
		return s, false
	}
	for i := range queued {
		if queued[i].end.IsZero() {
			queued[i].end = last
		}
	}
	run := union(running, first, last)
	wait := union(queued, first, last)
	s.At = last
	s.Wall = last.Sub(first).Minutes()
	s.Running = minutes(run)
	s.Blocked = minutes(wait) - minutes(intersect(wait, run))
	if s.Blocked < 0 {
		s.Blocked = 0
	}
	return s, true
}

// newChangeCI aggregates the per change samples into the reported split; nil
// when fewer than minSamples changes carry the timestamps the split needs.
func newChangeCI(samples []ChangeSample, minSamples int) *ChangeCI {
	if minSamples <= 0 {
		minSamples = DefaultMinSamples
	}
	if len(samples) < minSamples {
		return nil
	}
	wall := make([]float64, len(samples))
	blocked := make([]float64, len(samples))
	running := make([]float64, len(samples))
	share := make([]float64, len(samples))
	for i, s := range samples {
		wall[i], blocked[i], running[i] = s.Wall, s.Blocked, s.Running
		share[i] = s.Blocked / s.Wall
	}
	return &ChangeCI{
		N:                 len(samples),
		WallMinutesP50:    stats.Percentile(wall, 0.5),
		WallMinutesP90:    stats.Percentile(wall, 0.9),
		BlockedMinutesP50: stats.Percentile(blocked, 0.5),
		BlockedMinutesP90: stats.Percentile(blocked, 0.9),
		RunningMinutesP50: stats.Percentile(running, 0.5),
		RunningMinutesP90: stats.Percentile(running, 0.9),
		WaitingShare:      stats.Median(share),
	}
}

// span is a half-open time span [start, end).
type span struct{ start, end time.Time }

// union merges overlapping spans, drops empty ones and clips the rest to
// [lo, hi], so a clock skew that starts a job before it was created cannot
// leak time outside the change's wall.
func union(in []span, lo, hi time.Time) []span {
	spans := make([]span, 0, len(in))
	for _, s := range in {
		if s.end.Before(s.start) {
			s.end = s.start
		}
		if s.start.Before(lo) {
			s.start = lo
		}
		if s.end.After(hi) {
			s.end = hi
		}
		if s.end.After(s.start) {
			spans = append(spans, s)
		}
	}
	slices.SortFunc(spans, func(a, b span) int { return a.start.Compare(b.start) })
	var out []span
	for _, s := range spans {
		if n := len(out); n > 0 && !s.start.After(out[n-1].end) {
			if s.end.After(out[n-1].end) {
				out[n-1].end = s.end
			}
			continue
		}
		out = append(out, s)
	}
	return out
}

// intersect returns the overlap of two merged, sorted span lists.
func intersect(a, b []span) []span {
	var out []span
	for i, j := 0, 0; i < len(a) && j < len(b); {
		lo, hi := a[i].start, a[i].end
		if b[j].start.After(lo) {
			lo = b[j].start
		}
		if b[j].end.Before(hi) {
			hi = b[j].end
		}
		if hi.After(lo) {
			out = append(out, span{lo, hi})
		}
		if a[i].end.Before(b[j].end) {
			i++
		} else {
			j++
		}
	}
	return out
}

func minutes(spans []span) float64 {
	var total time.Duration
	for _, s := range spans {
		total += s.end.Sub(s.start)
	}
	return total.Minutes()
}

func round(r *Report) {
	f := func(p *float64) { *p = stats.Round(*p, decimals) }
	for _, p := range []*float64{&r.RunsPerHead, &r.JobsPerHead, &r.MinutesPerHead, &r.MinutesPerHeadP50, &r.TotalMinutes, &r.WallMinutesP50, &r.WallMinutesP90,
		&r.QueueSeconds.P50, &r.QueueSeconds.P90, &r.QueueSeconds.Max,
		&r.Merged.HeadsPerPRMean, &r.Merged.MinutesPerPR, &r.Merged.MinutesPerPRP50, &r.Merged.MinutesPerPRP90} {
		f(p)
	}
	if r.ChangeCI != nil {
		r.ChangeCI.round()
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
