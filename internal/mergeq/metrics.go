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
	{"oldest_wait_seconds", "gauge", "Age of the oldest waiting PR.", func(s Snapshot) float64 { return s.OldestWait.Seconds() }},
}

// labelled is one snapshot with the lane it came from; an empty lane means a
// queue that runs alone and needs no label.
type labelled struct {
	lane string
	snap Snapshot
}

// writeFamilies states each metric family once and writes one sample per
// snapshot, so several queues can share one endpoint.
func writeFamilies(w io.Writer, snaps []labelled) {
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
	snaps := make([]LabelledSnapshot, len(p.lanes))
	for i, l := range p.lanes {
		snaps[i] = LabelledSnapshot{Lane: l.Name, Snap: p.queues[i].Snapshot()}
	}
	WriteSnapshots(w, snaps)
}

// LabelledSnapshot is one snapshot with the lane label it is exposed under.
type LabelledSnapshot struct {
	Lane string
	Snap Snapshot
}

// WriteSnapshots writes one exposition for several labelled snapshots: each
// metric family is documented once and every snapshot adds one sample. An
// empty lane means a queue that runs alone and needs no label. Use it to
// expose lanes and the integration queue on one endpoint.
func WriteSnapshots(w io.Writer, snaps []LabelledSnapshot) {
	ls := make([]labelled, len(snaps))
	for i, s := range snaps {
		ls[i] = labelled{lane: s.Lane, snap: s.Snap}
	}
	writeFamilies(w, ls)
}
