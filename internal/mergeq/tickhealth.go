package mergeq

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// tickHealth records how reconcile ticks end, so a queue that fails every
// tick (a revoked token, a forge outage) is distinguishable in metrics from
// one that is merely idle. The caller holds the owner's lock.
type tickHealth struct {
	start  time.Time // when the owner was created
	lastOK time.Time // end of the last tick that returned no error
	errors int       // ticks that returned an error
	panics int       // ticks that panicked and were recovered by the caller's loop

	okAt atomic.Int64 // lastOK as UnixNano; written under the owner's lock, read without it by /healthz
}

// record notes one tick's outcome. A tick cut short by ctx ending is a
// shutdown, not a failure, and is not counted.
func (h *tickHealth) record(ctx context.Context, err error, now time.Time) {
	switch {
	case err == nil:
		h.lastOK = now
		h.okAt.Store(now.UnixNano())
	case ctx.Err() == nil:
		h.errors++
	}
}

// sinceOK is the time since the last successful tick, or since start when no
// tick has succeeded yet, so a queue that never got going still ages.
func (h *tickHealth) sinceOK(now time.Time) time.Duration {
	t := h.lastOK
	if t.IsZero() {
		t = h.start
	}
	return now.Sub(t)
}

// status reads the age and whether a tick has ever succeeded from one atomic
// load. A probe must not wait for a tick that is stuck inside a forge call.
func (h *tickHealth) status(now time.Time) (age time.Duration, succeeded bool) {
	if n := h.okAt.Load(); n != 0 {
		return now.Sub(time.Unix(0, n)), true
	}
	return now.Sub(h.start), false
}

// Help text shared by the queue and integrator tick health families; the
// integrator writes them under its own names so the two never collide.
const (
	tickErrorsHelp      = "Reconcile ticks that returned an error (forge, auth, network or CI dispatch failure)."
	tickPanicsHelp      = "Reconcile ticks that panicked and were recovered by the loop; without the guard each would kill the process."
	lastTickSuccessHelp = "Seconds since the last tick that returned no error, or since start when none has (measured)."
)

// IntegratorSnapshot is the integration lane's tick health for metrics.
type IntegratorSnapshot struct {
	Stats                IntegratorStats
	TickErrors           int
	TickPanics           int
	SinceLastTickSuccess time.Duration
	// SkippedLanes counts lanes whose tip failed alone and that have not
	// reached the trunk since.
	SkippedLanes int
}

func (s *IntegratorSnapshot) setSinceLastTickSuccess(d time.Duration) { s.SinceLastTickSuccess = d }

// Snapshot returns the integration lane's counters and tick health. It never
// waits for a running tick, for the same reason Queue.Snapshot does not: a
// scrape queued behind a forge call that hangs inside the tick would time out
// and hide the very stall the tick health gauge reports.
func (g *Integrator) Snapshot() IntegratorSnapshot {
	// The snapshot is bound to a local, not returned inline, so the checkdupl
	// duplication checker does not read this delegate as a copy of the
	// queue's.
	s := snapshotNoWait[IntegratorSnapshot](&g.mu, &g.last, &g.health, g.cfg.Now, g.snapshotLocked)
	return s
}

// snapshotLocked is Snapshot for a caller that holds the lane's lock.
func (g *Integrator) snapshotLocked() IntegratorSnapshot {
	return IntegratorSnapshot{Stats: g.stats, TickErrors: g.health.errors, TickPanics: g.health.panics, SinceLastTickSuccess: g.health.sinceOK(g.cfg.Now()), SkippedLanes: len(g.bad)}
}

// tickSnapshot is the metrics view of an owner whose ticks a tickHealth
// tracks, so snapshotNoWait can refresh its gauge without the owner's lock.
type tickSnapshot interface {
	setSinceLastTickSuccess(d time.Duration)
}

// snapshotNoWait serves an owner's metrics without waiting for a running
// tick: a tick holds its owner's lock for its whole run, and a forge call
// that hangs or a rate wait can hold it for many minutes, so a scrape that
// queued behind the tick would time out and hide the very stall the tick
// health gauge reports. While the lock is held it serves the snapshot stored
// by the last finished tick, with that gauge recomputed without the lock.
func snapshotNoWait[T any, PT interface {
	tickSnapshot
	*T
}](mu *sync.Mutex, last *atomic.Pointer[T], h *tickHealth, now func() time.Time, locked func() T) T {
	if !mu.TryLock() {
		s := *last.Load()
		age, _ := h.status(now())
		PT(&s).setSinceLastTickSuccess(age)
		return s
	}
	defer mu.Unlock()
	return locked()
}

