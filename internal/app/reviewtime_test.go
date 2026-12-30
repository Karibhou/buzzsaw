package app

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
	"github.com/hivecommons/buzzsaw/internal/reviewtime"
	"github.com/hivecommons/buzzsaw/internal/testutil"
)

var clockT0 = time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

// at is clockT0 plus a number of minutes.
func at(min int) time.Time { return clockT0.Add(time.Duration(min) * time.Minute) }

// stubReviewSource serves fixed review evidence and counts the reads.
type stubReviewSource struct {
	histAdapter
	checks              map[string][]ci.CheckRun
	events              []ci.ReviewEvent
	checksErr, eventErr error
	eventReads          []int
}

func (s *stubReviewSource) CheckRuns(_ context.Context, sha string) ([]ci.CheckRun, error) {
	return s.checks[sha], s.checksErr
}

func (s *stubReviewSource) ReviewEvents(_ context.Context, n int) ([]ci.ReviewEvent, error) {
	s.eventReads = append(s.eventReads, n)
	return s.events, s.eventErr
}

var _ ci.ReviewSource = (*stubReviewSource)(nil)

func wantMinutes(t *testing.T, what string, got *time.Duration, want int) {
	t.Helper()
	if got == nil || *got != time.Duration(want)*time.Minute {
		t.Errorf("%s = %v, want %dm", what, got, want)
	}
}

// Events belong to the head whose SHA they carry, the review's own check never
// delays eligibility, and a newer push ends the older head's review.
func TestReviewClocksPerHead(t *testing.T) {
	t.Setenv(ReviewExcludeEnv, "")
	const oldSHA, newSHA = "aaaaaaaaaaaa", "bbbbbbbbbbbb"
	src := &stubReviewSource{
		checks: map[string][]ci.CheckRun{
			oldSHA: {
				{Name: "build", Conclusion: ci.ConclusionSuccess, CompletedAt: at(10)},
				{Name: "Hive Review", Conclusion: "failure", CompletedAt: at(50)},
			},
			newSHA: {{Name: "build", Conclusion: ci.ConclusionSuccess, CompletedAt: at(70)}},
		},
		events: []ci.ReviewEvent{
			{HeadSHA: oldSHA[:minSHAPrefix], Kind: ci.ReviewDone, At: at(30)},
			{HeadSHA: newSHA, Kind: ci.ReviewStarted, At: at(80)},
		},
	}
	for i := range reviewtime.DefaultPerspectives {
		src.events = append(src.events, ci.ReviewEvent{HeadSHA: newSHA, Kind: ci.ReviewDone, At: at(90 + i)})
	}
	runs := []ci.Run{
		{HeadSHA: oldSHA, CreatedAt: at(0), PRs: []ci.PRRef{{Number: 7}}},
		{HeadSHA: newSHA, CreatedAt: at(60), PRs: []ci.PRRef{{Number: 7}}},
	}
	prs := []ci.MergedPR{{Number: 7, MergedAt: at(120)}}
	cache := diskcache.DirCache{Dir: t.TempDir()}

	check := func() {
		t.Helper()
		clocks, sampled, total, ok := ReviewClocks(context.Background(), src, cache, runs, prs, at(180), nil, nil)
		if !ok || sampled != 1 || total != 1 || len(clocks) != 2 {
			t.Fatalf("clocks %d sampled %d of %d ok %v", len(clocks), sampled, total, ok)
		}
		older, newer := clocks[0], clocks[1]
		if older.State != reviewtime.StateSupersededInReview || !older.Estimated || !older.Partial {
			t.Errorf("older head = %+v", older)
		}
		wantMinutes(t, "older wait", older.Wait, 20)
		wantMinutes(t, "older in review", older.InReview, 30)
		if newer.State != reviewtime.StateReviewed || newer.Estimated {
			t.Errorf("newer head = %+v", newer)
		}
		wantMinutes(t, "newer wait", newer.Wait, 10)
		wantMinutes(t, "newer in review", newer.InReview, 14)
	}
	check()

	// Cached evidence gives the same clocks without a read, even with no
	// fetch budget left.
	t.Setenv(ReviewMaxPRsEnv, "0")
	check()
	if len(src.eventReads) != 1 {
		t.Errorf("event reads = %v, want one", src.eventReads)
	}
}

func TestReviewClocksFetchBudgetTakesNewestMerge(t *testing.T) {
	t.Setenv(ReviewMaxPRsEnv, "1")
	src := &stubReviewSource{}
	prs := []ci.MergedPR{{Number: 1, MergedAt: at(1)}, {Number: 2, MergedAt: at(2)}}
	runs := []ci.Run{
		{HeadSHA: "aaaaaaaa", CreatedAt: at(0), PRs: []ci.PRRef{{Number: 1}}},
		{HeadSHA: "bbbbbbbb", CreatedAt: at(0), PRs: []ci.PRRef{{Number: 2}}},
	}
	_, sampled, total, _ := ReviewClocks(context.Background(), src, diskcache.NopCache{}, runs, prs, at(3), nil, nil)
	if sampled != 1 || total != 2 || len(src.eventReads) != 1 || src.eventReads[0] != 2 {
		t.Fatalf("sampled %d of %d, reads %v, want only PR 2", sampled, total, src.eventReads)
	}
}

