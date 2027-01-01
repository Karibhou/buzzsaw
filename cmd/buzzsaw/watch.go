package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

// Watch event names, recorded in the queue's event schema
// (internal/mergeq/obs) so one reader serves both logs.
const (
	evRound  = "round"  // one watch round completed
	evAction = "action" // one planned action was applied, refused or failed
)

// watchMetrics aggregates the rounds of a repeating command (`loop --watch`,
// `unstick --loop`) for a Prometheus endpoint. A multi-hour mutating run's
// only signal used to be its per-round JSON report on stdout; these counters
// answer, from outside the process, whether the run is making progress or
// failing actions and side effects all night.
type watchMetrics struct {
	prefix string
	// actions is the closed action label set: one sample per listed action,
	// zero when never seen, so scrapes stay stable.
	actions []string
	// reviewGate adds the review_gate_errors_total family, for commands that
	// read a review gate (loop only; unstick has none).
	reviewGate bool

	// now is the clock, injectable for tests.
	now func() time.Time

	mu               sync.Mutex
	rounds           int
	applied          map[string]int
	failures         map[string]int
	warnings         map[string]int
	seen             map[string]bool
	reviewGateErrors int
	unread           int
	killed           bool
	start            time.Time
	lastOK           time.Time
	// state is the guard state's size after the last round, nil until set
	// (unstick keeps none).
	state *stateSize
	// stateFresh records that the run started from a missing guard state
	// file, so a restart that silently reset the guards is distinguishable
	// from a first run (loop only; unstick keeps no state).
	stateFresh bool
	// stateSaveErrs counts guard state saves that failed, including the
	// retries while applying is suspended, so a persistently failing state
	// volume is distinguishable from a healthy one the way event log write
	// failures already are (loop only).
	stateSaveErrs int
	// applySuspended records that the loop stopped applying because the
	// guard state cannot be saved: the probes answer healthy while it holds,
	// since a restart would replay the last batch off the stale state file
	// (loop only).
	applySuspended bool
	// eventErrs reads the event log's write failure count for the exposition;
	// nil until a watch log bridges metrics and events, and then the family
	// reports zero.
	eventErrs func() uint64
}

// stateSize is the persisted guard state's footprint.
type stateSize struct {
	entries, ledger int
	bytes           int64
}

// newWatchMetrics builds the aggregator for one command. prefix names the
// metric families (`buzzsaw_loop_`, `buzzsaw_unstick_`). lastOK stays zero
// until a round succeeds, even while the last-success gauge ages from start.
func newWatchMetrics(prefix string, actions []string, reviewGate bool) *watchMetrics {
	return &watchMetrics{prefix: prefix, actions: actions, reviewGate: reviewGate, now: now, start: now(),
		applied: map[string]int{}, failures: map[string]int{}, warnings: map[string]int{}, seen: map[string]bool{}}
}

// round records one completed round: the apply results it produced (empty
// when the round failed before apply), whether the kill switch is engaged,
// and whether the round ran through without a collect or apply error.
func (m *watchMetrics) round(results []unstick.ApplyResult, killed, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rounds++
	m.killed = killed
	for _, r := range results {
		m.seen[r.Action] = true
		switch r.Status {
		case unstick.StatusApplied:
			m.applied[r.Action]++
			m.warnings[r.Action] += len(r.Warnings)
		case unstick.StatusError:
			m.failures[r.Action]++
		}
	}
	if ok {
		m.lastOK = m.now()
	}
}

// recordState records the guard state's footprint after a round, so unbounded
// growth is visible before the file becomes a problem.
func (m *watchMetrics) recordState(entries, ledger int, bytes int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = &stateSize{entries: entries, ledger: ledger, bytes: bytes}
}

// recordStateFresh records that the run started from a missing guard state
// file, so the exposition answers whether the guards began empty: with the
// start warning, an operator can tell a state-losing restart from a first
// run.
func (m *watchMetrics) recordStateFresh() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stateFresh = true
}

// stateSaveError records one failed guard state save: the round's guard
// updates were not persisted, so the loop suspended applying until a save
// succeeds. Every failed save counts, including the retries while suspended.
func (m *watchMetrics) stateSaveError() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stateSaveErrs++
}

// setApplySuspended records whether the loop stopped applying because the
// guard state cannot be saved, so the health probes can tell a deliberately
// suspended run (healthy: restarting it would replay the last batch off the
// stale state file) from a stalled one (unhealthy).
func (m *watchMetrics) setApplySuspended(b bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.applySuspended = b
}

