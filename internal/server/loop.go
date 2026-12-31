package server

import (
	"context"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/loop"
	"github.com/hivecommons/buzzsaw/internal/unstick"
	"github.com/hivecommons/buzzsaw/internal/unstick/ghforge"
)

// liveLoop computes the loop status with a read-only GitHub adapter. It reads
// the guard state the CLI saved (parked PRs, re-admit counts) but never writes
// it: the API cannot apply anything.
func liveLoop(cacheDir string, noCache bool, apiURL string) func(context.Context, UnstickQuery) (loop.Report, error) {
	var cache unstick.Cache = &unstick.MemCache{}
	if cacheDir != "" && !noCache {
		cache = diskcache.DirCache{Dir: cacheDir}
	} else if noCache {
		cache = unstick.NopCache{}
	}
	stateDir := cacheDir
	if stateDir == "" {
		stateDir = app.DefaultCacheDir()
	}
	return func(ctx context.Context, q UnstickQuery) (loop.Report, error) {
		rules, err := unstick.Resolve(q.Profile, "")
		if err != nil {
			return loop.Report{}, err
		}
		h, err := ghforge.Open(q.Repo, apiURL, true)
		if err != nil {
			return loop.Report{}, err
		}
		st, err := loop.LoadState(loop.DefaultStatePath(stateDir, q.Repo))
		if err != nil {
			return loop.Report{}, err
		}
		return loop.Collect(ctx, h, loop.Config{Repo: q.Repo, Base: q.Base, Rules: rules,
			Unstick: unstick.Config{RateFloor: ghactions.RateFloor(), Cache: cache}}, st)
	}
}
