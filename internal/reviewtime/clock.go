// Package reviewtime computes reviewer time per PR head: how long a head waits
// for review and how long it spends in review. It is pure and does no I/O.
//
// Clocks per head, reset by every push (a new head is a new Head value):
//
//	ci_running -> review_pending -> in_review -> reviewed
//	                 \-> review_throttled (pending while provider headroom is under the floor)
//
// The wait clock cannot start before the head is review eligible: required CI
// finished green on that head and, when known, the review was requested. A
// request made before CI finished does not count. See docs/review-time.md.
package reviewtime

import (
	"sort"
	"time"
)

// DefaultPerspectives is how many perspectives hive runs per head.
const DefaultPerspectives = 5

// States of a head clock.
const (
	StateUnknown            = "unknown"
	StateCIRunning          = "ci_running"
	StateCIFailed           = "ci_failed"
	StateReviewPending      = "review_pending"
	StateReviewThrottled    = "review_throttled"
	StateInReview           = "in_review"
	StateReviewed           = "reviewed"
	StateSupersededPending  = "superseded_pending"
	StateSupersededInReview = "superseded_in_review"
)

// Interval is a half open time span.
type Interval struct{ Start, End time.Time }

// Check is one CI check on a head. A zero Completed means it is still running.
type Check struct {
	Name      string
	Completed time.Time
	Green     bool
}

// Head is the evidence for one head commit.
type Head struct {
	SHA string
	// Checks are the latest check runs on the head, so a CI re-run replaces
	// the earlier result and moves CI end to the re-run completion.
	Checks []Check
	// RequestedAt is when review was requested; zero when unknown.
	RequestedAt time.Time
	// Throttled are the spans the reviewer pool was throttled. ThrottleKnown
	// says the spans are complete for this head; when false the split is
	// unknown, not zero.
	Throttled     []Interval
	ThrottleKnown bool
	// Starts and Dones are per perspective start and done times. Without
	// Starts, the first Done stands in for the start and the clock is marked
	// estimated.
	Starts []time.Time
	Dones  []time.Time
	// SupersededAt is when a newer push replaced this head; zero if current.
	SupersededAt time.Time
	// Perspectives required for the head to count as reviewed; default 5.
	Perspectives int
}

// Clock is the computed result for one head. Durations are nil when unknown.
type Clock struct {
	SHA   string `json:"sha"`
	State string `json:"state"`
	// EligibleAt is when the wait clock started.
	EligibleAt *time.Time `json:"eligible_at,omitempty"`
	// Wait is review_pending time. When the throttle split is unknown it is
	// the whole wait and Throttled is nil.
	Wait *time.Duration `json:"wait_ns,omitempty"`
	// Throttled is review_throttled time, nil when unknown.
	Throttled *time.Duration `json:"throttled_ns,omitempty"`
	// InReview is first perspective start to last perspective done.
	InReview *time.Duration `json:"in_review_ns,omitempty"`
	// Open means the clock is still running at now.
	Open bool `json:"open,omitempty"`
	// Estimated means the start of review came from a comment timestamp.
	Estimated bool `json:"estimated,omitempty"`
	// Partial means a push ended review before every perspective finished.
	Partial bool `json:"partial,omitempty"`
	// Ended is when the last clock of this head stopped; zero while open.
	Ended time.Time `json:"ended,omitempty"`
}

// Total is wait plus throttled time, nil when the wait is unknown.
func (c Clock) Total() *time.Duration {
	if c.Wait == nil {
		return nil
	}
	d := *c.Wait
	if c.Throttled != nil {
		d += *c.Throttled
	}
	return &d
}

func dur(d time.Duration) *time.Duration { return &d }

func tptr(t time.Time) *time.Time { return &t }

// ciEnd classifies CI: running, failed, green with its end time, or unknown.
func ciEnd(checks []Check) (state string, end time.Time) {
	if len(checks) == 0 {
		return StateUnknown, time.Time{}
	}
	for _, c := range checks {
		if c.Completed.IsZero() {
			return StateCIRunning, time.Time{}
		}
	}
	for _, c := range checks {
		if !c.Green {
			return StateCIFailed, time.Time{}
		}
		if c.Completed.After(end) {
			end = c.Completed
		}
	}
	return "", end
}