// reviewGateError records one round whose review gate could not be read, so
// the loop failed open and did not hold branch updates.
func (m *watchMetrics) reviewGateError() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reviewGateErrors++
}

// writePrometheus renders the exposition. Every action in the closed list
// gets one sample, plus any action observed since; the executors' switch
// bounds those, so the label set cannot grow without limit.
func (m *watchMetrics) writePrometheus(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.metric(w, "rounds_total", "counter", "Watch rounds completed, including failed ones.", float64(m.rounds))
	var eventErrs uint64
	if m.eventErrs != nil {
		eventErrs = m.eventErrs()
	}
	m.metric(w, "event_log_errors_total", "counter", "Event log writes that failed; the durable history stopped, so the run is under-recorded while its rounds continue.", float64(eventErrs))
	actions := m.actionSet()
	m.labelled(w, "actions_applied_total", "counter", "Actions the watch loop applied, by action.", actions, m.applied)
	m.labelled(w, "action_failures_total", "counter", "Actions that failed, by action.", actions, m.failures)
	m.labelled(w, "action_warnings_total", "counter", "Side-effect failures on applied actions, by action.", actions, m.warnings)
	if m.reviewGate {
		m.metric(w, "review_gate_errors_total", "counter", "Rounds where the review gate could not be read and branch updates were not held.", float64(m.reviewGateErrors))
	}
	if m.state != nil {
		m.metric(w, "state_entries", "gauge", "PR entries in the persisted guard state.", float64(m.state.entries))
		m.metric(w, "state_ledger_entries", "gauge", "Unstick ledger entries in the persisted guard state.", float64(m.state.ledger))
		m.metric(w, "state_file_bytes", "gauge", "Size of the guard state file in bytes (0 when not yet written).", float64(m.state.bytes))
		m.metric(w, "state_save_errors_total", "counter", "Guard state saves that failed, including the retries while applying is suspended: the round's guard updates were not persisted, so the loop stopped applying until a save succeeds (see State).", float64(m.stateSaveErrs))
	}
	if m.stateFresh {
		m.metric(w, "state_fresh_start", "gauge", "The run started from a missing guard state file, or from an empty one after moving a corrupt file aside (1), so re-admit budgets, comment and action dedupe, and the ledger began empty; with the start warning or error this tells a state-losing restart from a first run.", 1)
	}
	m.metric(w, "unread_prs", "gauge", "PRs the last round could not read in full (API budget, rate floor or a failed read); they are not acted on although the round still counts as successful.", float64(m.unread))
	m.metric(w, "killed", "gauge", "Kill switch engaged (1) or not (0) at the last round.", gauge(m.killed))
	m.metric(w, "last_round_success_seconds", "gauge", "Seconds since the last round that collected and applied without error; grows from start until one succeeds (measured at exposition).", m.sinceOK().Seconds())
}

// metric states one unlabelled family and writes its single sample.
func (m *watchMetrics) metric(w io.Writer, name, kind, help string, val float64) {
	fmt.Fprintf(w, "# HELP %s%s %s\n# TYPE %s%s %s\n%s%s %g\n", m.prefix, name, help, m.prefix, name, kind, m.prefix, name, val)
}

// labelled states one family with an action label and writes one sample per
// action in actions, so several scrapes see the same series.
func (m *watchMetrics) labelled(w io.Writer, name, kind, help string, actions []string, counts map[string]int) {
	fmt.Fprintf(w, "# HELP %s%s %s\n# TYPE %s%s %s\n", m.prefix, name, help, m.prefix, name, kind)
	for _, a := range actions {
		fmt.Fprintf(w, "%s%s{action=%q} %d\n", m.prefix, name, a, counts[a])
	}
}

// actionSet returns the closed action list plus any action a round has
// observed since, closed-list order first, then the extras sorted.
func (m *watchMetrics) actionSet() []string {
	out := append([]string(nil), m.actions...)
	var extra []string
	for a := range m.seen {
		if !slices.Contains(out, a) {
			extra = append(extra, a)
		}
	}
	sort.Strings(extra)
	return append(out, extra...)
}

// gauge renders a boolean as 1 or 0.
func gauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// healthIntervalMultiple bounds how old the last fully successful watch round
// may be before /healthz answers 503: three pacing intervals, one for the wait
// between rounds and two for the round itself, so a healthy idle cycle never
// trips the probe while a run whose rounds hang or fail every time does.
const healthIntervalMultiple = 3

