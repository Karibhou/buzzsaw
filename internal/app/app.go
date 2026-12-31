// Package app wires adapters to the core so the CLI and HTTP server share one code path.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/capacity"
	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/forgeprs"
	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/loop"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
	"github.com/hivecommons/buzzsaw/internal/panel"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/tekton"
)

const (
	// DefaultWindow is the lookback when --since is not given.
	DefaultWindow = 24 * time.Hour
	dateLayout    = "2006-01-02"
)

// Source selects a repository and window.
type Source struct {
	Repo     string
	Since    string
	Until    string
	Branch   string
	MaxPages int
	// MinSamples is the fewest merged changes behind the measure change CI
	// split before that section is reported; zero uses the measure default.
	MinSamples int
	// JobBudget overrides the adapter job-fetch budget when non-nil.
	JobBudget *int
	CacheDir  string
	NoCache   bool
	Backend   string // "github-actions" (default) or "tekton"
	// Kubeconfig is the kubeconfig path for the tekton backend; empty uses
	// KUBECONFIG, then ~/.kube/config, then the in-cluster config.
	Kubeconfig string
	// Namespace lists Tekton resources in this namespace for the tekton
	// backend; empty uses the kubeconfig context's namespace, else "default".
	Namespace string
	// PRSource names the forge that serves PR state (merged state, changed
	// files) for the tekton backend: "github" (default), "forgejo" or
	// "gitea". The github-actions backend ignores it, and so does a tekton
	// source whose repository is on GitHub. A forge other than GitHub needs
	// no GH_TOKEN.
	PRSource string
	// ForgeURL is the API root of a non-GitHub PR source, for example
	// https://host/api/v1; empty reads BUZZSAW_FORGE_URL.
	ForgeURL string
	// TokenEnv names the environment variable holding the PR source token;
	// empty uses the forge's default (FORGEJO_TOKEN, GITEA_TOKEN).
	TokenEnv string
	// Adapter overrides adapter construction; used by tests.
	Adapter ci.Adapter
	// Review overrides the review source for the panel; by default a hive gate
	// is built from BUZZSAW_HIVE_URL when set.
	Review review.Gate
	// Capacity overrides the capacity detector manager; tests use it.
	Capacity *capacity.Manager
}

// ParseTime accepts YYYY-MM-DD or RFC3339.
func ParseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	t, err := time.Parse(dateLayout, s)
	if err != nil {
		return t, fmt.Errorf("invalid time %q: want YYYY-MM-DD or RFC3339", s)
	}
	return t, nil
}

// Window resolves Since and Until with defaults relative to now.
func (s Source) Window(now time.Time) (time.Time, time.Time, error) {
	until := now
	if s.Until != "" {
		t, err := ParseTime(s.Until)
		if err != nil {
			return until, until, err
		}
		until = t
	}
	since := until.Add(-DefaultWindow)
	if s.Since != "" {
		t, err := ParseTime(s.Since)
		if err != nil {
			return since, until, err
		}
		since = t
	}
	if !since.Before(until) {
		return since, until, fmt.Errorf("--since %s must be before --until %s", since.Format(time.RFC3339), until.Format(time.RFC3339))
	}
	return since, until, nil
}

// DefaultCacheDir is the per-user cache location.
func DefaultCacheDir() string {
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "buzzsaw")
	}
	return ".buzzsaw-cache"
}

// ValidateBackend checks the backend and PR source selection without
// building anything: an unknown name, or a non-GitHub PR source without its
// API base URL, fails here rather than on the first request, so serve can
// refuse to start on a misconfiguration.
func (s Source) ValidateBackend() error {
	switch s.Backend {
	case "", "github-actions", "tekton":
	default:
		return fmt.Errorf("unsupported backend %q (supported: github-actions, tekton)", s.Backend)
	}
	if s.Backend != "tekton" {
		return nil
	}
	if !forges.Supports(s.PRSource, forges.CapPRSource) {
		return s.unsupportedPRSource()
	}
	if forges.Normalize(s.PRSource) != forges.GitHub && s.forgeURL() == "" {
		return fmt.Errorf("%s PR source needs an API base URL (--api-url or %s), for example https://host/api/v1", strings.ToLower(s.PRSource), forges.URLEnv)
	}
	return nil
}

// unsupportedPRSource names a PR source buzzsaw has no adapter for and the
// ones the forge registry lists.
func (s Source) unsupportedPRSource() error {
	return fmt.Errorf("unsupported PR source %q (supported: %s)", s.PRSource, strings.Join(forges.Supporting(forges.CapPRSource), ", "))
}

