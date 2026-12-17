package app

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/history"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
	"github.com/hivecommons/buzzsaw/internal/panel"
	"github.com/hivecommons/buzzsaw/internal/reviewtime"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

const (
	// backfillWindow is the trailing window each backfilled bucket covers,
	// matching the panel's 24h window value.
	backfillWindow = 24 * time.Hour
	roundDecimals  = 2
)

var (
	storesMu sync.Mutex
	stores   = map[string]*history.Store{}
)

// historyStore returns the shared store for the source, or nil when caching is
// disabled (history needs the cache directory to survive restarts).
func (s Source) historyStore() *history.Store {
	if s.NoCache {
		return nil
	}
	dir := s.CacheDir
	if dir == "" {
		dir = DefaultCacheDir()
	}
	name := strings.NewReplacer("/", "__", ":", "_").Replace(s.Repo + "@" + s.Branch)
	path := filepath.Join(dir, "history", name+".json")
	storesMu.Lock()
	defer storesMu.Unlock()
	if st, ok := stores[path]; ok {
		return st
	}
	st := history.Open(path, history.RetentionFromEnv(), history.MaxBucketsFromEnv())
	stores[path] = st
	return st
}

// backfillBuckets builds the hourly history for the first deploy from data
// the panel already computes: merged PRs and run level timing over the whole
// retention span, plus review clocks. Bucket T holds the 24h window value
// ending at the end of that hour. Stats that cannot be derived (runner queue
// time needs per job data) stay absent, so they render as gaps, not zeros.
func backfillBuckets(ctx context.Context, now time.Time, retention time.Duration, prs []ci.MergedPR, runs []ci.Run, clocks []reviewtime.Clock) map[time.Time]map[string]float64 {
	out := map[time.Time]map[string]float64{}
	cur := now.UTC().Truncate(time.Hour)
	for t := cur.Add(-retention); t.Before(cur); t = t.Add(time.Hour) {
		end := t.Add(time.Hour)
		start := end.Add(-backfillWindow)
		merged := mergedSet{}
		n := 0
		for _, m := range prs {
			if m.MergedAt.After(start) && !m.MergedAt.After(end) {
				merged[m.Number] = true
				n++
			}
		}
		v := map[string]float64{history.MergesPerHr: stats.Round(float64(n)/backfillWindow.Hours(), roundDecimals)}
		var win []ci.Run
		for _, r := range runs {
			if r.CreatedAt.After(start) && !r.CreatedAt.After(end) {
				win = append(win, r)
			}
		}
		if rep, err := measure.Compute(ctx, win, merged); err == nil && rep.Merged.Count > 0 {
			v[history.MinutesPerPR] = rep.Merged.MinutesPerPRP50
			v[history.HeadsPerPR] = rep.Merged.HeadsPerPRMean
		}
		var in []reviewtime.Clock
		for _, c := range clocks {
			if !c.Ended.IsZero() && c.Ended.After(start) && !c.Ended.After(end) {
				in = append(in, c)
			}
		}
		if s, ok := reviewtime.Summarize(in); ok {
			if s.WaitMinutes.N > 0 {
				v[history.ReviewWaitP50] = s.WaitMinutes.P50 + s.ThrottledMinutes.P50
			}
			if s.InReviewMinutes.N > 0 {
				v[history.InReviewP50] = s.InReviewMinutes.P50
			}
			if s.ThrottledShare != nil {
				v[history.ThrottledPct] = *s.ThrottledShare
			}
		}
		out[t] = v
	}
	return out
}

// withReviewTimeAndHistory adds reviewer time, then records the panel stats in
// the history store (backfilling an empty store) and attaches the series.
// Everything here is best effort and read-only toward GitHub and hive.
func (s Source) withReviewTimeAndHistory(ctx context.Context, pn *panel.Panel, ad ci.Adapter, runs []ci.Run, prs []ci.MergedPR, rv *review.Report, now time.Time) {
	store := s.historyStore()
	var spans func(from, to time.Time) ([][2]time.Time, bool)
	if store != nil {
		if rv != nil && rv.Capacity.HeadroomPct >= 0 {
			_ = store.AddThrottleSample(now, rv.Capacity.Throttled)
		}
		spans = store.ThrottleSpans
	}
	var timings []review.Timing
	if hg, ok := s.reviewGate().(*review.HiveGate); ok {
		timings, _ = hg.Timings(ctx)
	}
	var cache ghactions.Cache = ghactions.NopCache{}
	if !s.NoCache {
		dir := s.CacheDir
		if dir == "" {
			dir = DefaultCacheDir()
		}
		cache = ghactions.DirCache{Dir: dir}
	}
	clocks, sampled, total, ok := ReviewClocks(ctx, ad, cache, runs, prs, now, spans, timings)
	sum, known := reviewSummary(clocks, sampled, total)
	pn.WithReviewTime(sum, ok && known)
	if store == nil {
		return
	}
	if store.Empty() {
		s.backfill(ctx, store, ad, now, clocks)
	}
	if err := store.Record(now, pn.HistoryValues()); err != nil {
		return
	}
	pn.WithHistory(store.View(now))
}

// backfill seeds an empty store from run level timing and merged PRs over the
// retention span. A failure leaves the store empty; it is retried next refresh.
func (s Source) backfill(ctx context.Context, store *history.Store, ad ci.Adapter, now time.Time, clocks []reviewtime.Clock) {
	ml, ok := ad.(ci.MergeLister)
	if !ok {
		return
	}
	retention := history.RetentionFromEnv()
	zero := 0
	q := ci.Query{Since: now.Add(-retention - backfillWindow), Until: now, Branch: s.Branch, MaxPages: s.MaxPages, JobBudget: &zero}
	prs, err := ml.MergedPRs(ctx, q)
	if err != nil {
		return
	}
	runs, err := ad.ListRuns(ctx, q)
	if err != nil {
		return
	}
	_ = store.Backfill(now, backfillBuckets(ctx, now, retention, prs, runs, clocks))
}
