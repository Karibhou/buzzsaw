package main

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
)

// errDiskFull is what a watch events test's writer fails with.
var errDiskFull = errors.New("disk full")

// diskWriter stands in for the events file's volume: while fail reports true
// every write fails with errDiskFull, and the rest are buffered so a test can
// read back what survived. counted is every attempt, failed or not.
type diskWriter struct {
	fail    func() bool
	buf     bytes.Buffer
	counted int
}

func (w *diskWriter) Write(p []byte) (int, error) {
	w.counted++
	if w.fail != nil && w.fail() {
		return 0, errDiskFull
	}
	return w.buf.Write(p)
}

// failingSince builds a diskWriter that lets the first ok writes through and
// fails the rest.
func failingSince(ok int) *diskWriter {
	return &diskWriter{fail: func() bool {
		if ok > 0 {
			ok--
			return false
		}
		return true
	}}
}

// TestWatchEventsCountsWriteErrors checks that every failed event write is
// counted, whether the volume fails from the start or mid-run.
func TestWatchEventsCountsWriteErrors(t *testing.T) {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	clock, _ := fixedWatchClock(start)
	tests := []struct {
		name   string
		ok     int // writes that succeed before the volume fails
		rounds int // rounds recorded, one round event each
	}{
		{"every write fails", 0, 3},
		{"fails after the first event", 1, 3},
		{"nothing fails", 3, 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := failingSince(tc.ok)
			e := &watchEvents{w: w, variant: "loop", now: clock}
			for range tc.rounds {
				e.round(nil, false, true, nil)
			}
			// every round event is one write; the ones past tc.ok failed
			wantErr := uint64(tc.rounds - min(tc.ok, tc.rounds))
			if w.counted != tc.rounds || e.errors() != wantErr {
				t.Fatalf("after %d rounds: writer saw %d writes and errors() = %d, want %d writes and %d errors",
					tc.rounds, w.counted, e.errors(), tc.rounds, wantErr)
			}
		})
	}
}

// A failed write must not end the log: once the volume returns, later events
// are written again (a json.Encoder would keep returning the first error), so
// a transient failure costs one event instead of the rest of the run.
func TestWatchEventsRecoversAfterWriteError(t *testing.T) {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	clock, _ := fixedWatchClock(start)
	broken := true
	w := &diskWriter{fail: func() bool { return broken }}
	e := &watchEvents{w: w, variant: "loop", now: clock}
	e.round(nil, false, true, nil)
	broken = false
	e.round(nil, false, true, nil)
	if got := e.errors(); got != 1 {
		t.Fatalf("errors() = %d, want 1", got)
	}
	evs, _, err := obs.Read(&w.buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Ev != evRound {
		t.Fatalf("the round after the failure must be written, got %+v", evs)
	}
}

// TestWatchEventsErrorRateLimit checks the stderr signal: the first write
// failure is reported at once, later ones at most once per
// watchEventErrEvery, while every failure still counts.
func TestWatchEventsErrorRateLimit(t *testing.T) {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	clock, advance := fixedWatchClock(start)
	e := &watchEvents{w: failingSince(0), variant: "loop", now: clock}
	var lines []string
	e.errLog = func(format string, args ...any) {
		lines = append(lines, strings.TrimSpace(fmt.Sprintf(format, args...)))
	}
	e.round(nil, false, true, nil) // first failure: reported at once
	e.round(nil, false, true, nil) // within a minute: counted, not reported
	if len(lines) != 1 {
		t.Fatalf("the first failure must report once, got %d lines: %q", len(lines), lines)
	}
	for _, part := range []string{"loop", "disk full"} {
		if !strings.Contains(lines[0], part) {
			t.Fatalf("the reported line must name %q, got %q", part, lines[0])
		}
	}
	advance(watchEventErrEvery) // past the window: the next failure reports again
	e.round(nil, false, true, nil)
	if len(lines) != 2 {
		t.Fatalf("a failure after the window must report again, got %d lines: %q", len(lines), lines)
	}
	if got := e.errors(); got != 3 {
		t.Fatalf("errors() = %d, want 3 (every failure counts)", got)
	}
}

// TestWatchMetricsExposeEventLogErrors wires metrics and events the way loop
// and unstick do and checks the exposition: the failure count sits next to
// rounds_total, and rounds keep being counted while the history is dead, so
// a scrape shows a healthy run next to a stopped audit trail.
func TestWatchMetricsExposeEventLogErrors(t *testing.T) {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		variant string
		prefix  string
		rounds  int
	}{
		{"loop", "buzzsaw_loop_", 3},
		{"unstick", "buzzsaw_unstick_", 2},
	}
	for _, tc := range tests {
		t.Run(tc.variant, func(t *testing.T) {
			clock, advance := fixedWatchClock(start)
			e := &watchEvents{w: failingSince(0), variant: tc.variant, now: clock}
			m := newWatchMetrics(tc.prefix, nil, false)
			m.now = clock
			m.start = start
			watchlog := newWatchLog(m, e, func() bool { return false })
			for range tc.rounds {
				watchlog.round(nil, true, nil)
			}
			advance(90 * time.Second)
			var b strings.Builder
			m.writePrometheus(&b)
			got := b.String()
			n := strconv.Itoa(tc.rounds)
			// the failure count sits next to rounds_total, and rounds keep
			// counting while the history is dead
			for _, want := range []string{tc.prefix + "event_log_errors_total " + n, tc.prefix + "rounds_total " + n} {
				if !strings.Contains(got, want+"\n") {
					t.Errorf("missing %q in exposition:\n%s", want, got)
				}
			}
		})
	}
}
