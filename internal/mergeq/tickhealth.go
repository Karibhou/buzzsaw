package mergeq

import (
	"context"
	"fmt"
	"io"
	"time"
)

// tickHealth records how reconcile ticks end, so a queue that fails every
// tick (a revoked token, a forge outage) is distinguishable in metrics from
// one that is merely idle. The caller holds the owner's lock.
type tickHealth struct {
	start  time.Time // when the owner was created
	lastOK time.Time // end of the last tick that returned no error
	errors int       // ticks that returned an error
}

// record notes one tick's outcome. A tick cut short by ctx ending is a
// shutdown, not a failure, and is not counted.
func (h *tickHealth) record(ctx context.Context, err error, now time.Time) {
	switch {
	case err == nil:
		h.lastOK = now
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

// Help text shared by the queue and integrator tick health families; the
// integrator writes them under its own names so the two never collide.
const (
	tickErrorsHelp      = "Reconcile ticks that returned an error (forge, auth or network failure)."
	lastTickSuccessHelp = "Seconds since the last tick that returned no error, or since start when none has (measured)."
)

// IntegratorSnapshot is the integration lane's tick health for metrics.
type IntegratorSnapshot struct {
	Stats                IntegratorStats
	TickErrors           int
	SinceLastTickSuccess time.Duration
}

// Snapshot returns the integration lane's counters and tick health.
func (g *Integrator) Snapshot() IntegratorSnapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	return IntegratorSnapshot{Stats: g.stats, TickErrors: g.health.errors, SinceLastTickSuccess: g.health.sinceOK(g.cfg.Now())}
}

// WritePrometheus writes the integration lane's tick health in the Prometheus
// text format, under names that do not collide with the per-lane families.
func (s IntegratorSnapshot) WritePrometheus(w io.Writer) {
	fmt.Fprintf(w, "# HELP buzzsaw_queue_integrate_tick_errors_total %s\n# TYPE buzzsaw_queue_integrate_tick_errors_total counter\nbuzzsaw_queue_integrate_tick_errors_total %d\n",
		tickErrorsHelp, s.TickErrors)
	fmt.Fprintf(w, "# HELP buzzsaw_queue_integrate_last_tick_success_seconds %s\n# TYPE buzzsaw_queue_integrate_last_tick_success_seconds gauge\nbuzzsaw_queue_integrate_last_tick_success_seconds %g\n",
		lastTickSuccessHelp, s.SinceLastTickSuccess.Seconds())
}