// watchHealthBound derives the /healthz bound from the pacing interval.
func watchHealthBound(interval time.Duration) time.Duration {
	return healthIntervalMultiple * interval
}

// watchHealthInterval resolves the pacing interval a supervised run waits
// between rounds, so /healthz derives its bound from the interval the run
// actually paces at even when the flag is left at 0. It is
// unstick.ResolveInterval, the same resolution unstick.Config.fill applies,
// so the probe window and the round pacing share one source of truth.
func watchHealthInterval(flagged time.Duration) time.Duration {
	return unstick.ResolveInterval(flagged)
}

// sinceOK ages from start until the first successful round. The caller holds mu.
func (m *watchMetrics) sinceOK() time.Duration {
	if m.lastOK.IsZero() {
		return m.now().Sub(m.start)
	}
	return m.now().Sub(m.lastOK)
}

// healthz requires a recent successful round for readiness. Liveness allows
// one full bound from startup for the first round to finish. A run that
// suspended applying because the guard state cannot be saved answers healthy
// on both probes: restarting it would replay the last batch off the stale
// state file, the exact cycle the suspension exists to break, so the probe
// must not order one; the failing rounds still age the last-success gauge
// and BuzzsawLoopStale still pages.
func (m *watchMetrics) healthz(bound time.Duration) healthProbe {
	return func(liveness bool) (bool, string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.applySuspended {
			return true, "applying is suspended: the guard state cannot be saved, and a restart would re-apply the last batch"
		}
		since := m.sinceOK()
		if since > bound {
			return false, fmt.Sprintf("no successful round for %s, bound %s", since.Round(time.Second), bound)
		}
		if !liveness && m.lastOK.IsZero() {
			return false, "waiting for the first successful round"
		}
		return true, "ok"
	}
}

// unread publishes one collected round's unread PR count and, when it is not
// zero, logs the cause: such a round succeeds, so nothing else reports it.
func (l *watchLog) unread(n int, cause string, stderr io.Writer) {
	l.metrics.mu.Lock()
	l.metrics.unread = n
	l.metrics.mu.Unlock()
	if n > 0 {
		newLogger(stderr).Warn("some PRs could not be read and are not acted on this round", "command", l.events.variant, "unread_prs", n, "cause", cause)
	}
}

// watchEventErrEvery bounds how often a failing event log reports through
// errLog: the first failure is reported at once, later ones at most once a
// minute, so a run against a full disk cannot flood stderr either. Same bound
// as the queue's recorder (obs).
const watchEventErrEvery = time.Minute

// watchEvents writes one command's watch history as JSON lines in the queue's
// event schema: one round event per round and one action event per apply
// result, so the governor's history survives the process the way the queue's
// does. The queue's event log helpers open the writer.
type watchEvents struct {
	w       io.Writer
	variant string
	// now is the clock, injectable for tests.
	now func() time.Time
	// errLog, when set, receives the first event write failure and then at
	// most one per minute (watchEventErrEvery), already naming the variant
	// and the error, so a full disk is visible without scraping metrics. It
	// is called from log, on the goroutine that records rounds, and must not
	// call back into the events. Nil keeps only the counter.
	errLog    func(format string, args ...any)
	lastErrAt time.Time // last failure reported through errLog

	errCount atomic.Uint64 // event writes that failed
}

// openWatchEvents opens the event log at path. An empty path records nothing;
// '-' writes to stdout, matching the queue's -events flag. The log rotates at
// the queue's default size cap, so the history is bounded the same way, and
// rotation failures are logged to stderr and counted the same way too. The
// returned function reads that count for the metrics exposition; it is nil
// when the log cannot rotate.
func openWatchEvents(path, variant string, stdout, stderr io.Writer) (*watchEvents, func(), func() uint64, error) {
	var w io.Writer = io.Discard
	closeFn := func() {}
	var rotateFailures func() uint64
	if path != "" {
		var err error
		w, closeFn, rotateFailures, err = openEvents(path, stdout, defaultEventsRotateBytes, defaultEventsRotateKeep, rotateErrLog(stderr))
		if err != nil {
			return nil, nil, nil, err
		}
	}
	// Event write failures go to the leveled logger on stderr, the same sink
	// and severity the recorder's event write failure lines use, so an
	// unwritable events file is visible even without scraping metrics.
	logger := newLogger(stderr)
	return &watchEvents{w: w, variant: variant, now: now,
		errLog: func(format string, args ...any) { logger.Error(fmt.Sprintf(format, args...)) }}, closeFn, rotateFailures, nil
}

