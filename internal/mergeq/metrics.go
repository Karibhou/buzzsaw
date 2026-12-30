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

	// ForgeRate is the adapter's request budget, also shared by every lane
	// (zero for a forge that reports none). HasRate is false until a
	// response has carried the budget headers, so the series stays omitted
	// rather than reading zero.
	ForgeRate forge.RateBudget
	HasRate   bool

	// Event log writes that failed in the recorder decorating the forge (zero
	// for an undecorated forge). The queue keeps mutating while the log fails,
	// so a non-zero count means the run's audit trail has a hole in it and
	// queue report under-reports the run.
	EventLogErrors uint64

	// Events and bytes successfully written to that event log (measured, zero
	// for an undecorated forge), so the audit trail's growth rate is visible
	// from a scrape and an operator can size the volume it lives on.
	EventLogWrites uint64
	EventLogBytes  uint64
}

func (s *Snapshot) setSinceLastTickSuccess(d time.Duration) { s.SinceLastTickSuccess = d }

// Snapshot returns the current metrics. It never waits for a running tick: a
// tick holds the queue's lock for its whole run, and a forge call that hangs
// or a rate wait can hold it for many minutes, so a scrape that queued behind
// the tick would time out and hide the very stall the tick health gauge
// reports. While the lock is held it serves the snapshot stored by the last
// finished tick, with that gauge recomputed without the lock.
func (q *Queue) Snapshot() Snapshot {
	return snapshotNoWait[Snapshot](&q.mu, &q.last, &q.health, q.cfg.Now, q.snapshotLocked)
}

