package server

import (
	"context"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/envknob"
	"github.com/hivecommons/buzzsaw/internal/panel"
)

const (
	// PanelRefreshEnv sets the background refresh interval as a Go duration.
	PanelRefreshEnv = "BUZZSAW_PANEL_REFRESH"
	// PanelCacheMaxEnv sets the maximum number of cached panel entries.
	PanelCacheMaxEnv = "BUZZSAW_PANEL_CACHE_MAX"
	// ServeRepoEnv lists the configured repos for serve, comma separated.
	ServeRepoEnv          = "BUZZSAW_SERVE_REPO"
	defaultPanelRefresh   = 10 * time.Minute
	defaultPanelCacheMax  = 256
	panelIdleTTL          = time.Hour
	panelRefreshTimeout   = 30 * time.Minute
	staleAfterIntervals   = 2
	stateWarming          = "warming"
	stateFresh            = "fresh"
	stateStale            = "stale"
	phaseQuick, phaseFull = "quick", "full"
)

// PanelRefreshInterval reads the refresh interval from the environment. A
// value that cannot be used keeps the default and warns once per value.
func PanelRefreshInterval() time.Duration {
	return envknob.PositiveDuration(PanelRefreshEnv, defaultPanelRefresh)
}

// PanelCacheMax reads the entry cap from the environment. /v1/panel is
// unauthenticated, so the cache bounds how many distinct panels one caller
// can keep resident; the default is an estimate with headroom for a dashboard
// polling several repos with several windows each. A value that cannot be
// used keeps the default and warns once per value.
func PanelCacheMax() int {
	return envknob.PositiveInt(PanelCacheMaxEnv, defaultPanelCacheMax)
}

// Option customises New.
type Option func(**panelCache)

// WithPanelCache makes /v1/panel serve the last computed result and refresh it
// in the background every interval until ctx is cancelled. Each of repos (the
// configured repos, as OWNER/REPO) gets a pinned entry that refreshes from
// startup, is never evicted, and is the only kind of entry /readyz counts.
func WithPanelCache(ctx context.Context, interval time.Duration, repos ...string) Option {
	return func(pc **panelCache) {
		*pc = &panelCache{ctx: ctx, interval: interval, max: PanelCacheMax(), entries: map[string]*panelEntry{}, repos: repos}
	}
}

