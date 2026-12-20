package server

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/panel"
)

const (
	// PanelRefreshEnv sets the background refresh interval as a Go duration.
	PanelRefreshEnv       = "BUZZSAW_PANEL_REFRESH"
	defaultPanelRefresh   = 10 * time.Minute
	panelIdleTTL          = time.Hour
	panelRefreshTimeout   = 30 * time.Minute
	staleAfterIntervals   = 2
	stateWarming          = "warming"
	stateFresh            = "fresh"
	stateStale            = "stale"
	phaseQuick, phaseFull = "quick", "full"
)

// PanelRefreshInterval reads the refresh interval from the environment.
func PanelRefreshInterval() time.Duration {
	if d, err := time.ParseDuration(os.Getenv(PanelRefreshEnv)); err == nil && d > 0 {
		return d
	}
	return defaultPanelRefresh
}

// Option customises New.
type Option func(**panelCache)

// WithPanelCache makes /v1/panel serve the last computed result and refresh it
// in the background every interval until ctx is cancelled.
func WithPanelCache(ctx context.Context, interval time.Duration) Option {
	return func(pc **panelCache) {
		*pc = &panelCache{ctx: ctx, interval: interval, entries: map[string]*panelEntry{}}
	}
}

type panelEntry struct {
	src        app.Source
	opts       diagnose.Options
	p          *panel.Panel
	phase      string
	computedAt time.Time
	lastErr    string
	lastReq    time.Time
	lastTry    time.Time
	refreshing bool
}

type panelCache struct {
	ctx      context.Context
	interval time.Duration
	mu       sync.Mutex
	entries  map[string]*panelEntry
	ticking  bool
}

// get never blocks on GitHub: it returns the cached panel (or a warming
// placeholder) and starts a single-flight background refresh when due.
func (c *panelCache) get(b Backend, key string, src app.Source, opts diagnose.Options) panel.Panel {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ticking {
		c.ticking = true
		go c.tick(b)
	}
	e := c.entries[key]
	if e == nil {
		e = &panelEntry{src: src, opts: opts}
		c.entries[key] = e
	}
	e.lastReq = time.Now()
	if !e.refreshing && time.Since(e.lastTry) >= c.interval {
		c.start(b, e)
	}
	return c.snapshot(e)
}

// panels returns every cached computed panel, for /metrics.
func (c *panelCache) panels() []panel.Panel {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []panel.Panel
	for _, e := range c.entries {
		if e.p != nil {
			out = append(out, *e.p)
		}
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

// ready reports whether the cache can still serve current data. Only entries
// that have computed at least once count: /v1/panel is unauthenticated, so a
// caller can add entries for repos that never resolve, and those must not
// flip readiness. It is true when no entry has ever computed (warming), or
// when at least one entry is fresh or still warming without an error. It
// reads local state only and never calls GitHub. The cost is that a token
// that is bad from the first request reports ready until a panel succeeds.
func (c *panelCache) ready() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	everOK := false
	for _, e := range c.entries {
		if e.lastErr == "" && (e.p == nil || !c.stale(e)) {
			return true
		}
		if e.p != nil {
			everOK = true
		}
	}
	return !everOK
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
			p, err := b.Panel(ctx, q, e.opts)
			c.publish(e, p, phaseQuick, err, true)
			if err != nil {
				return
			}
		}
		p, err := b.Panel(ctx, e.src, e.opts)
		c.publish(e, p, phaseFull, err, false)
	}()
}

func (c *panelCache) publish(e *panelEntry, p panel.Panel, phase string, err error, more bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		e.lastErr = err.Error()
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
			c.mu.Lock()
			for k, e := range c.entries {
				if time.Since(e.lastReq) > panelIdleTTL {
					delete(c.entries, k)
				} else if !e.refreshing {
					c.start(b, e)
				}
			}
			c.mu.Unlock()
		}
	}
}
