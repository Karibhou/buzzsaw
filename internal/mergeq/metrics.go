package mergeq

import (
	"fmt"
	"io"
	"time"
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
}

// Snapshot returns the current metrics.
func (q *Queue) Snapshot() Snapshot {
	q.mu.Lock()
	defer q.mu.Unlock()
	s := Snapshot{Stats: q.stats, InFlight: len(q.pipeline), Queued: q.queued, Held: q.held, BatchTarget: q.batchTarget()}
	if !q.oldest.IsZero() {
		s.OldestWait = q.cfg.Now().Sub(q.oldest)
	}
	return s
}

// WritePrometheus writes the snapshot in the Prometheus text format. lane, when
// set, becomes a label so several queues can share one endpoint.
func (s Snapshot) WritePrometheus(w io.Writer, lane string) {
	lbl := ""
	if lane != "" {
		lbl = fmt.Sprintf(`{lane=%q}`, lane)
	}
	metric := func(name, kind, help string, v float64) {
		fmt.Fprintf(w, "# HELP buzzsaw_queue_%s %s\n# TYPE buzzsaw_queue_%s %s\nbuzzsaw_queue_%s%s %g\n", name, help, name, kind, name, lbl, v)
	}
	st := s.Stats
	metric("builds_total", "counter", "Temporary commits created (one CI build each).", float64(st.BatchesBuilt))
	metric("landed_total", "counter", "PRs merged.", float64(st.Landed))
	metric("ejected_total", "counter", "PRs removed from the queue.", float64(st.Ejected))
	metric("bisects_total", "counter", "Red multi-member batches split.", float64(st.Bisects))
	metric("red_batches_total", "counter", "Builds that finished red.", float64(st.RedBatches))
	metric("green_batches_total", "counter", "Builds that finished green and landed.", float64(st.GreenBatches))
	metric("invalidations_total", "counter", "Batches discarded because inputs changed.", float64(st.Invalidations))
	metric("base_moved_total", "counter", "Times the base moved under a batch.", float64(st.BaseMovedCount))
	metric("orphans_removed_total", "counter", "Temporary branches from an earlier run deleted at start.", float64(st.OrphansRemoved))
	metric("in_flight", "gauge", "Batches building now.", float64(s.InFlight))
	metric("queued", "gauge", "Admitted PRs not held.", float64(s.Queued))
	metric("held", "gauge", "Admitted PRs on hold.", float64(s.Held))
	metric("batch_target", "gauge", "Batch size the queue builds now.", float64(s.BatchTarget))
	metric("oldest_wait_seconds", "gauge", "Age of the oldest waiting PR.", s.OldestWait.Seconds())
}
