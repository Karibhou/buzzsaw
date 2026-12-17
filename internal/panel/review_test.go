package panel

import (
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
)

func TestReviewFromReport(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	r := review.Report{
		Capacity: review.Capacity{HeadroomPct: 7, MinHeadroomPct: 10, Throttled: true},
		Entries: []review.Entry{
			{Number: 1, State: review.Ready},
			{Number: 2, State: review.Throttled},
			{Number: 3, State: review.Pending, WaitingSince: now.Add(-90 * time.Minute)},
		},
	}
	got := ReviewFromReport(r, now)
	if got.Ready != 1 || got.Throttled != 1 || got.Pending != 1 || got.OldestWaitSeconds != 5400 || !got.PoolThrottled || *got.HeadroomPct != 7 {
		t.Fatalf("%+v", got)
	}
	var p Panel
	p.Scoreboard = &Scoreboard{}
	p.WithReview(got)
	if p.Review == nil || p.Scoreboard.Review == nil {
		t.Fatal("review must appear on the panel and the scoreboard")
	}
	unknown := ReviewFromReport(review.Report{Capacity: review.Capacity{HeadroomPct: review.Unknown}}, now)
	if unknown.HeadroomPct != nil {
		t.Fatal("unknown headroom must be null")
	}
}
