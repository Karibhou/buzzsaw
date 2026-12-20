package app

import (
	"context"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/capacity"
	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/panel"
)

var (
	capacityMu       sync.Mutex
	capacityManagers = map[string]*capacity.Manager{}
)

// capacityManager returns the shared manager for the source, or nil when the
// detector is disabled. Managers are shared so the detector state is one per
// repository across refreshes. s.Capacity overrides construction in tests.
func (s Source) capacityManager() *capacity.Manager {
	if s.Capacity != nil {
		return s.Capacity
	}
	cfg := capacity.FromEnv()
	if cfg.Disabled {
		return nil
	}
	dir := s.CacheDir
	if dir == "" {
		dir = DefaultCacheDir()
	}
	path := ""
	if !s.NoCache {
		path = capacity.StatePath(dir, s.Repo)
	}
	key := s.Repo + "|" + path
	capacityMu.Lock()
	defer capacityMu.Unlock()
	if m, ok := capacityManagers[key]; ok {
		return m
	}
	m := &capacity.Manager{Cfg: cfg, Repo: s.Repo, StatePath: path, Log: log.Printf}
	if cfg.FileIssues {
		m.Forge = capacityForge(cfg)
	}
	capacityManagers[key] = m
	return m
}

// capacityForge builds the issue writer from BUZZSAW_CAPACITY_TOKEN, else the
// usual GitHub token. It returns nil when no token exists.
func capacityForge(cfg capacity.Config) capacity.IssueForge {
	tok := strings.TrimSpace(os.Getenv(capacity.EnvToken))
	if tok == "" {
		t, err := ghactions.Token()
		if err != nil {
			return nil
		}
		tok = t
	}
	return capacity.NewGitHub(tok, cfg.Label)
}

// withCapacity measures runner queue wait including jobs still queued, runs
// the detector and attaches the result. Best effort: a failed live queue read
// leaves the queue counts unknown, never zero, and is logged so the unknown
// state has a recorded cause.
func (s Source) withCapacity(ctx context.Context, pn *panel.Panel, ad ci.Adapter, runs []ci.Run, since, now time.Time) {
	m := s.capacityManager()
	if m == nil {
		return
	}
	var pending []ci.Run
	var info *ci.PendingInfo
	if ps, ok := ad.(ci.PendingSource); ok {
		if r, i, err := ps.PendingRuns(ctx, m.Cfg.JobBudget); err == nil {
			pending, info = r, &i
		} else {
			m.Logf("live queue read failed, queue counts unknown: %v", err)
		}
	}
	o := capacity.Observe(runs, pending, info, since, now, m.Cfg)
	pn.WithCapacity(m.Tick(ctx, o, now), o)
}
