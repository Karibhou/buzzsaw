package app

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
	"github.com/hivecommons/buzzsaw/internal/panics"
	"github.com/hivecommons/buzzsaw/internal/reviewtime"
)

const (
	// ReviewMaxPRsEnv bounds uncached per PR review evidence fetches per refresh.
	ReviewMaxPRsEnv     = "BUZZSAW_REVIEW_TIME_MAX_PRS"
	defaultReviewMaxPRs = 150
	// ReviewExcludeEnv lists check name substrings that are the review itself,
	// not CI, so they never delay review eligibility.
	ReviewExcludeEnv     = "BUZZSAW_REVIEW_CHECK_EXCLUDE"
	defaultReviewExclude = "review"
	reviewWorkers        = 8
	minSHAPrefix         = 7
	evidenceVersion      = "v1"
)

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n >= 0 {
		return n
	}
	return def
}

// headEvidence is the cached read-only evidence for one head of a merged PR.
type headEvidence struct {
	SHA      string           `json:"sha"`
	PushedAt time.Time        `json:"pushed_at"`
	Checks   []ci.CheckRun    `json:"checks"`
	Events   []ci.ReviewEvent `json:"events"`
}

type prEvidence struct {
	Heads []headEvidence `json:"heads"`
}

func sameSHA(a, b string) bool {
	if len(a) < minSHAPrefix || len(b) < minSHAPrefix {
		return false
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// prHeads orders the heads seen in runs for one PR by push time (first run).
func prHeads(runs []ci.Run, number int) []headEvidence {
	first := map[string]time.Time{}
	for _, r := range runs {
		for _, p := range r.PRs {
			if p.Number != number {
				continue
			}
			if t, ok := first[r.HeadSHA]; !ok || r.CreatedAt.Before(t) {
				first[r.HeadSHA] = r.CreatedAt
			}
		}
	}
	out := make([]headEvidence, 0, len(first))
	for sha, t := range first {
		out = append(out, headEvidence{SHA: sha, PushedAt: t})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PushedAt.Before(out[j].PushedAt) })
	return out
}

func isGreen(c string) bool {
	return c == ci.ConclusionSuccess || c == "neutral" || c == ci.ConclusionSkipped
}

func excluded(name string) bool {
	v := os.Getenv(ReviewExcludeEnv)
	if v == "" {
		v = defaultReviewExclude
	}
	for _, x := range strings.Split(strings.ToLower(v), ",") {
		if x = strings.TrimSpace(x); x != "" && strings.Contains(strings.ToLower(name), x) {
			return true
		}
	}
	return false
}

// clocksFor builds the clock of every head of one PR. spans reads throttle
// history; timings is hive's optional per head timing, matched by head SHA.
func clocksFor(ev prEvidence, number int, now time.Time, spans func(from, to time.Time) ([][2]time.Time, bool), timings []review.Timing) []reviewtime.Clock {
	var out []reviewtime.Clock
	for i, h := range ev.Heads {
		head := reviewtime.Head{SHA: h.SHA}
		if i+1 < len(ev.Heads) {
			head.SupersededAt = ev.Heads[i+1].PushedAt
		}
		for _, c := range h.Checks {
			if excluded(c.Name) {
				continue
			}
			head.Checks = append(head.Checks, reviewtime.Check{Name: c.Name, Completed: c.CompletedAt, Green: isGreen(c.Conclusion)})
		}
		for _, e := range h.Events {
			if !sameSHA(e.HeadSHA, h.SHA) {
				continue
			}
			if e.Kind == ci.ReviewStarted {
				head.Starts = append(head.Starts, e.At)
			} else {
				head.Dones = append(head.Dones, e.At)
			}
		}
		if spans != nil {
			if sp, known := spans(h.PushedAt, now); known {
				head.ThrottleKnown = true
				for _, s := range sp {
					head.Throttled = append(head.Throttled, reviewtime.Interval{Start: s[0], End: s[1]})
				}
			}
		}
		for _, t := range timings {
			if t.Number != number || !sameSHA(t.HeadSHA, h.SHA) {
				continue
			}
			head.RequestedAt = t.RequestedAt
			head.Starts = append(head.Starts, t.Starts...)
			head.Dones = append(head.Dones, t.Dones...)
			if t.Throttled != nil {
				head.ThrottleKnown, head.Throttled = true, nil
				for _, s := range t.Throttled {
					head.Throttled = append(head.Throttled, reviewtime.Interval{Start: s[0], End: s[1]})
				}
			}
		}
		out = append(out, reviewtime.Compute(head, now))
	}
	return out
}

// ReviewClocks reads review evidence for the merged PRs (read-only GitHub REST
// through ci.ReviewSource, closed PR evidence cached) and returns the head
// clocks. ok is false when the adapter has no review source or nothing could
// be read. sampled and total report coverage of the merged PR list.
func ReviewClocks(ctx context.Context, ad ci.Adapter, cache diskcache.Cache, runs []ci.Run, prs []ci.MergedPR, now time.Time,
	spans func(from, to time.Time) ([][2]time.Time, bool), timings []review.Timing) (clocks []reviewtime.Clock, sampled, total int, ok bool) {
	rs, isSrc := ad.(ci.ReviewSource)
	if !isSrc || len(prs) == 0 {
		return nil, 0, len(prs), false
	}
	sorted := append([]ci.MergedPR(nil), prs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].MergedAt.After(sorted[j].MergedAt) })
	budget := envInt(ReviewMaxPRsEnv, defaultReviewMaxPRs)
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, reviewWorkers)
	for _, m := range sorted {
		key := fmt.Sprintf("reviewev-%s/%s/%d", evidenceVersion, ad.Repo(), m.Number)
		var ev prEvidence
		cached := cache.Load(key, &ev)
		mu.Lock()
		if !cached {
			if budget == 0 {
				mu.Unlock()
				continue
			}
			budget--
		}
		mu.Unlock()
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// A panicking worker skips its PR like a failed evidence fetch
			// (the summary then reports fewer sampled PRs) instead of
			// killing the process: this pool has no error path to fold
			// into, and review time is best effort.
			var panicked error
			defer panics.Recover(&panicked, fmt.Sprintf("review evidence for PR %d", m.Number))
			if !cached {
				var err error
				if ev, err = fetchEvidence(ctx, rs, runs, m.Number); err != nil {
					return
				}
				cache.Save(key, ev)
			}
			cs := clocksFor(ev, m.Number, now, spans, timings)
			mu.Lock()
			clocks, sampled = append(clocks, cs...), sampled+1
			mu.Unlock()
		}()
	}
	wg.Wait()
	return clocks, sampled, len(prs), sampled > 0
}

