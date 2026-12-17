package reviewtime

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

func at(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }

func green(end int) []Check { return []Check{{Name: "build", Completed: at(end), Green: true}} }

func mp(m int) *time.Duration { d := time.Duration(m) * time.Minute; return &d }

func eq(a, b *time.Duration) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func TestCompute(t *testing.T) {
	five := func(from int) []time.Time {
		var out []time.Time
		for i := 0; i < 5; i++ {
			out = append(out, at(from+i))
		}
		return out
	}
	tests := []struct {
		name      string
		head      Head
		now       int
		state     string
		wait      *time.Duration
		throttled *time.Duration
		inReview  *time.Duration
		open      bool
		estimated bool
		partial   bool
	}{
		{name: "ci running is not review wait", head: Head{Checks: []Check{{Name: "a", Completed: at(5), Green: true}, {Name: "b"}}}, now: 60, state: StateCIRunning},
		{name: "ci failed is not review wait", head: Head{Checks: []Check{{Name: "a", Completed: at(5)}}}, now: 60, state: StateCIFailed},
		{name: "no checks is unknown not zero", head: Head{Starts: []time.Time{at(3)}}, now: 60, state: StateUnknown},
		{name: "pending while open", head: Head{Checks: green(10)}, now: 25, state: StateReviewPending, wait: mp(15), open: true},
		{name: "review requested before CI done does not count", head: Head{Checks: green(30), RequestedAt: at(5), Starts: five(40), Dones: five(50)}, now: 90, state: StateReviewed, wait: mp(10), inReview: mp(14)},
		{name: "request after CI starts the clock later", head: Head{Checks: green(10), RequestedAt: at(20), Starts: five(30), Dones: five(40)}, now: 90, state: StateReviewed, wait: mp(10), inReview: mp(14)},
		{name: "CI re-run moves eligibility to the re-run end", head: Head{Checks: []Check{{Name: "a", Completed: at(10), Green: true}, {Name: "b", Completed: at(25), Green: true}}, Starts: five(35), Dones: five(45)}, now: 90, state: StateReviewed, wait: mp(10), inReview: mp(14)},
		{name: "review started before CI done has zero wait", head: Head{Checks: green(20), Starts: five(10), Dones: five(30)}, now: 90, state: StateReviewed, wait: mp(0), inReview: mp(24)},
		{name: "throttled interval is separate", head: Head{Checks: green(10), ThrottleKnown: true, Throttled: []Interval{{at(12), at(22)}, {at(20), at(26)}}, Starts: five(30), Dones: five(40)}, now: 90, state: StateReviewed, wait: mp(6), throttled: mp(14), inReview: mp(14)},
		{name: "throttled outside the wait is ignored", head: Head{Checks: green(10), ThrottleKnown: true, Throttled: []Interval{{at(0), at(5)}, {at(50), at(60)}}, Starts: five(20), Dones: five(30)}, now: 90, state: StateReviewed, wait: mp(10), throttled: mp(0), inReview: mp(14)},
		{name: "currently throttled", head: Head{Checks: green(10), ThrottleKnown: true, Throttled: []Interval{{at(15), at(100)}}}, now: 30, state: StateReviewThrottled, wait: mp(5), throttled: mp(15), open: true},
		{name: "unknown throttle split keeps whole wait", head: Head{Checks: green(10), Starts: five(20), Dones: five(30)}, now: 90, state: StateReviewed, wait: mp(10), inReview: mp(14)},
		{name: "five perspectives: wait to first start, in review to last done", head: Head{Checks: green(0), Starts: []time.Time{at(7), at(3), at(5), at(9), at(4)}, Dones: []time.Time{at(15), at(20), at(18), at(25), at(22)}}, now: 90, state: StateReviewed, wait: mp(3), inReview: mp(22)},
		{name: "in review while perspectives outstanding", head: Head{Checks: green(0), Starts: five(5), Dones: []time.Time{at(12), at(14)}}, now: 20, state: StateInReview, wait: mp(5), inReview: mp(15), open: true},
		{name: "new push mid review is partial", head: Head{Checks: green(0), Starts: five(5), Dones: []time.Time{at(12)}, SupersededAt: at(18)}, now: 90, state: StateSupersededInReview, wait: mp(5), inReview: mp(13), partial: true},
		{name: "new push while pending closes the wait", head: Head{Checks: green(0), SupersededAt: at(40)}, now: 90, state: StateSupersededPending, wait: mp(40)},
		{name: "comments only: start is estimated from first done", head: Head{Checks: green(0), Dones: []time.Time{at(20), at(22), at(24), at(26), at(28)}}, now: 90, state: StateReviewed, wait: mp(20), inReview: mp(8), estimated: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := Compute(tc.head, at(tc.now))
			if c.State != tc.state || !eq(c.Wait, tc.wait) || !eq(c.Throttled, tc.throttled) || !eq(c.InReview, tc.inReview) ||
				c.Open != tc.open || c.Estimated != tc.estimated || c.Partial != tc.partial {
				t.Fatalf("got %+v want state=%s wait=%v thr=%v inr=%v open=%v est=%v partial=%v", c, tc.state, tc.wait, tc.throttled, tc.inReview, tc.open, tc.estimated, tc.partial)
			}
			if (tc.wait == nil) != (c.EligibleAt == nil) {
				t.Fatalf("eligible_at presence mismatch: %+v", c)
			}
		})
	}
}

func TestComputeResetsPerHead(t *testing.T) {
	five := []time.Time{at(30), at(30), at(30), at(30), at(30)}
	old := Compute(Head{SHA: "a", Checks: green(0), Starts: five, Dones: five, SupersededAt: at(50)}, at(90))
	next := Compute(Head{SHA: "b", Checks: green(60), Starts: []time.Time{at(65)}}, at(70))
	if old.SHA == next.SHA || !eq(next.Wait, mp(5)) || next.State != StateInReview {
		t.Fatalf("new head must start fresh clocks: old=%+v next=%+v", old, next)
	}
}

func TestSummarize(t *testing.T) {
	five := func(from, span int) []time.Time {
		out := make([]time.Time, 5)
		for i := range out {
			out[i] = at(from + span)
		}
		return out
	}
	clocks := []Clock{
		Compute(Head{Checks: green(0), ThrottleKnown: true, Throttled: []Interval{{at(0), at(10)}}, Starts: five(20, 0), Dones: five(20, 10)}, at(100)),
		Compute(Head{Checks: green(0), ThrottleKnown: true, Starts: five(10, 0), Dones: five(10, 20)}, at(100)),
		Compute(Head{Checks: green(0)}, at(100)),
		Compute(Head{}, at(100)),
	}
	s, ok := Summarize(clocks)
	if !ok || s.Heads != 3 || s.Open != 1 || s.WaitMinutes.N != 2 {
		t.Fatalf("%+v", s)
	}
	if s.ThrottledShare == nil || *s.ThrottledShare != 0.3333 {
		t.Fatalf("throttled share %v, want 0.3333 (10 of 30 wait minutes)", s.ThrottledShare)
	}
	if _, ok := Summarize([]Clock{Compute(Head{}, at(1))}); ok {
		t.Fatal("no data must be unknown, not zero")
	}
	est := Compute(Head{Checks: green(0), Dones: five(10, 0)}, at(100))
	if s, _ := Summarize([]Clock{est}); s.Label != LabelEstimate {
		t.Fatalf("label %q", s.Label)
	}
}
