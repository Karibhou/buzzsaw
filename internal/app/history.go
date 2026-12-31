package app

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/history"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
	"github.com/hivecommons/buzzsaw/internal/oplog"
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
	stores   = map[string]*heldStore{}

	historyErrsMu sync.Mutex
	historyErrs   = map[string]uint64{}
)

// heldStore is an open history store with what PruneTelemetry needs to decide
// whether to keep it.
type heldStore struct {
	*history.Store
	repo string
	used time.Time
}

func (h *heldStore) heldRepo() string    { return h.repo }
func (h *heldStore) heldUsed() time.Time { return h.used }

// historyLogf logs history store write failures; tests may redirect it.
var historyLogf = oplog.Errorf

// noteHistoryError records one failed history store write for the source's
// repo: the panel keeps serving without its trend series, so the failure must
// stay visible in the log and in /metrics rather than vanishing. Only a repo
// whose panel has computed at least once reaches a store write, so the repo
// set cannot be grown by requests that never resolve.
func (s Source) noteHistoryError(err error) {
	historyErrsMu.Lock()
	historyErrs[s.Repo]++
	historyErrsMu.Unlock()
	historyLogf("history write failed repo=%s: %v", s.Repo, err)
}

// HistoryWriteErrors returns a snapshot of the per-repo history store write
// failure counts, for the /metrics exposition.
func HistoryWriteErrors() map[string]uint64 {
	historyErrsMu.Lock()
	defer historyErrsMu.Unlock()
	out := make(map[string]uint64, len(historyErrs))
	for r, n := range historyErrs {
		out[r] = n
	}
	return out
}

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
	st := stores[path]
	if st == nil {
		st = &heldStore{Store: history.Open(path, history.RetentionFromEnv(), history.MaxBucketsFromEnv()), repo: s.Repo}
		stores[path] = st
	}
	st.used = time.Now()
	return st.Store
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
// the history store (backfilling an empty store) and attaches the series. It
// returns the head clocks it read (nil when there was no review source), so
// the caller can record the per-change stage samples from the same refresh.
// Everything here is best effort and read-only toward GitHub and hive. A
// history write failure does not fail the panel: it is logged and counted
// (noteHistoryError) and the panel serves without its history series.
func (s Source) withReviewTimeAndHistory(ctx context.Context, pn *panel.Panel, ad ci.Adapter, runs []ci.Run, prs []ci.MergedPR, rv *review.Report, now time.Time) []reviewtime.Clock {
	store := s.historyStore()
	var spans func(from, to time.Time) ([][2]time.Time, bool)
	if store != nil {
		if rv != nil && rv.Capacity.HeadroomPct >= 0 {
			if err := store.AddThrottleSample(now, rv.Capacity.Throttled); err != nil {
				s.noteHistoryError(err)
			}
		}
		spans = store.ThrottleSpans
	}
	var timings []review.Timing
	if hg, ok := s.reviewGate().(*review.HiveGate); ok {
		var terr error
		timings, terr = hg.Timings(ctx)
		if terr != nil {
			// Best effort: an unreachable hive URL leaves the review clock on
			// estimation; the failure is counted and logged so it does not
			// look like absent timing data.
			s.noteEnrichError(enrichReviewTimings, terr)
		}
	}
	var cache diskcache.Cache = diskcache.NopCache{}
	if !s.NoCache {
		dir := s.CacheDir
		if dir == "" {
			dir = DefaultCacheDir()
		}
		cache = diskcache.DirCache{Dir: dir}
	}
	clocks, sampled, total, ok := ReviewClocks(ctx, ad, cache, runs, prs, now, spans, timings)
	sum, known := reviewSummary(clocks, sampled, total)
	pn.WithReviewTime(sum, ok && known)
	if store == nil {
		return clocks
	}
	if store.Empty() {
		s.backfill(ctx, store, ad, now, clocks)
	}
	if err := store.Record(now, pn.HistoryValues()); err != nil {
		s.noteHistoryError(err)
		return clocks
	}
	pn.WithHistory(store.View(now))
	return clocks
}

// backfill seeds an empty store from run level timing and merged PRs over the
// retention span. A failure leaves the store empty; it is retried next refresh
// and counted, so a backfill that keeps failing stays visible instead of
// looking like a new deployment.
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
	if err := store.Backfill(now, backfillBuckets(ctx, now, retention, prs, runs, clocks)); err != nil {
		s.noteHistoryError(err)
	}
}