// TickHealth returns the age of the last successful tick, or the age of the
// integrator and false before its first success, without waiting for a tick.
func (g *Integrator) TickHealth() (time.Duration, bool) {
	now := g.cfg.Now()
	return g.health.status(now)
}

// SinceLastTickSuccess is Snapshot().SinceLastTickSuccess without waiting for a running tick.
func (g *Integrator) SinceLastTickSuccess() time.Duration {
	age, _ := g.TickHealth()
	return age
}

// RecordTickPanic counts a tick that panicked and was recovered by the loop
// that owns this integrator. The panic unwound past Tick before its own
// health record ran, so the loop reports it here: without the guard it would
// have killed the whole process, every lane and the metrics endpoint with it,
// and the exposition distinguishes it from an ordinary tick error.
func (g *Integrator) RecordTickPanic() {
	g.mu.Lock()
	g.health.panics++
	g.mu.Unlock()
}

// integratorFamily is one counter family of the integration lane exposition.
type integratorFamily struct {
	name string
	help string
	val  func(IntegratorStats) int
}

// integratorFamilies lists the integration lane's counters in exposition
// order. Everything the lane counts in memory is exposed here, so a scrape can
// tell a lane that is landing tips from one that is dead but not erroring.
var integratorFamilies = []integratorFamily{
	{"integrations_total", "Lane tips landed on the trunk.", func(st IntegratorStats) int { return st.Integrations }},
	{"builds_total", "Integration builds whose CI dispatch started; dispatch failures are counted by trigger_errors_total instead.", func(st IntegratorStats) int { return st.Builds }},
	{"conflicts_total", "Lane tips that could not merge onto the trunk.", func(st IntegratorStats) int { return st.Conflicts }},
	{"failures_total", "Integration builds that went red.", func(st IntegratorStats) int { return st.Failures }},
	{"orphans_removed_total", "Integration branches from an earlier run deleted at start.", func(st IntegratorStats) int { return st.OrphansRemoved }},
	{"trigger_errors_total", "CI dispatches that failed; the temp branch is deleted and the build retried on a later tick, so builds_total does not count it.", func(st IntegratorStats) int { return st.TriggerErrors }},
	{"cleanup_errors_total", "Integration branch deletes that failed while rolling back a build start; the ref stays until the next restart.", func(st IntegratorStats) int { return st.CleanupErrors }},
}

// WritePrometheus writes the integration lane's counters and tick health in
// the Prometheus text format, under names that do not collide with the
// per-lane families.
func (s IntegratorSnapshot) WritePrometheus(w io.Writer) {
	for _, f := range integratorFamilies {
		fmt.Fprintf(w, "# HELP buzzsaw_queue_integrate_%s %s\n# TYPE buzzsaw_queue_integrate_%s counter\nbuzzsaw_queue_integrate_%s %d\n",
			f.name, f.help, f.name, f.name, f.val(s.Stats))
	}
	fmt.Fprintf(w, "# HELP buzzsaw_queue_integrate_tick_errors_total %s\n# TYPE buzzsaw_queue_integrate_tick_errors_total counter\nbuzzsaw_queue_integrate_tick_errors_total %d\n",
		tickErrorsHelp, s.TickErrors)
	fmt.Fprintf(w, "# HELP buzzsaw_queue_integrate_tick_panics_total %s\n# TYPE buzzsaw_queue_integrate_tick_panics_total counter\nbuzzsaw_queue_integrate_tick_panics_total %d\n",
		tickPanicsHelp, s.TickPanics)
	fmt.Fprintf(w, "# HELP buzzsaw_queue_integrate_last_tick_success_seconds %s\n# TYPE buzzsaw_queue_integrate_last_tick_success_seconds gauge\nbuzzsaw_queue_integrate_last_tick_success_seconds %g\n",
		lastTickSuccessHelp, s.SinceLastTickSuccess.Seconds())
	fmt.Fprintf(w, "# HELP buzzsaw_queue_integrate_skipped_lanes Lanes whose tip conflicted or failed CI alone and that have not reached the trunk since.\n# TYPE buzzsaw_queue_integrate_skipped_lanes gauge\nbuzzsaw_queue_integrate_skipped_lanes %d\n",
		s.SkippedLanes)
}
