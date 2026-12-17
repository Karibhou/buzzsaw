package server

import (
	"context"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/unstick"
	"github.com/hivecommons/buzzsaw/internal/unstick/ghforge"
)

// UnstickQuery selects what GET /v1/unstick examines. The API is read-only:
// there is no way to apply an action over HTTP.
type UnstickQuery struct {
	Repo    string
	Base    string
	Profile string
}

// liveUnstick runs the real classifier with a read-only GitHub adapter and a
// process-wide cache of completed-commit check results.
func liveUnstick(cacheDir string, noCache bool) func(context.Context, UnstickQuery) (unstick.Report, error) {
	var cache unstick.Cache = &unstick.MemCache{}
	if cacheDir != "" && !noCache {
		cache = ghactions.DirCache{Dir: cacheDir}
	} else if noCache {
		cache = unstick.NopCache{}
	}
	return func(ctx context.Context, q UnstickQuery) (unstick.Report, error) {
		rules, err := unstick.Resolve(q.Profile, "")
		if err != nil {
			return unstick.Report{}, err
		}
		f, err := ghforge.Open(q.Repo, "", true)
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
}

// memo serves a recent result instead of re-reading the forge, and serialises
// computation so concurrent requests cost one scan.
type memo[Q comparable, R any] struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[Q]memoEntry[R]
}

func (c *memo[Q, R]) get(ctx context.Context, q Q, compute func(context.Context, Q) (R, error)) (R, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[q]; ok && time.Since(e.at) < c.ttl {
		return e.rep, nil
	}
	rep, err := compute(ctx, q)
	if err != nil {
		return rep, err
	}
	if c.entries == nil {
		c.entries = map[Q]memoEntry[R]{}
	}
	c.entries[q] = memoEntry[R]{rep: rep, at: time.Now()}
	return rep, nil
}
