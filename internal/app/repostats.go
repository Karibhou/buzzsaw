package app

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
	"github.com/hivecommons/buzzsaw/internal/oplog"
	"github.com/hivecommons/buzzsaw/internal/repostats"
	"github.com/hivecommons/buzzsaw/internal/reviewtime"
)

const (
	// repoStatsDir is the cache subdirectory holding the per-repository
	// sample stores, next to the history stores; repoStatsFileExt is the
	// store file suffix.
	repoStatsDir     = "repostats"
	repoStatsFileExt = ".json"
)

var (
	repoStatsMu     sync.Mutex
	repoStatsStores = map[string]*heldRepoStats{}

	// repoStatsDirs names every store directory a store was opened in, so
	// the on-disk sweep keeps covering a directory after the idle sweep
	// prunes the stores that introduced it. Guarded by repoStatsMu.
	repoStatsDirs = map[string]bool{}

	// repoStatsLogf logs store write failures; tests may redirect it.
	repoStatsLogf = oplog.Errorf
)

// heldRepoStats is an open repo-stats store with what pruning needs to decide
// whether to keep it.
type heldRepoStats struct {
	*repostats.Store
	repo string
	path string
	used time.Time
}

func (h *heldRepoStats) heldRepo() string    { return h.repo }
func (h *heldRepoStats) heldUsed() time.Time { return h.used }

// repoStatsCacheDir resolves the cache directory root for a source: empty
// when caching is disabled.
func (s Source) repoStatsCacheDir() string {
	if s.NoCache {
		return ""
	}
	if s.CacheDir != "" {
		return s.CacheDir
	}
	return DefaultCacheDir()
}

// repoStatsPath returns the store file path for repo under root, or empty
// with caching disabled. Each "/" in a repository name is doubled, so the
// name is one path element whatever the repository is called.
func repoStatsPath(root, repo string) string {
	if root == "" {
		return ""
	}
	name := strings.NewReplacer("/", "__").Replace(repo)
	return filepath.Join(root, repoStatsDir, name+repoStatsFileExt)
}

// noteRepoStatsDir remembers the directory a store file lives in, so the
// sweep keeps covering it after the store itself is pruned. Must be called
// with repoStatsMu held; a pathless store (caching disabled) names none.
func noteRepoStatsDir(path string) {
	if path != "" {
		repoStatsDirs[filepath.Dir(path)] = true
	}
}

// repoStatsStore returns the shared store for the source's repository. Unlike
// the history store it is never nil: with caching disabled the samples are
// kept in memory only, so the endpoint still answers with what the process
// has learned since startup.
func (s Source) repoStatsStore() *repostats.Store {
	path := repoStatsPath(s.repoStatsCacheDir(), s.Repo)
	repoStatsMu.Lock()
	defer repoStatsMu.Unlock()
	st := repoStatsStores[s.Repo]
	if st == nil {
		st = &heldRepoStats{Store: repostats.Open(path, repostats.WindowFromEnv(), repostats.MaxSamplesFromEnv()), repo: s.Repo, path: path}
		repoStatsStores[s.Repo] = st
		noteRepoStatsDir(path)
	}
	st.used = time.Now()
	return st.Store
}

// recordRepoStats turns one computed panel into per-change stage samples and
// records them, so the learned durations answer without calling the forge.
// It reuses what the panel refresh already read: no extra API call is made.
// A store write failure does not fail the panel; it is logged, and the
// endpoint keeps serving the in-memory figures.
func (s Source) recordRepoStats(st *repostats.Store, rep measure.Report, clocks []reviewtime.Clock, now time.Time) {
	if st == nil {
		return
	}
	if err := st.Record(now, repoStatsSamples(rep, clocks)); err != nil {
		repoStatsLogf("repo stats write failed repo=%s: %v", s.Repo, err)
	}
}

// repoStatsSamples builds the stage samples of one panel: the checks stage
// from the per merged change CI splits, and the review stages from the closed
// head clocks. review_wait is the whole wait from review eligibility to the
// first review start (review_pending plus review_throttled); in_review is
// first review start to last review done. Open clocks are left out: their
// end is not known yet, and a later refresh records them closed.
func repoStatsSamples(rep measure.Report, clocks []reviewtime.Clock) []repostats.Sample {
	var out []repostats.Sample
	for _, cs := range rep.ChangeSamples {
		wait, run := cs.Blocked, cs.Running
		out = append(out, repostats.Sample{
			Stage: repostats.StageChecks, Key: fmt.Sprintf("%s/%d", repostats.StageChecks, cs.PR),
			Minutes: cs.Wall, At: cs.At, WaitMinutes: &wait, RunMinutes: &run,
		})
	}
	for _, c := range clocks {
		if c.Open || c.Ended.IsZero() {
			continue
		}
		if total := c.Total(); total != nil {
			out = append(out, repostats.Sample{
				Stage: repostats.StageReviewWait, Key: repostats.StageReviewWait + "/" + c.SHA,
				Minutes: total.Minutes(), At: c.Ended, Estimated: c.Estimated,
			})
		}
		if c.InReview != nil {
			out = append(out, repostats.Sample{
				Stage: repostats.StageInReview, Key: repostats.StageInReview + "/" + c.SHA,
				Minutes: c.InReview.Minutes(), At: c.Ended, Estimated: c.Estimated,
			})
		}
	}
	return out
}

