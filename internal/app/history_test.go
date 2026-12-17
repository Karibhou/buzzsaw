package app

import (
	"context"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/history"
)

func TestBackfillBuckets(t *testing.T) {
	now := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)
	hr := func(ago int) time.Time {
		return now.Truncate(time.Hour).Add(-time.Duration(ago) * time.Hour).Add(10 * time.Minute)
	}
	prs := []ci.MergedPR{{Number: 1, MergedAt: hr(2)}, {Number: 2, MergedAt: hr(2)}, {Number: 3, MergedAt: hr(30)}}
	job := ci.Job{Name: "j", Conclusion: ci.ConclusionSuccess, StartedAt: hr(3), CompletedAt: hr(3).Add(10 * time.Minute)}
	runs := []ci.Run{
		{ID: 1, HeadSHA: "a", CreatedAt: hr(3), PRs: []ci.PRRef{{Number: 1}}, Jobs: []ci.Job{job}},
		{ID: 2, HeadSHA: "b", CreatedAt: hr(3), PRs: []ci.PRRef{{Number: 2}}, Jobs: []ci.Job{job}},
	}
	got := backfillBuckets(context.Background(), now, 4*time.Hour, prs, runs, nil)
	if len(got) != 4 {
		t.Fatalf("buckets %d", len(got))
	}
	cur := now.Truncate(time.Hour)
	// The bucket two hours ago ends after the two merges and inside 24h of them.
	b := got[cur.Add(-2*time.Hour)]
	if b[history.MergesPerHr] != 0.08 || b[history.MinutesPerPR] != 10 || b[history.HeadsPerPR] != 1 {
		t.Fatalf("%v", b)
	}
	if _, ok := b[history.QueueP50]; ok {
		t.Fatal("queue time cannot be backfilled and must stay absent")
	}
	if _, ok := b[history.ReviewWaitP50]; ok {
		t.Fatal("review wait without clocks must stay absent")
	}
	if got[cur.Add(-4*time.Hour)][history.MergesPerHr] != 0 {
		t.Fatalf("earlier bucket %v", got[cur.Add(-4*time.Hour)])
	}
}