func fetchEvidence(ctx context.Context, rs ci.ReviewSource, runs []ci.Run, number int) (prEvidence, error) {
	ev := prEvidence{Heads: prHeads(runs, number)}
	if len(ev.Heads) == 0 {
		return ev, nil
	}
	events, err := rs.ReviewEvents(ctx, number)
	if err != nil {
		return ev, err
	}
	for i := range ev.Heads {
		if ev.Heads[i].Checks, err = rs.CheckRuns(ctx, ev.Heads[i].SHA); err != nil {
			return ev, err
		}
		for _, e := range events {
			if sameSHA(e.HeadSHA, ev.Heads[i].SHA) {
				ev.Heads[i].Events = append(ev.Heads[i].Events, e)
			}
		}
	}
	return ev, nil
}

// reviewSummary summarizes clocks and stamps PR coverage.
func reviewSummary(clocks []reviewtime.Clock, sampled, total int) (reviewtime.Summary, bool) {
	s, ok := reviewtime.Summarize(clocks)
	s.PRsSampled, s.PRsTotal = sampled, total
	return s, ok
}

// fakeMerged adapts a merged set to measure.PRSource for backfill.
type mergedSet map[int]bool

func (m mergedSet) PullRequest(_ context.Context, n int) (ci.PullRequest, error) {
	return ci.PullRequest{Number: n, Merged: m[n]}, nil
}

var _ measure.PRSource = mergedSet(nil)