func minTime(ts []time.Time) time.Time {
	var m time.Time
	for _, t := range ts {
		if !t.IsZero() && (m.IsZero() || t.Before(m)) {
			m = t
		}
	}
	return m
}

func maxTime(ts []time.Time) time.Time {
	var m time.Time
	for _, t := range ts {
		if t.After(m) {
			m = t
		}
	}
	return m
}

// overlap sums the time of ivs inside [from, to], merging overlapping spans.
func overlap(ivs []Interval, from, to time.Time) time.Duration {
	if !to.After(from) {
		return 0
	}
	cl := make([]Interval, 0, len(ivs))
	for _, iv := range ivs {
		s, e := iv.Start, iv.End
		if s.Before(from) {
			s = from
		}
		if e.After(to) {
			e = to
		}
		if e.After(s) {
			cl = append(cl, Interval{s, e})
		}
	}
	sort.Slice(cl, func(i, j int) bool { return cl[i].Start.Before(cl[j].Start) })
	var total time.Duration
	var cur Interval
	for _, iv := range cl {
		switch {
		case cur.End.IsZero():
			cur = iv
		case !iv.Start.After(cur.End):
			if iv.End.After(cur.End) {
				cur.End = iv.End
			}
		default:
			total += cur.End.Sub(cur.Start)
			cur = iv
		}
	}
	if !cur.End.IsZero() {
		total += cur.End.Sub(cur.Start)
	}
	return total
}

func throttledAt(ivs []Interval, t time.Time) bool {
	for _, iv := range ivs {
		if !t.Before(iv.Start) && t.Before(iv.End) {
			return true
		}
	}
	return false
}

// Compute returns the clock for one head as of now.
func Compute(h Head, now time.Time) Clock {
	c := Clock{SHA: h.SHA, State: StateUnknown}
	st, ciDone := ciEnd(h.Checks)
	if st != "" {
		c.State = st
		return c
	}
	eligible := ciDone
	if h.RequestedAt.After(eligible) {
		eligible = h.RequestedAt
	}
	c.EligibleAt = tptr(eligible)

	starts := h.Starts
	if len(starts) == 0 && len(h.Dones) > 0 {
		starts, c.Estimated = []time.Time{minTime(h.Dones)}, true
	}
	first := minTime(starts)

	waitEnd := now
	switch {
	case !first.IsZero():
		waitEnd = first
	case !h.SupersededAt.IsZero():
		waitEnd = h.SupersededAt
	default:
		c.Open = true
	}
	total := max(0, waitEnd.Sub(eligible))
	if h.ThrottleKnown {
		thr := overlap(h.Throttled, eligible, waitEnd)
		c.Throttled, c.Wait = dur(thr), dur(total-thr)
	} else {
		c.Wait = dur(total)
	}

	if first.IsZero() {
		switch {
		case !h.SupersededAt.IsZero():
			c.State, c.Ended = StateSupersededPending, h.SupersededAt
		case h.ThrottleKnown && throttledAt(h.Throttled, now):
			c.State = StateReviewThrottled
		default:
			c.State = StateReviewPending
		}
		return c
	}

	need := h.Perspectives
	if need <= 0 {
		need = DefaultPerspectives
	}
	switch {
	case len(h.Dones) >= need:
		c.State, c.Ended = StateReviewed, maxTime(h.Dones)
		c.InReview = dur(max(0, c.Ended.Sub(first)))
	case !h.SupersededAt.IsZero():
		c.State, c.Partial, c.Ended = StateSupersededInReview, true, h.SupersededAt
		c.InReview = dur(max(0, h.SupersededAt.Sub(first)))
	default:
		c.State, c.Open = StateInReview, true
		c.InReview = dur(max(0, now.Sub(first)))
	}
	return c
}