// forgeURL is the explicit API root of a non-GitHub PR source, else the
// environment fallback every forge shares.
func (s Source) forgeURL() string {
	if s.ForgeURL != "" {
		return s.ForgeURL
	}
	return os.Getenv(forges.URLEnv)
}

// forgeToken is the token of a non-GitHub PR source, read from TokenEnv or
// the forge's default variable.
func (s Source) forgeToken() string {
	env := s.TokenEnv
	if env == "" {
		env = forges.DefaultTokenEnv(strings.ToLower(s.PRSource))
	}
	return os.Getenv(env)
}

// NewAdapter builds the adapter for the source.
func (s Source) NewAdapter() (ci.Adapter, error) {
	if s.Adapter != nil {
		return s.Adapter, nil
	}
	if strings.Count(s.Repo, "/") != 1 || strings.HasPrefix(s.Repo, "/") || strings.HasSuffix(s.Repo, "/") {
		return nil, fmt.Errorf("--repo must be OWNER/REPO, got %q", s.Repo)
	}
	if err := s.ValidateBackend(); err != nil {
		return nil, err
	}
	var cache diskcache.Cache = diskcache.NopCache{}
	if !s.NoCache {
		dir := s.CacheDir
		if dir == "" {
			dir = DefaultCacheDir()
		}
		cache = diskcache.DirCache{Dir: dir}
	}
	if s.Backend != "tekton" {
		tok, err := ghactions.Token()
		if err != nil {
			return nil, err
		}
		return ghactions.New(s.Repo, ghactions.NewClient(tok), cache), nil
	}
	// Tekton holds run state only; the forge that hosts the repository owns
	// PR state (merged state, changed files), so a PR source serves those
	// calls. GitHub is the default; a deployment whose forge is Forgejo or
	// Gitea names it with --pr-source and needs no GitHub token.
	prs, err := s.prSource(cache)
	if err != nil {
		return nil, err
	}
	return tekton.New(s.Repo, tekton.Options{Kubeconfig: s.Kubeconfig, Namespace: s.Namespace, PRs: prs})
}

// prSource builds the PR-state delegate for the tekton backend.
func (s Source) prSource(cache diskcache.Cache) (tekton.PRSource, error) {
	switch forges.Normalize(s.PRSource) {
	case forges.GitHub:
		tok, err := ghactions.Token()
		if err != nil {
			return nil, err
		}
		return ghactions.New(s.Repo, ghactions.NewClient(tok), cache), nil
	case forges.Forgejo, forges.Gitea:
		return forgeprs.New(forgeprs.Config{
			Kind:    strings.ToLower(s.PRSource),
			BaseURL: s.forgeURL(),
			Token:   s.forgeToken(),
			Repo:    s.Repo,
			Cache:   cache,
		})
	}
	return nil, s.unsupportedPRSource()
}

// githubBacked reports whether PR state comes from GitHub: the
// github-actions backend, or the tekton backend with the default GitHub PR
// source. The panel's best-effort enrichment (issue links, queue landing
// comments) reads the GitHub API, so it runs only for a GitHub-backed
// source.
func (s Source) githubBacked() bool {
	if s.Backend != "tekton" {
		return true
	}
	return forges.Normalize(s.PRSource) == forges.GitHub
}

// Fetch lists runs for the source window.
func (s Source) Fetch(ctx context.Context, now time.Time) (ci.Adapter, []ci.Run, time.Time, time.Time, error) {
	since, until, err := s.Window(now)
	if err != nil {
		return nil, nil, since, until, err
	}
	ad, err := s.NewAdapter()
	if err != nil {
		return nil, nil, since, until, err
	}
	runs, err := ad.ListRuns(ctx, ci.Query{Since: since, Until: until, Branch: s.Branch, MaxPages: s.MaxPages, JobBudget: s.JobBudget})
	return ad, runs, since, until, err
}

// Measure runs the measure pipeline.
func Measure(ctx context.Context, s Source, now time.Time) (measure.Report, error) {
	ad, runs, since, until, err := s.Fetch(ctx, now)
	if err != nil {
		return measure.Report{}, err
	}
	rep, err := measure.Compute(ctx, runs, ad, measure.Options{MinSamples: s.MinSamples})
	rep.Backend, rep.Repo, rep.Branch, rep.Since, rep.Until = ad.Name(), ad.Repo(), s.Branch, since, until
	return rep, err
}