// snapshotLocked is Snapshot for a caller that holds the queue's lock.
func (q *Queue) snapshotLocked() Snapshot {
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
	if r, ok := q.f.(forge.RateReporter); ok {
		s.ForgeRate, s.HasRate = r.RateBudget()
	}
	if er, ok := q.f.(forge.EventErrorReporter); ok {
		s.EventLogErrors = er.EventLogErrors()
	}
	if es, ok := q.f.(forge.EventStatsReporter); ok {
		s.EventLogWrites, s.EventLogBytes = es.EventLogWrites(), es.EventLogBytes()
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
	{"builds_total", "counter", "Temporary commits whose CI dispatch started a build (one CI build each); dispatch failures are counted by trigger_errors_total instead.", func(s Snapshot) float64 { return float64(s.Stats.BatchesBuilt) }},
	{"landed_total", "counter", "PRs merged.", func(s Snapshot) float64 { return float64(s.Stats.Landed) }},
	{"ejected_total", "counter", "PRs removed from the queue.", func(s Snapshot) float64 { return float64(s.Stats.Ejected) }},
	{"bisects_total", "counter", "Red multi-member batches split.", func(s Snapshot) float64 { return float64(s.Stats.Bisects) }},
	{"red_batches_total", "counter", "Builds that finished red.", func(s Snapshot) float64 { return float64(s.Stats.RedBatches) }},
	{"green_batches_total", "counter", "Builds that finished green and landed.", func(s Snapshot) float64 { return float64(s.Stats.GreenBatches) }},
	{"invalidations_total", "counter", "Batches discarded because inputs changed.", func(s Snapshot) float64 { return float64(s.Stats.Invalidations) }},
	{"base_moved_total", "counter", "Times the base moved under a batch.", func(s Snapshot) float64 { return float64(s.Stats.BaseMovedCount) }},
	{"orphans_removed_total", "counter", "Temporary branches from an earlier run deleted at start.", func(s Snapshot) float64 { return float64(s.Stats.OrphansRemoved) }},
	{"trigger_errors_total", "counter", "CI dispatches that failed (workflow dispatch, EventListener or webhook); the temp branch is deleted and the batch rebuilt on a later tick, so builds_total does not count it.", func(s Snapshot) float64 { return float64(s.Stats.TriggerErrors) }},
	{"cleanup_errors_total", "counter", "Temp branch deletes that failed while rolling back a build start; the ref stays until the next restart.", func(s Snapshot) float64 { return float64(s.Stats.CleanupErrors) }},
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
	{"tick_panics_total", "counter", tickPanicsHelp, func(s Snapshot) float64 { return float64(s.Stats.TickPanics) }},
	{"events_total", "counter", "Events written to the event log (measured).", func(s Snapshot) float64 { return float64(s.EventLogWrites) }},
	{"event_log_bytes_total", "counter", "Bytes written to the event log (measured), so its growth rate is visible from a scrape.", func(s Snapshot) float64 { return float64(s.EventLogBytes) }},
	{"event_log_errors_total", "counter", "Event log writes that failed; the audit trail stopped, so queue report under-reports the run.", func(s Snapshot) float64 { return float64(s.EventLogErrors) }},
	{"land_comment_errors_total", "counter", "Merge notice comments on landed PRs that failed to post; the merge stands but the PR carries no trace of it.", func(s Snapshot) float64 { return float64(s.Stats.LandCommentErrors) }},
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
	{"forge_not_found_retries_total", "counter", "Retries after a refused host answer: a 404 on a scratch pull request (Forgejo, Gitea) or a refused merge (GitLab).", func(s Snapshot) float64 { return float64(s.ForgeRetries.NotFoundRetries) }},
	{"forge_not_found_exhausted_total", "counter", "Refusal retry budgets spent: a 404 still returned after the last retry, a tick error (Forgejo, Gitea), or a mergeability poll budget spent (GitLab).", func(s Snapshot) float64 { return float64(s.ForgeRetries.NotFoundExhausted) }},
	{"forge_unnumbered_pulls_total", "counter", "Pull request creations answered without a number and recovered by lookup.", func(s Snapshot) float64 { return float64(s.ForgeRetries.Unnumbered) }},
	{"forge_reused_pulls_total", "counter", "Scratch pull requests found already open and merged instead of recreated.", func(s Snapshot) float64 { return float64(s.ForgeRetries.Reused) }},
	{"forge_cleanup_errors_total", "counter", "Temp ref deletes that failed while rolling back a failed batch build inside the adapter; the ref stays on the host until it is deleted by hand.", func(s Snapshot) float64 { return float64(s.ForgeRetries.CleanupErrors) }},
}

// rateFamilies are the adapter's request budget, adapter-wide like the retry
// counters and likewise written once without a lane label. They are omitted
// until a response has carried the budget headers, so an absent series means
// "never observed", not "budget spent".
var rateFamilies = []family{
	{"forge_rate_remaining", "gauge", "Requests left in the forge token budget (measured from response headers).", func(s Snapshot) float64 { return float64(s.ForgeRate.Remaining) }},
	{"forge_rate_reset_seconds", "gauge", "Seconds until the forge token budget resets (measured at exposition).", func(s Snapshot) float64 { return max(time.Until(s.ForgeRate.Reset).Seconds(), 0) }},
}

// writeOnce states each adapter-wide family once and writes one sample from
// the first snapshot that carries the reading, so those series need no lane
// label: every lane shares one adapter.
func writeOnce(w io.Writer, snaps []labelled, has func(Snapshot) bool, fams []family) {
	for _, s := range snaps {
		if !has(s.snap) {
			continue
		}
		for _, f := range fams {
			fmt.Fprintf(w, "# HELP buzzsaw_queue_%s %s\n# TYPE buzzsaw_queue_%s %s\nbuzzsaw_queue_%s %g\n", f.name, f.help, f.name, f.kind, f.name, f.val(s.snap))
		}
		return
	}
}

// writeFamilies states each metric family once and writes one sample per
// snapshot, so several queues can share one endpoint.
func writeFamilies(w io.Writer, snaps []labelled) {
	writeOnce(w, snaps, func(s Snapshot) bool { return s.HasRetries }, forgeFamilies)
	writeOnce(w, snaps, func(s Snapshot) bool { return s.HasRate }, rateFamilies)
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

// NamedSnapshot is one queue's snapshot with the name of the queue it came
// from; the name becomes the lane label, so independent queues can share one
// endpoint the way a partitioned queue's lanes do.
type NamedSnapshot struct {
	Name string
	Snap Snapshot
}

// WriteSnapshots writes the snapshots in the Prometheus text format, each
// metric family documented once and one sample per snapshot, in the order
// given. It is the multi-queue form of Snapshot.WritePrometheus: concatenating
// per-queue expositions instead would repeat every HELP and TYPE line, which
// the Prometheus text parser rejects.
func WriteSnapshots(w io.Writer, snaps ...NamedSnapshot) {
	ls := make([]labelled, len(snaps))
	for i, s := range snaps {
		ls[i] = labelled{lane: s.Name, snap: s.Snap}
	}
	writeFamilies(w, ls)
}

// WritePrometheus writes every lane's snapshot in the Prometheus text format,
// each metric family documented once and one sample per lane, in lane order
// (a lexicographic sort would put lane-10 before lane-2).
func (p *Partitioned) WritePrometheus(w io.Writer) {
	snaps := make([]NamedSnapshot, len(p.lanes))
	for i, l := range p.lanes {
		snaps[i] = NamedSnapshot{Name: l.Name, Snap: p.queues[i].Snapshot()}
	}
	WriteSnapshots(w, snaps...)
}

// TickHealth returns the age of the last successful tick, or the age of the
// queue and false before its first success, without waiting for a tick.
func (q *Queue) TickHealth() (time.Duration, bool) { return q.health.status(q.cfg.Now()) }

// SinceLastTickSuccess is Snapshot().SinceLastTickSuccess without waiting for a running tick.
func (q *Queue) SinceLastTickSuccess() time.Duration {
	age, _ := q.TickHealth()
	return age
}