// ParseRepos splits a comma separated list of OWNER/REPO and validates each.
func ParseRepos(list string) ([]string, error) {
	var out []string
	for _, r := range strings.Split(list, ",") {
		if r = strings.TrimSpace(r); r == "" {
			continue
		}
		if err := validateRepo(r); err != nil {
			return nil, fmt.Errorf("%q: %w", r, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// configuredKey is the cache key a plain /v1/panel?repo=REPO request uses, so
// such a request shares the pinned entry instead of adding another.
func configuredKey(repo string) string {
	return panelKey(app.Source{Repo: repo}, diagnose.Options{})
}

type panelEntry struct {
	src         app.Source
	opts        diagnose.Options
	p           *panel.Panel
	phase       string
	computedAt  time.Time
	lastErr     string
	refreshErrs uint64
	lastReq     time.Time
	lastTry     time.Time
	refreshing  bool
	configured  bool
}

type panelCache struct {
	ctx      context.Context
	interval time.Duration
	max      int
	mu       sync.Mutex
	entries  map[string]*panelEntry
	repos    []string
	ticking  bool
	// panics counts panics recovered on the background refresh and tick
	// goroutines. It lives on the cache, not an entry, so an evicted entry
	// does not take its count with it.
	panics atomic.Uint64
}

// seed pins an entry per configured repo and starts refreshing it, so a
// first-refresh failure shows up in /readyz without any caller.
func (c *panelCache) seed(b Backend) {
	if len(c.repos) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.startTicking(b)
	for _, r := range c.repos {
		e := &panelEntry{src: app.Source{Repo: r}, configured: true, lastReq: time.Now()}
		c.entries[configuredKey(r)] = e
		c.start(b, e)
	}
}

// startTicking must be called with c.mu held.
func (c *panelCache) startTicking(b Backend) {
	if !c.ticking {
		c.ticking = true
		go c.tick(b)
	}
}

// get never blocks on GitHub: it returns the cached panel (or a warming
// placeholder) and starts a single-flight background refresh when due.
func (c *panelCache) get(b Backend, key string, src app.Source, opts diagnose.Options) panel.Panel {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.startTicking(b)
	e := c.entries[key]
	if e == nil {
		c.evict()
		e = &panelEntry{src: src, opts: opts}
		c.entries[key] = e
	}
	e.lastReq = time.Now()
	if !e.refreshing && time.Since(e.lastTry) >= c.interval {
		c.start(b, e)
	}
	return c.snapshot(e)
}

// evict must be called with c.mu held before inserting a new entry. It
// removes the least recently requested entry once the cache is at cap, so a
// caller requesting unlimited distinct repos cannot grow the entry map (and
// with it the /metrics exposition) without bound; requests keep an entry
// alive, so eviction follows request recency, not insertion order. An entry
// evicted mid-refresh is safe: its goroutine publishes to the detached entry
// and never touches the map. Configured (pinned) entries are never evicted.
func (c *panelCache) evict() {
	if c.max <= 0 || len(c.entries) < c.max {
		return
	}
	var oldestKey string
	var oldest time.Time
	for k, e := range c.entries {
		if e.configured {
			continue
		}
		if oldestKey == "" || e.lastReq.Before(oldest) {
			oldestKey, oldest = k, e.lastReq
		}
	}
	if oldestKey != "" {
		delete(c.entries, oldestKey)
		c.pruneTelemetry()
	}
}

// pruneTelemetry must be called with c.mu held. It drops the per-repo state
// the app package holds for repos that no longer have an entry, so the cap and
// the idle sweep bound that state too. A refresh still running for an evicted
// entry can add its repo back; the next sweep drops it again.
func (c *panelCache) pruneTelemetry() {
	live := make(map[string]bool, len(c.entries))
	for _, e := range c.entries {
		live[e.src.Repo] = true
	}
	app.PruneTelemetry(live, c.max)
}

// panelKey is the cache key for /v1/panel: the semantic panel identity (every
// query parameter the endpoint reads), not the raw query string, so an
// unknown or stray parameter cannot create a second cache entry, with a
// second background refresh, for the same panel.
func panelKey(src app.Source, opts diagnose.Options) string {
	return strings.Join([]string{src.Repo, src.Branch, src.Since, src.Until,
		strconv.Itoa(src.MaxPages), strconv.Itoa(opts.ReplayPRs), strconv.Itoa(opts.MinSamples)}, "\x00")
}

// panels returns at most one computed panel per repository, for /metrics.
// The Prometheus text format rejects a scrape holding duplicate series, so
// when the cache holds several panels for one repo (the same repo requested
// with two different windows, say) only the most recently requested one is
// served. Repositories are sorted so the exposition is stable across scrapes.
func (c *panelCache) panels() []panel.Panel {
	c.mu.Lock()
	defer c.mu.Unlock()
	win := map[string]*panelEntry{}
	for _, e := range c.entries {
		if e.p == nil {
			continue
		}
		if cur, ok := win[e.src.Repo]; !ok || e.lastReq.After(cur.lastReq) {
			win[e.src.Repo] = e
		}
	}
	repos := make([]string, 0, len(win))
	for r := range win {
		repos = append(repos, r)
	}
	sort.Strings(repos)
	out := make([]panel.Panel, 0, len(repos))
	for _, r := range repos {
		out = append(out, *win[r].p)
	}
	return out
}

// configuredRepos returns the configured repositories, the ones /v1/repo-stats
// answers for when no repo filter names any.
func (c *panelCache) configuredRepos() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.repos)
}

// lastErrors returns each repository's last refresh error, keyed by repo, for
// /v1/repo-stats: a repository that keeps failing to refresh is answered with
// its last figures and that error instead of being hidden. One repository can
// have several entries (the same repo asked for with two windows); the most
// recently requested one wins, and an exact tie falls to the later cache key,
// so the answer never depends on map iteration order.
func (c *panelCache) lastErrors() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	chosen := map[string]*panelEntry{}
	for _, k := range slices.Sorted(maps.Keys(c.entries)) {
		e := c.entries[k]
		if e.lastErr == "" {
			continue
		}
		if cur, ok := chosen[e.src.Repo]; !ok || !e.lastReq.Before(cur.lastReq) {
			chosen[e.src.Repo] = e
		}
	}
	out := make(map[string]string, len(chosen))
	for r, e := range chosen {
		out[r] = e.lastErr
	}
	return out
}

func (c *panelCache) snapshot(e *panelEntry) panel.Panel {
	if e.p == nil {
		return panel.Panel{SchemaVersion: panel.SchemaVersion, Repo: e.src.Repo, Branch: e.src.Branch, State: stateWarming, Refreshing: e.refreshing, LastError: e.lastErr,
			Sinks: []panel.Sink{}, Recommendations: []panel.Card{}}
	}
	p := *e.p
	at := e.computedAt
	p.ComputedAt, p.Phase, p.Refreshing, p.LastError, p.State = &at, e.phase, e.refreshing, e.lastErr, stateFresh
	if c.stale(e) {
		p.State = stateStale
	}
	return p
}

// stale reports whether a computed entry is too old or its last refresh
// failed. It must be called with c.mu held and e.p set.
func (c *panelCache) stale(e *panelEntry) bool {
	return time.Since(e.computedAt) > staleAfterIntervals*c.interval || e.lastErr != ""
}

// ready reports whether the cache can still serve current data. It reads
// local state only and never calls GitHub. /v1/panel is unauthenticated and
// keys the cache on the caller's query, so a caller can add entries for repos
// that never resolve; those must not flip readiness.
//
// With configured repos, only their pinned entries count: ready is true while
// one of them is fresh or still warming without an error, so a first refresh
// that fails (a token revoked or rate limited from the start) reports not
// ready. Without configured repos, only entries that have computed at least
// once count: ready is true when none has (warming), or when at least one
// entry is fresh or still warming without an error.
func (c *panelCache) ready() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	pinned := len(c.repos) > 0
	counted := false
	for _, e := range c.entries {
		if pinned && !e.configured {
			continue
		}
		if e.lastErr == "" && (e.p == nil || !c.stale(e)) {
			return true
		}
		if pinned || e.p != nil {
			counted = true
		}
	}
	return !counted
}