// Diagnose runs measure then diagnose over one fetch of runs.
func Diagnose(ctx context.Context, s Source, now time.Time, opts diagnose.Options) (diagnose.Diagnosis, error) {
	ad, runs, since, until, err := s.Fetch(ctx, now)
	if err != nil {
		return diagnose.Diagnosis{}, err
	}
	rep, err := measure.Compute(ctx, runs, ad)
	if err != nil {
		return diagnose.Diagnosis{}, err
	}
	rep.Backend, rep.Repo, rep.Branch, rep.Since, rep.Until = ad.Name(), ad.Repo(), s.Branch, since, until
	return diagnose.Diagnose(ctx, ad, runs, rep, opts)
}

const (
	issuePerPage = 100
	issueMaxPage = 3
	issueLabel   = "buzzsaw"
)

// IssueLinks maps recommendation IDs to the URL of the labeled `buzzsaw`
// issue carrying that ID marker. Read-only; an ID seen twice keeps the first
// (most recently updated) issue.
func IssueLinks(ctx context.Context, api ghactions.API, repo string) (map[string]string, error) {
	links := map[string]string{}
	for page := 1; page <= issueMaxPage; page++ {
		var is []struct {
			URL         string          `json:"html_url"`
			Body        string          `json:"body"`
			PullRequest json.RawMessage `json:"pull_request"`
		}
		q := url.Values{"labels": {issueLabel}, "state": {"all"}, "sort": {"updated"}, "per_page": {fmt.Sprint(issuePerPage)}, "page": {fmt.Sprint(page)}}
		if err := api.Get(ctx, "repos/"+repo+"/issues?"+q.Encode(), &is); err != nil {
			return links, err
		}
		for _, i := range is {
			if i.PullRequest != nil {
				continue
			}
			if id, ok := recommend.ExtractID(i.Body); ok {
				if _, seen := links[id]; !seen {
					links[id] = i.URL
				}
			}
		}
		if len(is) < issuePerPage {
			break
		}
	}
	return links, nil
}

// Panel fetches runs once and builds the dashboard panel document. The
// enrichment lookups (issue links, merged PRs, queue merges, merge count) are
// best effort: a failure leaves the panel without that data and is counted
// and logged (noteEnrichError) rather than failing the refresh. The lookups
// that read the GitHub API (issue links, queue merges) run only when the
// source is GitHub-backed (see githubBacked).
func Panel(ctx context.Context, s Source, now time.Time, opts diagnose.Options) (panel.Panel, error) {
	// The repo-stats store is opened before the fetch, so a refresh that
	// fails still leaves the repository answerable from the samples a
	// previous refresh (or a previous process) recorded.
	stats := s.repoStatsStore()
	ad, runs, since, until, err := s.Fetch(ctx, now)
	if err != nil {
		return panel.Panel{}, err
	}
	rep, err := measure.Compute(ctx, runs, ad, measure.Options{MinSamples: s.MinSamples})
	if err != nil {
		return panel.Panel{}, err
	}
	rep.Backend, rep.Repo, rep.Branch, rep.Since, rep.Until = ad.Name(), ad.Repo(), s.Branch, since, until
	d, err := diagnose.Diagnose(ctx, ad, runs, rep, opts)
	if err != nil {
		return panel.Panel{}, err
	}
	var links map[string]string
	if s.Adapter == nil && s.githubBacked() {
		if tok, terr := ghactions.Token(); terr == nil {
			links = s.enrichLinks(ctx, ghactions.NewClient(tok))
		}
	}
	pn := panel.Build(rep, d, links)
	if te, ok := ad.(ci.TimingEstimator); ok {
		pn.WithMinutesBasis(te.EstimatedRuns(), len(runs))
	}
	var mergedList []ci.MergedPR
	if ml, ok := ad.(ci.MergeLister); ok {
		// Best effort: a failure leaves coverage and the scoreboard unreported.
		q := ci.Query{Since: since, Until: until, Branch: s.Branch}
		prs, merr := ml.MergedPRs(ctx, q)
		if merr != nil {
			s.noteEnrichError(enrichMergedPRs, merr)
		} else {
			mergedList = prs
			var queue map[int]bool
			if s.Adapter == nil && s.githubBacked() {
				if tok, terr := ghactions.Token(); terr == nil {
					queue = s.enrichQueue(ctx, ghactions.NewClient(tok), since)
				}
			}
			pn.WithScoreboard(prs, queue, QueueMarkerSource)
			pn.WithRescued(rescued(s, prs))
		}
	} else if mc, ok := ad.(ci.MergeCounter); ok {
		if seen, merr := mc.MergedPRCount(ctx, ci.Query{Since: since, Until: until, Branch: s.Branch}); merr == nil {
			pn.WithCoverage(seen)
		} else {
			s.noteEnrichError(enrichMergedCount, merr)
		}
	}
	gate := s.withReview(ctx, &pn, until)
	s.withCapacity(ctx, &pn, ad, runs, since, now)
	clocks := s.withReviewTimeAndHistory(ctx, &pn, ad, runs, mergedList, gate, until)
	s.recordRepoStats(stats, rep, clocks, now)
	return pn, nil
}