// RepoStatsNames reports the CI backend and forge names a repo-stats document
// uses for a source: the configured backend (github-actions by default) and
// the forge serving PR state (github unless the tekton backend names
// another). The names only say which backend and forge serve the repository.
func RepoStatsNames(s Source) (backend, forge string) {
	backend = s.Backend
	if backend == "" {
		backend = "github-actions"
	}
	forge = forges.GitHub
	if backend == "tekton" {
		forge = forges.Normalize(s.PRSource)
	}
	return backend, forge
}

// RepoStatsView aggregates the recorded samples into one document for the
// serve configuration base: its backend and forge names, and its cache
// directory, from which repositories whose store is no longer held are
// reopened. repos nil or empty means every repository with recorded samples,
// held in memory or persisted on disk, sorted by name; named repositories
// appear in the order asked for, and one that has no samples at all appears
// with no stages, so a configured repository whose first refresh failed is
// still answered with its error rather than being hidden.
func RepoStatsView(base Source, repos []string, now time.Time) repostats.Doc {
	backend, forge := RepoStatsNames(base)
	dir := base.repoStatsCacheDir()
	d := repostats.Doc{SchemaVersion: repostats.SchemaVersion, WindowHours: repostats.WindowFromEnv().Hours(),
		MinSamples: repostats.MinSamplesFromEnv(), Repos: []repostats.RepoStats{}}
	entry := func(repo string, st *repostats.Store) repostats.RepoStats {
		rs := repostats.RepoStats{Repo: repo, Forge: forge, Backend: backend, Stages: []repostats.Stage{}}
		if st != nil {
			rs.AsOf = st.LastRecord()
			rs.Stages = st.Stats(now, d.MinSamples)
		}
		return rs
	}
	repoStatsMu.Lock()
	defer repoStatsMu.Unlock()
	// open answers a repository from its held store when there is one, else
	// from its persisted file. The panel cache's idle sweep drops the stores
	// of quiet repositories and a fresh process holds none, but the samples
	// persist, so reading reopens them instead of answering nothing; with
	// caching disabled nothing is persisted and only the held stores answer.
	// The reopened store is not held, so a read cannot grow the registry the
	// sweep keeps bounded, and a held store always wins over its file, since
	// a failed save can leave it ahead of it.
	open := func(repo string) *repostats.Store {
		if h := repoStatsStores[repo]; h != nil {
			return h.Store
		}
		path := repoStatsPath(dir, repo)
		if path == "" {
			return nil
		}
		noteRepoStatsDir(path)
		return repostats.Open(path, repostats.WindowFromEnv(), repostats.MaxSamplesFromEnv())
	}
	if len(repos) == 0 {
		names := map[string]bool{}
		for r := range repoStatsStores {
			names[r] = true
		}
		for _, r := range repoStatsPersisted(dir) {
			names[r] = true
		}
		for _, r := range slices.Sorted(maps.Keys(names)) {
			d.Repos = append(d.Repos, entry(r, open(r)))
		}
		return d
	}
	seen := make(map[string]bool, len(repos))
	for _, r := range repos {
		if seen[r] {
			continue
		}
		seen[r] = true
		d.Repos = append(d.Repos, entry(r, open(r)))
	}
	return d
}

// repoStatsPersisted lists the repositories with a persisted store under
// root, decoded from the file names repoStatsPath writes. An unreadable or
// missing directory answers nil: the view then covers the held stores only.
func repoStatsPersisted(root string) []string {
	if root == "" {
		return nil
	}
	ents, err := os.ReadDir(filepath.Join(root, repoStatsDir))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		name := e.Name()
		if e.Type().IsRegular() && strings.HasSuffix(name, repoStatsFileExt) {
			out = append(out, strings.ReplaceAll(strings.TrimSuffix(name, repoStatsFileExt), "__", "/"))
		}
	}
	return out
}

// pruneRepoStatsStores drops the stores of every repo not in live, then the
// least recently used beyond maxStores, like the history stores. A dropped
// store loses nothing that was saved: the next panel for its repo reopens
// the file, and so does every read of the view.
func pruneRepoStatsStores(live map[string]bool, maxStores int) {
	pruneHeld(&repoStatsMu, repoStatsStores, live, maxStores)
}