// round logs the round summary event and one event per apply result, with the
// same arguments the metrics aggregator takes plus the cause of a failed
// round (nil when it succeeded), so the durable history says why it failed.
func (e *watchEvents) round(results []unstick.ApplyResult, killed, ok bool, cause error) {
	var failed int
	for _, r := range results {
		if r.Status == unstick.StatusError {
			failed++
		}
	}
	detail := fmt.Sprintf("applied=%d failed=%d killed=%t", len(results), failed, killed)
	if cause != nil {
		// One line per round: fold the error's whitespace so a multi-line
		// cause cannot widen the event.
		detail += "; cause: " + strings.Join(strings.Fields(cause.Error()), " ")
	}
	e.log(obs.Event{Ev: evRound, OK: ok, Detail: detail})
	for _, r := range results {
		d := r.Action + " " + r.Status
		if r.Detail != "" {
			d += ": " + r.Detail
		}
		if len(r.Warnings) > 0 {
			d += "; warnings: " + strings.Join(r.Warnings, "; ")
		}
		e.log(obs.Event{Ev: evAction, PR: r.PR, OK: r.Status == unstick.StatusApplied, Detail: d})
	}
}

// errors returns how many event writes have failed since the log opened. The
// watch rounds keep running while the log fails, so a non-zero count means
// the run's durable history has a hole in it.
func (e *watchEvents) errors() uint64 { return e.errCount.Load() }

func (e *watchEvents) log(ev obs.Event) {
	ev.T = e.now().UTC()
	ev.Variant = e.variant
	// Marshal and write each event on its own rather than through a
	// json.Encoder: an Encoder keeps the first write error and returns it
	// from every later Encode without calling the writer again, so one
	// transient failure would end the event log for the rest of the run.
	line, err := json.Marshal(ev)
	if err == nil {
		_, err = e.w.Write(append(line, '\n'))
	}
	if err != nil {
		e.reportErr(err)
	}
}

// reportErr counts a write failure and passes it to errLog at most once per
// watchEventErrEvery window: the first failure at once, later ones at most
// once a minute, so a run against a full disk cannot flood stderr either.
func (e *watchEvents) reportErr(err error) {
	e.errCount.Add(1)
	if e.errLog == nil {
		return
	}
	at := e.now()
	if !e.lastErrAt.IsZero() && at.Before(e.lastErrAt.Add(watchEventErrEvery)) {
		return
	}
	e.lastErrAt = at
	e.errLog("%s events: %v", e.variant, err)
}

// watchLog records one command's watch rounds both ways: into the metrics
// aggregator behind /metrics and into the JSON-lines event log. killed reads
// the kill switch at round time, so a switch engaged mid-round is reported.
type watchLog struct {
	metrics *watchMetrics
	events  *watchEvents
	killed  func() bool
}

func newWatchLog(metrics *watchMetrics, events *watchEvents, killed func() bool) *watchLog {
	// The exposition reports the event log's write failures next to
	// rounds_total, so a scrape shows the history has stopped even while
	// rounds keep succeeding.
	metrics.eventErrs = events.errors
	return &watchLog{metrics: metrics, events: events, killed: killed}
}

// round records one completed round; ok is whether it ran through without a
// collect or apply error, and cause is that error for a failed round.
func (l *watchLog) round(results []unstick.ApplyResult, ok bool, cause error) {
	killed := l.killed()
	l.metrics.round(results, killed, ok)
	l.events.round(results, killed, ok, cause)
}

// serveWatch serves one watch governor's signals on addr until ctx ends: the
// Prometheus exposition and the /healthz probe, whose bound derives from the
// pacing interval the command's --interval flag resolved. It is the shared
// shape of `loop --watch` and `unstick --loop`; rotateFailures reads the
// event log's rotation failure count and is nil when the log cannot rotate.
func serveWatch(ctx context.Context, addr string, log *watchLog, flaggedInterval time.Duration, rotateFailures func() uint64, stderr io.Writer) {
	serveMetrics(ctx, addr, withRotateFailures(log.metrics.writePrometheus, rotateFailures),
		log.metrics.healthz(watchHealthBound(watchHealthInterval(flaggedInterval))), stderr)
}
