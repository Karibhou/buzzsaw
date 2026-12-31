package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/envknob"
	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/unstick"
	"github.com/hivecommons/buzzsaw/internal/unstick/ghforge"
)

// MemoCacheMaxEnv sets the maximum number of memoised results held per
// endpoint; /v1/unstick and /v1/loop each get their own memo of this size.
const MemoCacheMaxEnv = "BUZZSAW_MEMO_CACHE_MAX"

const defaultMemoCacheMax = 256

// MemoCacheMax reads the memo entry cap from the environment. Both endpoints
// are unauthenticated, so the cap bounds how many distinct queries one caller
// can keep resident; each held report is a full PR-backlog classification. A
// value that cannot be used keeps the default and warns once per value.
func MemoCacheMax() int {
	return envknob.PositiveInt(MemoCacheMaxEnv, defaultMemoCacheMax)
}

// UnstickQuery selects what GET /v1/unstick examines. The API is read-only:
// there is no way to apply an action over HTTP.
type UnstickQuery struct {
	Repo    string
	Base    string
	Profile string
}

// liveUnstick runs the real classifier with a read-only GitHub adapter on the
// API root apiURL (empty means github.com) and a
// process-wide cache of completed-commit check results.
func liveUnstick(cacheDir string, noCache bool, apiURL string) func(context.Context, UnstickQuery) (unstick.Report, error) {
	var cache unstick.Cache = &unstick.MemCache{}
	if cacheDir != "" && !noCache {
		cache = diskcache.DirCache{Dir: cacheDir}
	} else if noCache {
		cache = unstick.NopCache{}
	}
	return func(ctx context.Context, q UnstickQuery) (unstick.Report, error) {
		rules, err := unstick.Resolve(q.Profile, "")
		if err != nil {
			return unstick.Report{}, err
		}
		f, err := ghforge.Open(q.Repo, apiURL, true)
		if err != nil {
			return unstick.Report{}, err
		}
		return unstick.Collect(ctx, f, unstick.Config{Repo: q.Repo, Base: q.Base, Rules: rules,
			RateFloor: ghactions.RateFloor(), Cache: cache})
	}
}

type memoEntry[R any] struct {
	rep R
	at  time.Time
	// lastUsed is when the entry was last served or stored; eviction follows
	// it, not at, so a repeatedly polled query stays resident.
	lastUsed time.Time
}

// slowCompute is how long a memo computation may run before it is logged as slow.
const slowCompute = time.Minute

// flight is one in-progress computation that concurrent callers share.
type flight[R any] struct {
	done  chan struct{}
	rep   R
	err   error
	start time.Time
}

// memo serves a recent result instead of re-reading the forge. Concurrent
// requests for the same query share one computation; cached results and
// distinct queries never wait behind a running scan.
type memo[Q comparable, R any] struct {
	mu       sync.Mutex
	ttl      time.Duration
	max      int
	entries  map[Q]memoEntry[R]
	inflight map[Q]*flight[R]
}

func (c *memo[Q, R]) get(ctx context.Context, q Q, compute func(context.Context, Q) (R, error)) (R, error) {
	for {
		c.mu.Lock()
		if e, ok := c.entries[q]; ok && time.Since(e.at) < c.ttl {
			e.lastUsed = time.Now()
			c.entries[q] = e
			c.mu.Unlock()
			return e.rep, nil
		}
		f, running := c.inflight[q]
		if !running {
			if c.inflight == nil {
				c.inflight = map[Q]*flight[R]{}
			}
			f = &flight[R]{done: make(chan struct{}), start: time.Now()}
			c.inflight[q] = f
			c.mu.Unlock()
			return c.lead(ctx, q, f, compute)
		}
		c.mu.Unlock()
		select {
		case <-f.done:
			// The leader's own context ending is not this caller's failure:
			// retry (becoming leader, or joining a new flight) under our ctx.
			if f.err != nil && ctx.Err() == nil &&
				(errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded)) {
				continue
			}
			return f.rep, f.err
		case <-ctx.Done():
			var zero R
			return zero, ctx.Err()
		}
	}
}

// lead runs the computation for flight f. Publishing the result, removing the
// in-flight entry and releasing followers happen in a defer so they run on
// every exit, including a panic or runtime.Goexit in compute.
func (c *memo[Q, R]) lead(ctx context.Context, q Q, f *flight[R], compute func(context.Context, Q) (R, error)) (R, error) {
	finished := false
	defer func() {
		if !finished {
			f.err = errors.New("computation aborted")
		}
		c.mu.Lock()
		delete(c.inflight, q)
		if f.err == nil {
			if c.entries == nil {
				c.entries = map[Q]memoEntry[R]{}
			}
			c.evictLocked()
			now := time.Now()
			c.entries[q] = memoEntry[R]{rep: f.rep, at: now, lastUsed: now}
		}
		c.mu.Unlock()
		if d := time.Since(f.start); d > slowCompute {
			logger.Warn("slow compute", "query", q, "duration", d.Round(time.Second))
		}
		close(f.done)
	}()
	f.rep, f.err = compute(ctx, q)
	finished = true
	return f.rep, f.err
}

// evictLocked must be called with c.mu held before inserting a new entry.
// The TTL only gates serving, so an entry past it is dead weight: it is
// dropped. Once the memo is at cap the least recently used surviving entry
// is also removed, so a caller polling unlimited distinct repos cannot grow
// the map (and with it the held reports) without bound; serving an entry
// keeps it alive, so eviction follows use recency, not insertion order.
func (c *memo[Q, R]) evictLocked() {
	cutoff := time.Now().Add(-c.ttl)
	var lru Q
	var lruUsed time.Time
	for k, e := range c.entries {
		switch {
		case e.at.Before(cutoff):
			delete(c.entries, k)
		case lruUsed.IsZero() || e.lastUsed.Before(lruUsed):
			lru, lruUsed = k, e.lastUsed
		}
	}
	if c.max > 0 && len(c.entries) >= c.max {
		delete(c.entries, lru)
	}
}

// write emits the in-flight count, the age of the oldest in-flight
// computation and the number of memoised results held, so a stuck scan is
// distinguishable from a slow one and cache growth is visible.
func (c *memo[Q, R]) write(w io.Writer, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var oldest float64
	for _, f := range c.inflight {
		if a := time.Since(f.start).Seconds(); a > oldest {
			oldest = a
		}
	}
	fmt.Fprintf(w, "# HELP buzzsaw_%s_inflight Computations in flight.\n# TYPE buzzsaw_%s_inflight gauge\nbuzzsaw_%s_inflight %d\n", name, name, name, len(c.inflight))
	fmt.Fprintf(w, "# HELP buzzsaw_%s_oldest_inflight_seconds Age of the oldest computation in flight.\n# TYPE buzzsaw_%s_oldest_inflight_seconds gauge\nbuzzsaw_%s_oldest_inflight_seconds %g\n", name, name, name, oldest)
	fmt.Fprintf(w, "# HELP buzzsaw_%s_cache_entries Memoised results held.\n# TYPE buzzsaw_%s_cache_entries gauge\nbuzzsaw_%s_cache_entries %d\n", name, name, name, len(c.entries))
}