// HiveURLEnv and HiveTokenEnv configure the read-only hive review source.
const (
	HiveURLEnv   = "BUZZSAW_HIVE_URL"
	HiveTokenEnv = "BUZZSAW_HIVE_TOKEN"
)

// reviewGate is the explicit gate, else a hive gate when BUZZSAW_HIVE_URL is set.
func (s Source) reviewGate() review.Gate {
	if s.Review != nil {
		return s.Review
	}
	if u := os.Getenv(HiveURLEnv); u != "" {
		return &review.HiveGate{BaseURL: u, Repo: s.Repo, Token: os.Getenv(HiveTokenEnv)}
	}
	return nil
}

// withReview adds the review view, best effort: a failure leaves it unreported.
// It returns the report read, or nil when there is none.
func (s Source) withReview(ctx context.Context, pn *panel.Panel, now time.Time) *review.Report {
	if g := s.reviewGate(); g != nil {
		if rep, err := g.Report(ctx); err == nil {
			pn.WithReview(panel.ReviewFromReport(rep, now))
			return &rep
		}
	}
	return nil
}

const (
	// QueueMarker is the comment the buzzsaw queue leaves on each PR it lands.
	QueueMarker = "Merged by buzzsaw queue"
	// QueueMarkerSource describes how queue admission is detected.
	QueueMarkerSource = `PR comment "` + QueueMarker + `" (search)`
	searchPerPage     = 100
	// searchMaxPage is GitHub's 1000 result cap on search.
	searchMaxPage = 10
)

// QueueMerged returns the numbers of PRs merged into base since a time that
// carry the queue's landing comment. Read-only, one search request per 100
// hits; the result is empty, not an error, when the queue never ran.
func QueueMerged(ctx context.Context, api ghactions.API, repo, base string, since time.Time) (map[int]bool, error) {
	q := fmt.Sprintf(`repo:%s is:pr is:merged merged:>=%s "%s" in:comments`, repo, since.UTC().Format("2006-01-02T15:04:05Z"), QueueMarker)
	if base != "" {
		q += " base:" + base
	}
	out := map[int]bool{}
	for page := 1; page <= searchMaxPage; page++ {
		var r struct {
			Items []struct {
				Number int `json:"number"`
			} `json:"items"`
		}
		v := url.Values{"q": {q}, "per_page": {fmt.Sprint(searchPerPage)}, "page": {fmt.Sprint(page)}}
		if err := api.Get(ctx, "search/issues?"+v.Encode(), &r); err != nil {
			return nil, err
		}
		for _, i := range r.Items {
			out[i.Number] = true
		}
		if len(r.Items) < searchPerPage {
			break
		}
	}
	return out, nil
}

// rescued counts merged PRs the loop applied an unstick action to, from the
// loop ledger saved next to the cache. A missing state file means the loop
// never ran with --apply here, which is reported as unknown, not zero.
func rescued(s Source, prs []ci.MergedPR) (*int, string) {
	dir := s.CacheDir
	if dir == "" {
		dir = DefaultCacheDir()
	}
	path := loop.DefaultStatePath(dir, s.Repo)
	if _, err := os.Stat(path); err != nil {
		return nil, panel.ReasonNoLedger
	}
	st, err := loop.LoadState(path)
	if err != nil {
		return nil, "loop state unreadable: " + err.Error()
	}
	merged := map[int]bool{}
	for _, m := range prs {
		merged[m.Number] = true
	}
	seen := map[int]bool{}
	for _, e := range st.Ledger {
		if merged[e.PR] {
			seen[e.PR] = true
		}
	}
	n := len(seen)
	return &n, ""
}
