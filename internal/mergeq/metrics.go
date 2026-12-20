package mergeq

import (
	"fmt"
	"io"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

// Snapshot is a consistent read of the queue for metrics. Wait is the age of
// the oldest admitted PR that is not held.
type Snapshot struct {
	Stats       Stats
	InFlight    int
	Queued      int // admitted and not held, including PRs already in a batch
	Held        int
	BatchTarget int
	OldestWait  time.Duration

	// SinceLastTickSuccess is the time since the last tick that returned no
	// error (since the queue started when none has). It grows while every
	// tick fails, so a stuck queue is distinguishable from an idle one.
	SinceLastTickSuccess time.Duration

	// Review readiness (zero without a review gate). ReviewPending and
	// ReviewThrottled count admitted PRs kept out of batches for want of
	// reviews on their current head. ReviewOrder lists them closest to merge
	// first; ReviewNext is the subset worth a scarce review slot now (heads
	// about to be superseded are left out). ReviewHeadroomPct is review.Unknown
	// when the gate reports no reading.
	ReviewPending     int
	ReviewThrottled   int
	ReviewOldestWait  time.Duration
	ReviewMeanWait    time.Duration
	ReviewHeadroomPct float64
	ReviewOrder       []int
	ReviewNext        []int

	// Adapter retries, shared by all lanes that use the adapter (zero for a
	// forge that reports none).
	ForgeRetries forge.RetryStats
	HasRetries   bool
}

// Snapshot returns the current metrics.
func (q *Queue) Snapshot() Snapshot {
	q.mu.Lock()
	defer q.mu.Unlock()
	s := Snapshot{Stats: q.stats, InFlight: len(q.pipeline) + len(q.diag), Queued: q.queued, Held: q.held, BatchTarget: q.batchTarget()}
	s.SinceLastTickSuccess = q.health.sinceOK(q.cfg.Now())
	if !q.oldest.IsZero() {
		s.OldestWait = q.cfg.Now().Sub(q.oldest)
	}
	s.ReviewPending, s.ReviewThrottled = q.rv.pending, q.rv.throttled
	s.ReviewHeadroomPct = q.rv.headroom
	if q.cfg.Review == nil {
		s.ReviewHeadroomPct = 0
	}
	if !q.rv.oldest.IsZero() {
		s.ReviewOldestWait = q.cfg.Now().Sub(q.rv.oldest)
	}
	if n := q.stats.ReviewWaits; n > 0 {
		s.ReviewMeanWait = q.stats.ReviewWaitTotal / time.Duration(n)
	}
	s.ReviewOrder = append([]int(nil), q.rv.order...)
	s.ReviewNext = append([]int(nil), q.rv.next...)
	if r, ok := q.f.(forge.RetryReporter); ok {
		s.ForgeRetries, s.HasRetries = r.RetryStats(), true
	}
	return s
}

// family is one metric of the queue exposition.
type family struct {
	name string
	kind string
	help string
	val  func(Snapshot) float64
}

// families lists every metric in exposition order.
var families = []family{
	{"builds_total", "counter", "Temporary commits created (one CI build each).", func(s Snapshot) float64 { return float64(s.Stats.BatchesBuilt) }},
	{"landed_total", "counter", "PRs merged.", func(s Snapshot) float64 { return float64(s.Stats.Landed) }},
	{"ejected_total", "counter", "PRs removed from the queue.", func(s Snapshot) float64 { return float64(s.Stats.Ejected) }},
	{"bisects_total", "counter", "Red multi-member batches split.", func(s Snapshot) float64 { return float64(s.Stats.Bisects) }},
	{"red_batches_total", "counter", "Builds that finished red.", func(s Snapshot) float64 { return float64(s.Stats.RedBatches) }},
	{"green_batches_total", "counter", "Builds that finished green and landed.", func(s Snapshot) float64 { return float64(s.Stats.GreenBatches) }},
	{"invalidations_total", "counter", "Batches discarded because inputs changed.", func(s Snapshot) float64 { return float64(s.Stats.Invalidations) }},
	{"base_moved_total", "counter", "Times the base moved under a batch.", func(s Snapshot) float64 { return float64(s.Stats.BaseMovedCount) }},
	{"orphans_removed_total", "counter", "Temporary branches from an earlier run deleted at start.", func(s Snapshot) float64 { return float64(s.Stats.OrphansRemoved) }},
	{"in_flight", "gauge", "Batches building now.", func(s Snapshot) float64 { return float64(s.InFlight) }},
	{"queued", "gauge", "Admitted PRs not held.", func(s Snapshot) float64 { return float64(s.Queued) }},
	{"held", "gauge", "Admitted PRs on hold.", func(s Snapshot) float64 { return float64(s.Held) }},
	{"batch_target", "gauge", "Batch size the queue builds now.", func(s Snapshot) float64 { return float64(s.BatchTarget) }},
	{"review_waits_total", "counter", "PRs whose wait for reviews on the current head ended.", func(s Snapshot) float64 { return float64(s.Stats.ReviewWaits) }},
	{"review_wait_seconds_total", "counter", "Summed wait for reviews of those PRs (measured).", func(s Snapshot) float64 { return s.Stats.ReviewWaitTotal.Seconds() }},
	{"review_gate_errors_total", "counter", "Ticks where the review gate could not be read and the queue failed open.", func(s Snapshot) float64 { return float64(s.Stats.ReviewGateErrors) }},
	{"review_pending", "gauge", "Admitted PRs waiting for reviews on their current head.", func(s Snapshot) float64 { return float64(s.ReviewPending) }},
	{"review_throttled", "gauge", "Admitted PRs waiting for reviews that cannot be dispatched (reviewer headroom below the floor).", func(s Snapshot) float64 { return float64(s.ReviewThrottled) }},
	{"review_oldest_wait_seconds", "gauge", "Longest current wait for reviews (measured).", func(s Snapshot) float64 { return s.ReviewOldestWait.Seconds() }},
	{"oldest_wait_seconds", "gauge", "Age of the oldest waiting PR.", func(s Snapshot) float64 { return s.OldestWait.Seconds() }},
	{"tick_errors_total", "counter", tickErrorsHelp, func(s Snapshot) float64 { return float64(s.Stats.TickErrors) }},
	{"last_tick_success_seconds", "gauge", lastTickSuccessHelp, func(s Snapshot) float64 { return s.SinceLastTickSuccess.Seconds() }},
}

// labelled is one snapshot with the lane it came from; an empty lane means a
// queue that runs alone and needs no label.
type labelled struct {
	lane string
	snap Snapshot
}

// forgeFamilies are adapter-wide, so they are written once without a lane label.
var forgeFamilies = []family{
	{"forge_not_found_retries_total", "counter", "Retries after a 404 on a scratch pull request.", func(s Snapshot) float64 { return float64(s.ForgeRetries.NotFoundRetries) }},
	{"forge_not_found_exhausted_total", "counter", "404s still returned after the last retry (a tick error).", func(s Snapshot) float64 { return float64(s.ForgeRetries.NotFoundExhausted) }},
	{"forge_unnumbered_pulls_total", "counter", "Pull request creations answered without a number and recovered by lookup.", func(s Snapshot) float64 { return float64(s.ForgeRetries.Unnumbered) }},
	{"forge_reused_pulls_total", "counter", "Scratch pull requests found already open and merged instead of recreated.", func(s Snapshot) float64 { return float64(s.ForgeRetries.Reused) }},
}

// writeFamilies states each metric family once and writes one sample per
// snapshot, so several queues can share one endpoint.
func writeFamilies(w io.Writer, snaps []labelled) {
	for _, s := range snaps {
		if !s.snap.HasRetries {
			continue
		}
		for _, f := range forgeFamilies {
			fmt.Fprintf(w, "# HELP buzzsaw_queue_%s %s\n# TYPE buzzsaw_queue_%s %s\nbuzzsaw_queue_%s %g\n", f.name, f.help, f.name, f.kind, f.name, f.val(s.snap))
		}
		break
	}
	for _, f := range families {
		fmt.Fprintf(w, "# HELP buzzsaw_queue_%s %s\n# TYPE buzzsaw_queue_%s %s\n", f.name, f.help, f.name, f.kind)
		for _, s := range snaps {
			lbl := ""
			if s.lane != "" {
				lbl = fmt.Sprintf(`{lane=%q}`, s.lane)
			}
			fmt.Fprintf(w, "buzzsaw_queue_%s%s %g\n", f.name, lbl, f.val(s.snap))
		}
	}
}

// WritePrometheus writes the snapshot in the Prometheus text format. lane, when
// set, becomes a label so several queues can share one endpoint.
func (s Snapshot) WritePrometheus(w io.Writer, lane string) {
	writeFamilies(w, []labelled{{lane: lane, snap: s}})
}

// WritePrometheus writes every lane's snapshot in the Prometheus text format,
// each metric family documented once and one sample per lane, in lane order
// (a lexicographic sort would put lane-10 before lane-2).
func (p *Partitioned) WritePrometheus(w io.Writer) {
	snaps := make([]labelled, len(p.lanes))
	for i, l := range p.lanes {
		snaps[i] = labelled{lane: l.Name, snap: p.queues[i].Snapshot()}
	}
	writeFamilies(w, snaps)
}