// start must be called with c.mu held.
func (c *panelCache) start(b Backend, e *panelEntry) {
	e.refreshing = true
	e.lastTry = time.Now()
	first := e.p == nil
	go func() {
		ctx, cancel := context.WithTimeout(c.ctx, panelRefreshTimeout)
		defer cancel()
		if first {
			// Cheap pass: run-level timing only, so numbers appear quickly.
			zero := 0
			q := e.src
			q.JobBudget = &zero
			p, err := c.compute(ctx, b, e, q, phaseQuick)
			c.publish(e, p, phaseQuick, err, true)
			if err != nil {
				return
			}
		}
		p, err := c.compute(ctx, b, e, e.src, phaseFull)
		c.publish(e, p, phaseFull, err, false)
	}()
}

// compute runs one panel pass on a background goroutine. Nothing above it
// recovers, so a panic in the panel computation would kill the whole serve
// process with only a raw stack dump on stderr. It is turned into a refresh
// error instead: publish then marks the entry failing (stale, and out of
// /readyz), logs it at error level with the repo and phase, and counts it in
// buzzsaw_panel_refresh_errors_total; the panic itself is also counted in
// buzzsaw_panel_refresh_panics_total and logged with its stack.
func (c *panelCache) compute(ctx context.Context, b Backend, e *panelEntry, src app.Source, phase string) (p panel.Panel, err error) {
	defer func() {
		if r := recover(); r != nil {
			c.panics.Add(1)
			logger.Error("panel refresh panicked", "repo", e.src.Repo, "phase", phase, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			p, err = panel.Panel{}, fmt.Errorf("panel refresh panicked: %v", r)
		}
	}()
	return b.Panel(ctx, src, e.opts)
}

func (c *panelCache) publish(e *panelEntry, p panel.Panel, phase string, err error, more bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		e.lastErr = err.Error()
		e.refreshErrs++
		logger.Error("panel refresh failed", "repo", e.src.Repo, "phase", phase, "error", err)
	} else {
		e.p, e.phase, e.computedAt, e.lastErr = &p, phase, time.Now(), ""
	}
	if !more || err != nil {
		e.refreshing = false
	}
}

// tick refreshes recently requested entries every interval.
func (c *panelCache) tick(b Backend) {
	t := time.NewTicker(c.interval)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			// Outside c.mu: the disk scans must not hold up requests.
			app.SweepHistoryFiles(time.Now())
			app.SweepRepoStatsFiles(time.Now())
			app.SweepCapacityFiles(time.Now())
			if !c.sweep(b) {
				return
			}
		}
	}
}

// sweep runs one tick: it drops idle entries (and the telemetry state of repos
// left without one) and starts refreshes for the rest. A panic here is recovered so it cannot kill the process: it is
// logged and counted like a refresh panic, and the ticker is marked stopped
// so the next /v1/panel request starts a fresh one. It reports whether the
// ticker should keep running.
func (c *panelCache) sweep(b Backend) (ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			c.panics.Add(1)
			c.ticking = false
			logger.Error("panel refresh tick panicked", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			ok = false
		}
	}()
	for k, e := range c.entries {
		if !e.configured && time.Since(e.lastReq) > panelIdleTTL {
			delete(c.entries, k)
		} else if !e.refreshing {
			c.start(b, e)
		}
	}
	c.pruneTelemetry()
	return true
}
