package capacity

import (
	"cmp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

const (
	percentileMedian = 0.5
	percentileP90    = 0.9
	secondsPerMinute = 60.0
	unlabelledPool   = "(unlabelled)"
	roundDecimals    = 1
)

// QueueDefinedAs documents the queue wait source.
const QueueDefinedAs = "queue wait = job started_at minus job created_at (GitHub REST jobs API, measured); " +
	"jobs still queued count their wait so far (now minus created_at), so a starved queue is not hidden by jobs that never started"

// Dist is a p50/p90 pair in seconds with its sample count.
type Dist struct {
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	N   int     `json:"n"`
}

// CheckStat is the queue wait of one check (job name).
type CheckStat struct {
	Name    string  `json:"name"`
	P50     float64 `json:"p50_seconds"`
	P90     float64 `json:"p90_seconds"`
	N       int     `json:"n"`
	Queued  int     `json:"queued"`
	Running int     `json:"running"`
}

// PoolStat is one runner pool, named by the runs-on labels of its jobs.
type PoolStat struct {
	Pool    string  `json:"pool"`
	Queued  int     `json:"queued"`
	Running int     `json:"running"`
	P50     float64 `json:"p50_seconds"`
	P90     float64 `json:"p90_seconds"`
	N       int     `json:"n"`
}

// Observation is one reading of the runner queue. Distributions are nil when
// there were no samples: unknown is never reported as 0.
type Observation struct {
	At    time.Time `json:"at"`
	Since time.Time `json:"since"`
	// Overall is every job in the window plus the wait so far of queued jobs.
	Overall *Dist `json:"overall,omitempty"`
	// PerHead is the worst job wait per head commit.
	PerHead *Dist `json:"per_head,omitempty"`
	// Recent is the trigger distribution: starts within the recent window plus queued jobs.
	Recent  *Dist       `json:"recent,omitempty"`
	Checks  []CheckStat `json:"checks"`
	Pools   []PoolStat  `json:"pools"`
	PRs     []int       `json:"affected_prs"`
	Queued  int         `json:"queued_checks"`
	Running int         `json:"running_checks"`
	// PendingKnown is false when the live queue could not be read.
	PendingKnown bool `json:"pending_known"`
	QueuedRuns   int  `json:"queued_runs"`
	Truncated    bool `json:"truncated"`
	// OldestQueuedSeconds is the longest wait among queued jobs, nil when none are queued.
	OldestQueuedSeconds *float64 `json:"oldest_queued_seconds,omitempty"`
}

type sample struct {
	check, pool, head string
	wait              float64
	at                time.Time
	pending           bool
	running           bool
}

// Observe builds an observation from completed runs in the window and the
// pending runs read at now. info is nil when the live queue was not read.
func Observe(completed, pending []ci.Run, info *ci.PendingInfo, since, now time.Time, cfg Config) Observation {
	o := Observation{At: now, Since: since, Checks: []CheckStat{}, Pools: []PoolStat{}, PRs: []int{}, PendingKnown: info != nil}
	if info != nil {
		o.QueuedRuns, o.Truncated = info.QueuedRuns, info.Truncated
	}
	var all []sample
	for _, r := range completed {
		for _, j := range r.Jobs {
			if w, ok := j.QueueSeconds(); ok {
				all = append(all, sample{check: j.Name, head: r.HeadSHA, wait: w, at: j.StartedAt})
			}
		}
	}
	prs := map[int]bool{}
	var oldest *float64
	for _, r := range pending {
		for _, j := range r.Jobs {
			pool := poolName(j.Labels)
			switch {
			case j.Status == ci.StatusQueued && !j.CreatedAt.IsZero() && j.StartedAt.IsZero():
				w := max(0, now.Sub(j.CreatedAt).Seconds())
				all = append(all, sample{check: j.Name, pool: pool, head: r.HeadSHA, wait: w, at: now, pending: true})
				o.Queued++
				if oldest == nil || w > *oldest {
					oldest = &w
				}
				for _, p := range r.PRs {
					prs[p.Number] = true
				}
			case j.Status == ci.StatusInProgress:
				o.Running++
				all = append(all, startedSample(r, j, pool, true)...)
			default:
				all = append(all, startedSample(r, j, pool, false)...)
			}
		}
	}
	o.OldestQueuedSeconds = oldest
	for n := range prs {
		o.PRs = append(o.PRs, n)
	}
	sort.Ints(o.PRs)
	o.Overall = distOf(all, func(sample) bool { return true })
	o.Recent = distOf(all, func(s sample) bool { return !s.at.Before(now.Add(-cfg.RecentWindow)) })
	o.PerHead = perHead(all)
	o.Checks = checkStats(all)
	o.Pools = poolStats(all, now.Add(-cfg.RecentWindow))
	return o
}

func startedSample(r ci.Run, j ci.Job, pool string, running bool) []sample {
	if w, ok := j.QueueSeconds(); ok {
		return []sample{{check: j.Name, pool: pool, head: r.HeadSHA, wait: w, at: j.StartedAt, running: running}}
	}
	return nil
}

func poolName(labels []string) string {
	if len(labels) == 0 {
		return unlabelledPool
	}
	l := append([]string(nil), labels...)
	sort.Strings(l)
	return strings.Join(l, ",")
}

func distOf(all []sample, keep func(sample) bool) *Dist {
	var xs []float64
	for _, s := range all {
		if keep(s) {
			xs = append(xs, s.wait)
		}
	}
	return distFrom(xs)
}

func distFrom(xs []float64) *Dist {
	if len(xs) == 0 {
		return nil
	}
	return &Dist{P50: stats.Round(stats.Percentile(xs, percentileMedian), roundDecimals), P90: stats.Round(stats.Percentile(xs, percentileP90), roundDecimals), N: len(xs)}
}

func perHead(all []sample) *Dist {
	worst := map[string]float64{}
	for _, s := range all {
		if s.head != "" && s.wait >= worst[s.head] {
			worst[s.head] = s.wait
		}
	}
	var xs []float64
	for _, w := range worst {
		xs = append(xs, w)
	}
	return distFrom(xs)
}

func checkStats(all []sample) []CheckStat {
	by := map[string][]float64{}
	cs := map[string]*CheckStat{}
	for _, s := range all {
		by[s.check] = append(by[s.check], s.wait)
		c := cs[s.check]
		if c == nil {
			c = &CheckStat{Name: s.check}
			cs[s.check] = c
		}
		if s.pending {
			c.Queued++
		}
		if s.running {
			c.Running++
		}
	}
	out := make([]CheckStat, 0, len(cs))
	for name, c := range cs {
		d := distFrom(by[name])
		c.P50, c.P90, c.N = d.P50, d.P90, d.N
		out = append(out, *c)
	}
	slices.SortFunc(out, func(a, b CheckStat) int { return cmp.Or(cmp.Compare(b.P90, a.P90), cmp.Compare(a.Name, b.Name)) })
	return out
}

func poolStats(all []sample, recentFrom time.Time) []PoolStat {
	by := map[string][]float64{}
	ps := map[string]*PoolStat{}
	for _, s := range all {
		if s.pool == "" {
			continue
		}
		p := ps[s.pool]
		if p == nil {
			p = &PoolStat{Pool: s.pool}
			ps[s.pool] = p
		}
		if s.pending {
			p.Queued++
		}
		if s.running {
			p.Running++
		}
		if !s.at.Before(recentFrom) {
			by[s.pool] = append(by[s.pool], s.wait)
		}
	}
	out := make([]PoolStat, 0, len(ps))
	for name, p := range ps {
		if d := distFrom(by[name]); d != nil {
			p.P50, p.P90, p.N = d.P50, d.P90, d.N
		}
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		return cmp.Or(cmp.Compare(out[j].Queued, out[i].Queued), cmp.Compare(out[i].Pool, out[j].Pool)) < 0
	})
	return out
}

// Minutes converts seconds to minutes, rounded for display.
func Minutes(seconds float64) float64 { return stats.Round(seconds/secondsPerMinute, roundDecimals) }
