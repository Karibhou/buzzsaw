// Package heads attributes the extra heads a merged PR needed to a cause
// (stale base, new commits, push battery, merge group) and the extra runs on
// one head to reruns or duplicate events. It also simulates a batching window
// and compares a native merge queue with a buzzsaw queue at the observed
// merge rate. Attribution is measured from history; the simulation and the
// comparison are estimates and are labeled so.
package heads

import (
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

// Causes of extra heads (one per head after the first) and extra runs (on a
// head that already ran).
const (
	CauseStaleBase      = "stale_base"
	CauseNewCommits     = "new_commits"
	CausePushBattery    = "push_battery"
	CauseMergeGroup     = "merge_group"
	CauseEventDuplicate = "event_duplicate"
	CauseRerun          = "rerun"
)

// Queue verdicts.
const (
	VerdictNoQueue  = "no_queue_needed"
	VerdictNative   = "native_queue_suffices"
	VerdictBuzzsaw  = "buzzsaw_queue"
	LabelMeasured   = "measured"
	LabelEstimate   = "estimate"
	minutesPerDay   = 24 * 60
	decimals        = 2
	shareDecimals   = 4
	minWindowMinute = 60
	// DefaultBatteryWindow is the gap under which a new head is a push battery.
	DefaultBatteryWindow = 15 * time.Minute
	// DefaultBatchWindow is how often the full suite runs per PR in the simulation.
	DefaultBatchWindow = 3 * time.Hour
	// BatteryWindowEnv and BatchWindowEnv override the defaults, in minutes.
	BatteryWindowEnv = "BUZZSAW_PUSH_BATTERY_MINUTES"
	BatchWindowEnv   = "BUZZSAW_BATCH_WINDOW_MINUTES"
	// queueGainShare is the share of today's minutes per PR a queue must save
	// before it is worth adopting; below it the verdict is no queue.
	queueGainShare = 0.05
	// headsRunPerWindow is how many heads still run in a batching window that
	// holds more than one: the first at once, the last at the window close.
	headsRunPerWindow = 2
)

var mergeMessagePrefixes = []string{"Merge branch ", "Merge remote-tracking branch ", "Merge pull request ", "Merge main into", "Merge master into"}

// Options tune attribution and the simulation.
type Options struct {
	BatteryWindow time.Duration
	BatchWindow   time.Duration
	// MinutesPerHead and WallMinutes come from measure: runner minutes per head
	// and the p50 CI wall time per head.
	MinutesPerHead float64
	WallMinutes    float64
	// Since and Until bound the history; zero means derive from the runs.
	Since, Until time.Time
}

// WindowFromEnv reads a minute count from env, falling back to def.
func WindowFromEnv(key string, def time.Duration) time.Duration {
	if n, err := strconv.Atoi(os.Getenv(key)); err == nil && n > 0 {
		return time.Duration(n) * time.Minute
	}
	return def
}

func (o Options) withDefaults() Options {
	if o.BatteryWindow <= 0 {
		o.BatteryWindow = WindowFromEnv(BatteryWindowEnv, DefaultBatteryWindow)
	}
	if o.BatchWindow <= 0 {
		o.BatchWindow = WindowFromEnv(BatchWindowEnv, DefaultBatchWindow)
	}
	return o
}

// Cause is one slice of the extra heads or extra runs.
type Cause struct {
	Cause string `json:"cause"`
	// Heads counts extra heads attributed here; zero for run-level causes.
	Heads int `json:"heads"`
	// Runs counts extra runs attributed here; zero for head-level causes.
	Runs    int     `json:"runs"`
	Minutes float64 `json:"minutes"`
	// Share is this cause's share of all attributed extra minutes.
	Share float64 `json:"share_of_extra_minutes"`
}

// Batching is the batching window simulation.
type Batching struct {
	Label         string  `json:"label"`
	WindowMinutes float64 `json:"window_minutes"`
	HeadsSkipped  int     `json:"heads_skipped"`
	MinutesSaved  float64 `json:"minutes_saved"`
	// MinutesSavedPerPR and LatencyAddedPerPR are means over merged PRs.
	MinutesSavedPerPR float64 `json:"minutes_saved_per_pr"`
	LatencyAddedPerPR float64 `json:"latency_added_minutes_per_pr"`
	// LatencyAddedP90 is the p90 of added latency over deferred heads.
	LatencyAddedP90 float64 `json:"latency_added_minutes_p90"`
}

// QueueComparison estimates minutes per merged PR today, with a native merge
// queue (one authoritative run per PR) and with a buzzsaw queue (batching
// across PRs plus the batching window above).
type QueueComparison struct {
	Label             string  `json:"label"`
	MergesPerDay      float64 `json:"merges_per_day"`
	LandingsPerCIWall float64 `json:"landings_per_ci_wall"`
	StaleBaseShare    float64 `json:"stale_base_share_of_extra_minutes"`
	TodayMinutesPerPR float64 `json:"today_minutes_per_pr"`
	NativeQueuePerPR  float64 `json:"native_queue_minutes_per_pr"`
	BuzzsawQueuePerPR float64 `json:"buzzsaw_queue_minutes_per_pr"`
	Verdict           string  `json:"verdict"`
	Reason            string  `json:"reason"`
}

// Report is the heads attribution output.
type Report struct {
	Label      string          `json:"label"`
	MergedPRs  int             `json:"merged_prs"`
	Heads      int             `json:"heads"`
	ExtraHeads int             `json:"extra_heads"`
	ExtraRuns  int             `json:"extra_runs"`
	HeadsPerPR float64         `json:"heads_per_pr"`
	Causes     []Cause         `json:"causes"`
	Batching   Batching        `json:"batching"`
	Queue      QueueComparison `json:"queue"`
}

// ByCause returns the cause row, or a zero row.
func (r Report) ByCause(c string) Cause {
	for _, x := range r.Causes {
		if x.Cause == c {
			return x
		}
	}
	return Cause{Cause: c}
}

type headInfo struct {
	sha     string
	created time.Time
	minutes float64
	message string
	merge   bool
	cause   string
	// byWorkflow counts attempt-1 runs per workflow for duplicate-event detection.
	byWorkflow map[string]int
	dupRuns    int
	dupMinutes float64
	reruns     int
	rerunMins  float64
}

// base is the head's minutes without its reruns and duplicate-event runs,
// which are attributed on their own.
func (h *headInfo) base() float64 { return h.minutes - h.dupMinutes - h.rerunMins }

func runMinutes(r ci.Run) float64 {
	m := 0.0
	for _, j := range r.Jobs {
		m += j.Minutes()
	}
	return m
}

// prHeads groups the merged PRs' runs into ordered heads.
func prHeads(runs []ci.Run, merged map[int]bool) map[int][]*headInfo {
	byPR := map[int]map[string]*headInfo{}
	for _, r := range runs {
		for _, p := range r.PRs {
			if !merged[p.Number] {
				continue
			}
			hs := byPR[p.Number]
			if hs == nil {
				hs = map[string]*headInfo{}
				byPR[p.Number] = hs
			}
			h := hs[r.HeadSHA]
			if h == nil {
				h = &headInfo{sha: r.HeadSHA, created: r.CreatedAt, byWorkflow: map[string]int{}}
				hs[r.HeadSHA] = h
			}
			if r.CreatedAt.Before(h.created) {
				h.created = r.CreatedAt
			}
			m := runMinutes(r)
			h.minutes += m
			if h.message == "" {
				h.message = r.HeadMessage
			}
			if r.Event == ci.EventMergeGroup {
				h.merge = true
			}
			if r.Attempt > 1 {
				h.reruns++
				h.rerunMins += m
				continue
			}
			h.byWorkflow[r.Workflow]++
			if h.byWorkflow[r.Workflow] > 1 {
				h.dupRuns++
				h.dupMinutes += m
			}
		}
	}
	out := make(map[int][]*headInfo, len(byPR))
	for n, hs := range byPR {
		list := make([]*headInfo, 0, len(hs))
		for _, h := range hs {
			list = append(list, h)
		}
		sort.Slice(list, func(i, j int) bool {
			if !list[i].created.Equal(list[j].created) {
				return list[i].created.Before(list[j].created)
			}
			return list[i].sha < list[j].sha
		})
		out[n] = list
	}
	return out
}

func isMergeMessage(msg string) bool {
	for _, p := range mergeMessagePrefixes {
		if strings.HasPrefix(msg, p) {
			return true
		}
	}
	return false
}

// classify names the cause of head h given the head before it.
func classify(prev, h *headInfo, battery time.Duration) string {
	switch {
	case h.merge:
		return CauseMergeGroup
	case h.message != "" && (isMergeMessage(h.message) || h.message == prev.message):
		return CauseStaleBase
	case h.created.Sub(prev.created) < battery:
		return CausePushBattery
	default:
		return CauseNewCommits
	}
}

// Attribute decomposes heads per merged PR by cause and runs the simulation.
func Attribute(runs []ci.Run, merged map[int]bool, opts Options) Report {
	opts = opts.withDefaults()
	rep := Report{Label: LabelMeasured, Causes: []Cause{}}
	byPR := prHeads(runs, merged)
	if len(byPR) == 0 {
		return rep
	}
	causes := map[string]*Cause{}
	add := func(name string, heads, runs int, mins float64) {
		c := causes[name]
		if c == nil {
			c = &Cause{Cause: name}
			causes[name] = c
		}
		c.Heads += heads
		c.Runs += runs
		c.Minutes += mins
	}
	nums := make([]int, 0, len(byPR))
	for n := range byPR {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	var heads int
	var total float64
	for _, n := range nums {
		list := byPR[n]
		heads += len(list)
		for i, h := range list {
			total += h.minutes
			if i > 0 {
				h.cause = classify(list[i-1], h, opts.BatteryWindow)
				add(h.cause, 1, 0, h.base())
			}
			if h.dupRuns > 0 {
				add(CauseEventDuplicate, 0, h.dupRuns, h.dupMinutes)
			}
			if h.reruns > 0 {
				add(CauseRerun, 0, h.reruns, h.rerunMins)
			}
		}
	}
	rep.MergedPRs, rep.Heads = len(nums), heads
	rep.ExtraHeads = heads - len(nums)
	rep.HeadsPerPR = stats.Round(float64(heads)/float64(len(nums)), decimals)
	var extraMinutes float64
	for _, c := range causes {
		extraMinutes += c.Minutes
		rep.ExtraRuns += c.Runs
	}
	for _, c := range causes {
		if extraMinutes > 0 {
			c.Share = stats.Round(c.Minutes/extraMinutes, shareDecimals)
		}
		c.Minutes = stats.Round(c.Minutes, decimals)
		rep.Causes = append(rep.Causes, *c)
	}
	sort.Slice(rep.Causes, func(i, j int) bool {
		if rep.Causes[i].Minutes != rep.Causes[j].Minutes {
			return rep.Causes[i].Minutes > rep.Causes[j].Minutes
		}
		return rep.Causes[i].Cause < rep.Causes[j].Cause
	})
	var liveSaved float64
	rep.Batching, liveSaved = simulateBatching(byPR, nums, opts.BatchWindow)
	rep.Queue = compareQueues(rep, total, liveSaved, runs, opts)
	return rep
}

// simulateBatching runs the full suite at most once per window per PR: the
// first head in a window runs at once, later heads wait for the window to
// close and only the last of them runs. liveSaved is the part of the saving
// from heads a merge queue would not already remove (not stale base).
func simulateBatching(byPR map[int][]*headInfo, nums []int, window time.Duration) (Batching, float64) {
	b := Batching{Label: LabelEstimate, WindowMinutes: window.Minutes()}
	var latencies []float64
	var liveSaved float64
	for _, n := range nums {
		list := byPR[n]
		for i := 0; i < len(list); {
			start := list[i].created
			end := start.Add(window)
			j := i + 1
			for j < len(list) && list[j].created.Before(end) {
				j++
			}
			group := list[i:j]
			if len(group) > 1 {
				for _, h := range group[1 : len(group)-1] {
					b.HeadsSkipped++
					b.MinutesSaved += h.minutes
					if h.cause != CauseStaleBase {
						liveSaved += h.minutes
					}
				}
				latencies = append(latencies, end.Sub(group[len(group)-1].created).Minutes())
			}
			i = j
		}
	}
	prs := float64(len(nums))
	b.MinutesSavedPerPR = stats.Round(b.MinutesSaved/prs, decimals)
	b.MinutesSaved = stats.Round(b.MinutesSaved, decimals)
	var total float64
	for _, l := range latencies {
		total += l
	}
	b.LatencyAddedPerPR = stats.Round(total/prs, decimals)
	b.LatencyAddedP90 = stats.Round(stats.Percentile(latencies, 0.9), decimals)
	return b, liveSaved
}

// span is the history window in minutes, derived from the runs when the
// options give none, and never under one hour.
func span(runs []ci.Run, opts Options) float64 {
	if !opts.Since.IsZero() && opts.Until.After(opts.Since) {
		return max(opts.Until.Sub(opts.Since).Minutes(), minWindowMinute)
	}
	var first, last time.Time
	for _, r := range runs {
		for _, j := range r.Jobs {
			if !j.Ran() {
				continue
			}
			if first.IsZero() || j.StartedAt.Before(first) {
				first = j.StartedAt
			}
			if j.CompletedAt.After(last) {
				last = j.CompletedAt
			}
		}
	}
	return max(last.Sub(first).Minutes(), minWindowMinute)
}

// compareQueues estimates minutes per merged PR under each queue; today is
// the measured runner minutes over all merged PRs' heads and liveSaved the
// batching saving on heads the queue does not already remove.
func compareQueues(rep Report, today, liveSaved float64, runs []ci.Run, opts Options) QueueComparison {
	q := QueueComparison{Label: LabelEstimate}
	prs := float64(rep.MergedPRs)
	q.MergesPerDay = prs / span(runs, opts) * minutesPerDay
	q.LandingsPerCIWall = q.MergesPerDay * opts.WallMinutes / minutesPerDay
	stale := rep.ByCause(CauseStaleBase)
	q.StaleBaseShare = stale.Share
	q.TodayMinutesPerPR = today / prs
	// The batching window on pushes works with either queue or with none, so
	// both queue estimates get its credit and the verdict compares the queues
	// against today with the same batching applied: a queue then wins only by
	// what the queue itself removes or shares.
	batched := today - liveSaved
	// Native queue: stale-base heads disappear, one authoritative run per PR is added.
	native := batched - stale.Minutes + opts.MinutesPerHead*prs
	q.NativeQueuePerPR = native / prs
	// Buzzsaw queue: as native, but the authoritative run is shared by the PRs
	// landing within one CI wall.
	batch := max(1, q.LandingsPerCIWall)
	buzzsaw := batched - stale.Minutes + opts.MinutesPerHead*prs/batch
	q.BuzzsawQueuePerPR = buzzsaw / prs
	q.Verdict, q.Reason = verdict(q, batched/prs)
	q.MergesPerDay, q.LandingsPerCIWall = round(q.MergesPerDay), round(q.LandingsPerCIWall)
	q.TodayMinutesPerPR, q.NativeQueuePerPR, q.BuzzsawQueuePerPR = round(q.TodayMinutesPerPR), round(q.NativeQueuePerPR), round(q.BuzzsawQueuePerPR)
	return q
}

func round(v float64) float64 { return stats.Round(v, decimals) }

// verdict picks the queue from the per-PR minutes with batching applied to
// today as well, so the batching window alone never selects a queue.
func verdict(q QueueComparison, batchedPerPR float64) (string, string) {
	gain := batchedPerPR * queueGainShare
	switch {
	case q.LandingsPerCIWall > 1 && q.BuzzsawQueuePerPR < batchedPerPR-gain && q.BuzzsawQueuePerPR < q.NativeQueuePerPR-gain:
		return VerdictBuzzsaw, "More than one PR lands within one CI wall, so sharing the authoritative run across those PRs beats one queue run per PR."
	case q.NativeQueuePerPR < batchedPerPR-gain:
		return VerdictNative, "Stale-base heads cost more than one authoritative run per PR, and too few PRs land within one CI wall for sharing that run to pay, so a native merge queue captures the saving without a buzzsaw queue."
	default:
		return VerdictNoQueue, "Extra heads come from new commits, pushes in quick succession or reruns rather than a moving base; a queue would add one run per PR and save little. Batch pushes first."
	}
}
