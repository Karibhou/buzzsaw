package ghactions

import (
	"context"
	"fmt"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

// maxCachePages bounds the cache listing; at perPage entries per page it
// covers the largest 1000 caches, which is where the GB live.
const maxCachePages = 10

// CacheUsage implements ci.CacheSource from the repository cache usage API.
// Cache state changes with every run, so it is never written to the disk cache.
func (a *Adapter) CacheUsage(ctx context.Context) (ci.CacheUsage, error) {
	var d struct {
		Bytes int64 `json:"active_caches_size_in_bytes"`
		Count int   `json:"active_caches_count"`
	}
	if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/actions/cache/usage", a.repo), &d); err != nil {
		return ci.CacheUsage{}, err
	}
	return ci.CacheUsage{ActiveBytes: d.Bytes, ActiveCount: d.Count}, nil
}

// ListCaches implements ci.CacheSource, largest caches first.
func (a *Adapter) ListCaches(ctx context.Context, limit int) ([]ci.CacheEntry, error) {
	var out []ci.CacheEntry
	for page := 1; page <= maxCachePages && len(out) < limit; page++ {
		var d struct {
			Caches []struct {
				ID             int64     `json:"id"`
				Ref            string    `json:"ref"`
				Key            string    `json:"key"`
				Version        string    `json:"version"`
				LastAccessedAt time.Time `json:"last_accessed_at"`
				CreatedAt      time.Time `json:"created_at"`
				SizeBytes      int64     `json:"size_in_bytes"`
			} `json:"actions_caches"`
		}
		path := fmt.Sprintf("repos/%s/actions/caches?sort=size_in_bytes&direction=desc&per_page=%d&page=%d", a.repo, perPage, page)
		if err := a.api.Get(ctx, path, &d); err != nil {
			return nil, err
		}
		for _, c := range d.Caches {
			if len(out) >= limit {
				break
			}
			e := ci.CacheEntry{ID: c.ID, Key: c.Key, Ref: c.Ref, Version: c.Version, SizeBytes: c.SizeBytes}
			e.CreatedAt, e.LastAccessedAt = c.CreatedAt, c.LastAccessedAt
			out = append(out, e)
		}
		if len(d.Caches) < perPage {
			break
		}
	}
	return out, nil
}
