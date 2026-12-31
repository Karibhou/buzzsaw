package app

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/capacity"
	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/oplog"
	"github.com/hivecommons/buzzsaw/internal/panel"
)

var (
	capacityMu       sync.Mutex
	capacityManagers = map[string]*capacity.Manager{}
	// capacityDirs is every capacity state directory a manager has written
	// under, kept after the manager is pruned so SweepCapacityFiles still
	// covers its file. One per cache dir, which is process configuration.
	capacityDirs = map[string]bool{}
	// capacityEnvWarn logs the rejected capacity env lines once per process,
	// not once per manager, so the log does not grow with the repos requested.
	capacityEnvWarn sync.Once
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
	capacityEnvWarn.Do(func() {
		for _, line := range capacity.RejectedEnv() {
			oplog.Warnf("%s", line)
		}
	})
	m := &capacity.Manager{Cfg: cfg, Repo: s.Repo, StatePath: path, Log: oplog.Infof, LogWarn: oplog.Warnf, LogErr: oplog.Errorf}
	if cfg.FileIssues {
		m.Forge = s.capacityForge(cfg)
	}
	capacityManagers[key] = m
	if path != "" {
		capacityDirs[filepath.Dir(path)] = true
	}
	return m
}

// SweepCapacityFiles removes expired capacity state files (see
// capacity.Sweep) from every capacity state directory in use, sparing the
// files of managers still held. A failure is logged and retried on the next
// call.
func SweepCapacityFiles(now time.Time) {
	capacityMu.Lock()
	held := make(map[string]bool, len(capacityManagers))
	for _, m := range capacityManagers {
		if m.StatePath != "" {
			held[m.StatePath] = true
		}
	}
	dirs := slices.Collect(maps.Keys(capacityDirs))
	capacityMu.Unlock()
	retention := capacity.StateRetentionFromEnv()
	for _, dir := range dirs {
		if err := capacity.Sweep(dir, now, retention, held); err != nil {
			oplog.Warnf("capacity state sweep failed dir=%s: %v", dir, err)
		}
	}
}

// CapacityFilingErrors returns a snapshot of the per-repo count of failed
// capacity issue-filing attempts, for the /metrics exposition.
func CapacityFilingErrors() map[string]uint64 {
	capacityMu.Lock()
	defer capacityMu.Unlock()
	out := make(map[string]uint64, len(capacityManagers))
	for _, m := range capacityManagers {
		out[m.Repo] += m.FilingErrors()
	}
	return out
}

// capacityForge builds the issue writer from BUZZSAW_CAPACITY_TOKEN, else the
// usual GitHub token for the source's API root. It returns nil when no token
// exists. On a GitHub-backed source the filer targets the same API root as
// the source (--api-url, so issue filing works on GitHub Enterprise); a
// non-GitHub PR source keeps filing against github.com, as before.
func (s Source) capacityForge(cfg capacity.Config) capacity.IssueForge {
	tok := strings.TrimSpace(os.Getenv(capacity.EnvToken))
	apiURL := ""
	if s.githubBacked() {
		apiURL = s.forgeURL()
	}
	if tok == "" {
		t, err := ghactions.TokenForURL(apiURL)
		if err != nil {
			return nil
		}
		tok = t
	}
	return capacity.NewGitHub(apiURL, tok, cfg.Label)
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
			m.Warnf("live queue read failed, queue counts unknown: %v", err)
		}
	}
	o := capacity.Observe(runs, pending, info, since, now, m.Cfg)
	pn.WithCapacity(m.Tick(ctx, o, now), o)
}
