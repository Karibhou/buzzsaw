// Package review is the forge-neutral view of review capacity the merge queue
// needs. It answers two read-only questions: does a PR already have its
// required reviews on its CURRENT head, and is the reviewer pool throttled
// (provider headroom too low to dispatch more reviews). The queue never asks
// for a review and never posts one; it only waits, orders and reports.
//
// Review pending and review throttled are their own states. They are not CI
// failures and never cause an ejection, a restack or a rebuild.
package review

import (
	"context"
	"sort"
	"time"
)

// State is a PR's review readiness for one head commit.
type State int

const (
	// Ready means every required review is recorded for the exact head.
	Ready State = iota
	// Pending means reviews are missing or in flight for the exact head.
	Pending
	// Throttled means reviews are missing and none can be dispatched because the
	// reviewer pool is out of provider headroom.
	Throttled
)

func (s State) String() string {
	switch s {
	case Ready:
		return "ready"
	case Throttled:
		return "throttled"
	default:
		return "pending"
	}
}

// Entry is the review status of one PR head.
type Entry struct {
	Number  int
	HeadSHA string
	State   State
	// WaitingSince is when the review of this head was first dispatched or
	// requested; zero when unknown.
	WaitingSince time.Time
	// CIGreen reports that CI on the head is passing, which makes a review the
	// last thing between the PR and a merge.
	CIGreen bool
	// Restack reports that the head is about to be superseded (the fleet will
	// rebase it, or it is marked for supersession), so a review now is wasted.
	Restack bool
}

// Unknown is the HeadroomPct and FreeSlots value for "no reading".
const Unknown = -1

// Capacity is the reviewer pool state.
type Capacity struct {
	HeadroomPct float64 // Unknown when there is no reading
	// MinHeadroomPct is the floor under which the pool stops dispatching.
	MinHeadroomPct float64
	Throttled      bool
	// FreeSlots is the number of reviews that can start now; Unknown when not
	// reported. It is a hint, not a reservation.
	FreeSlots      int
	ThrottleReason string // provider-headroom, provider-budget, or empty
	InFlight       int    // PR heads with a review dispatched and not settled
	// Source is SourceHive when hive published the state and SourceDerived when
	// it was computed from provider headroom (older hives).
	Source string
}

// Capacity sources.
const (
	SourceHive    = "hive"
	SourceDerived = "derived"
)

// Report is one read of the gate.
type Report struct {
	Capacity Capacity
	Entries  []Entry
}

// Gate is implemented once per review source. It is read-only.
type Gate interface {
	Report(ctx context.Context) (Report, error)
}

// Status finds the entry for number. A missing entry, or one recorded for a
// different head than head, is not Ready: a verdict on an older head never
// counts. It is Throttled when the pool is throttled, else Pending.
func (r Report) Status(number int, head string) Entry {
	for _, e := range r.Entries {
		if e.Number != number {
			continue
		}
		if head != "" && e.HeadSHA != "" && e.HeadSHA != head {
			break
		}
		return e
	}
	st := Pending
	if r.Capacity.Throttled {
		st = Throttled
	}
	return Entry{Number: number, HeadSHA: head, State: st}
}

// Candidate is one PR competing for a scarce review slot.
type Candidate struct {
	Number       int
	Queued       bool // carries the queue admission label
	CIGreen      bool
	Size         int // changed files or lines; 0 is unknown and sorts last
	Restack      bool
	WaitingSince time.Time
}

// Prioritize orders candidates for review, closest to merge first: queue
// admitted, CI green, small, then longest waiting. Heads about to be
// superseded by a restack go last, and are left out entirely when slots is
// positive, so a review is not spent on them; they are reviewed once, after
// the batch base is stable. It returns at most slots numbers when slots is
// positive.
func Prioritize(cands []Candidate, slots int) []int {
	c := append([]Candidate(nil), cands...)
	sort.SliceStable(c, func(i, j int) bool {
		a, b := c[i], c[j]
		switch {
		case a.Restack != b.Restack:
			return !a.Restack
		case a.Queued != b.Queued:
			return a.Queued
		case a.CIGreen != b.CIGreen:
			return a.CIGreen
		case (a.Size == 0) != (b.Size == 0):
			return a.Size != 0
		case a.Size != b.Size:
			return a.Size < b.Size
		case !a.WaitingSince.Equal(b.WaitingSince):
			return waitsLonger(a.WaitingSince, b.WaitingSince)
		}
		return a.Number < b.Number
	})
	var out []int
	for _, x := range c {
		if slots > 0 && x.Restack {
			continue
		}
		out = append(out, x.Number)
		if slots > 0 && len(out) == slots {
			break
		}
	}
	return out
}

// waitsLonger orders a zero (unknown) time after any known one.
func waitsLonger(a, b time.Time) bool {
	if a.IsZero() || b.IsZero() {
		return !a.IsZero()
	}
	return a.Before(b)
}