// A failed read leaves the PR out of the sample and out of the cache.
func TestReviewClocksFailedReadIsNotCached(t *testing.T) {
	down := errors.New("down")
	for name, src := range map[string]*stubReviewSource{
		"events": {eventErr: down},
		"checks": {checksErr: down},
	} {
		t.Run(name, func(t *testing.T) {
			cache := diskcache.DirCache{Dir: t.TempDir()}
			runs := []ci.Run{{HeadSHA: "aaaaaaaa", CreatedAt: at(0), PRs: []ci.PRRef{{Number: 1}}}}
			prs := []ci.MergedPR{{Number: 1, MergedAt: at(1)}}
			for range 2 {
				clocks, sampled, _, ok := ReviewClocks(context.Background(), src, cache, runs, prs, at(2), nil, nil)
				if ok || sampled != 0 || len(clocks) != 0 {
					t.Fatalf("clocks %d sampled %d ok %v, want nothing", len(clocks), sampled, ok)
				}
			}
			if len(src.eventReads) != 2 {
				t.Errorf("event reads = %v, want a retry", src.eventReads)
			}
		})
	}
}

// Hive timing for the same PR and head overrides the local throttle history.
func TestClocksForHiveTimingAndThrottle(t *testing.T) {
	t.Setenv(ReviewExcludeEnv, "")
	const sha = "aaaaaaaaaaaa"
	ev := prEvidence{Heads: []headEvidence{{
		SHA:      sha,
		PushedAt: at(0),
		Checks:   []ci.CheckRun{{Name: "build", Conclusion: ci.ConclusionSuccess, CompletedAt: at(10)}},
		Events:   []ci.ReviewEvent{{HeadSHA: sha, Kind: ci.ReviewStarted, At: at(50)}},
	}}}
	spans := func(time.Time, time.Time) ([][2]time.Time, bool) {
		return [][2]time.Time{{at(25), at(35)}}, true
	}
	unknown := func(time.Time, time.Time) ([][2]time.Time, bool) { return nil, false }
	timing := func(number int, throttled [][2]time.Time) []review.Timing {
		return []review.Timing{{Number: number, HeadSHA: sha[:minSHAPrefix], RequestedAt: at(20), Throttled: throttled}}
	}
	const noSplit = -1
	tests := []struct {
		name            string
		spans           func(time.Time, time.Time) ([][2]time.Time, bool)
		timings         []review.Timing
		wait, throttled int
	}{
		{"local spans", spans, nil, 30, 10},
		{"unknown history", unknown, nil, 40, noSplit},
		{"other PR ignored", spans, timing(8, [][2]time.Time{{at(20), at(45)}}), 30, 10},
		{"hive request time keeps local spans", spans, timing(7, nil), 20, 10},
		{"hive spans replace local spans", spans, timing(7, [][2]time.Time{{at(20), at(45)}}), 5, 25},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clocks := clocksFor(ev, 7, at(60), tt.spans, tt.timings)
			if len(clocks) != 1 {
				t.Fatalf("clocks = %d", len(clocks))
			}
			wantMinutes(t, "wait", clocks[0].Wait, tt.wait)
			if tt.throttled == noSplit {
				if clocks[0].Throttled != nil {
					t.Errorf("throttled = %v, want unknown", *clocks[0].Throttled)
				}
				return
			}
			wantMinutes(t, "throttled", clocks[0].Throttled, tt.throttled)
		})
	}
}

// An invalid BUZZSAW_REVIEW_TIME_MAX_PRS keeps the default fetch budget (the
// sample is still taken) and logs one warning naming the knob, the rejected
// value and the default kept.
func TestReviewClocksInvalidBudgetKeepsDefaultAndWarns(t *testing.T) {
	t.Setenv(ReviewMaxPRsEnv, "bogus")
	log, restore := testutil.CaptureLog()
	defer restore()
	src := &stubReviewSource{}
	prs := []ci.MergedPR{{Number: 1, MergedAt: at(1)}}
	runs := []ci.Run{{HeadSHA: "aaaaaaaa", CreatedAt: at(0), PRs: []ci.PRRef{{Number: 1}}}}
	_, sampled, total, _ := ReviewClocks(context.Background(), src, diskcache.NopCache{}, runs, prs, at(2), nil, nil)
	if sampled != 1 || total != 1 {
		t.Fatalf("sampled %d of %d, want the default budget to sample the one PR", sampled, total)
	}
	testutil.WantWarns(t, log, 1, ReviewMaxPRsEnv, "bogus", "keeping default "+strconv.Itoa(defaultReviewMaxPRs))
}
