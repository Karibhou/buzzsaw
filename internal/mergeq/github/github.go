// Package github implements forge.Forge for github.com and GitHub Enterprise
// Server using only the plain REST API: temporary branches, the merges API,
// commit statuses and check runs, and a non-force ref update. It does not use
// the native merge queue or the merge_group event, so it works wherever those
// are unavailable (GHE versions without queues, user-owned private repos).
//
// The queue's identity needs push access to the base branch (a ruleset bypass
// or an unprotected base). Merging is by merge commit: PR heads stay ancestors
// of base, so authorship, DCO trailers and GitHub's "merged" state are kept.
package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ghrest"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

const (
	perPage       = 100
	maxPages      = 50
	defaultLabel  = "queue"
	defaultFailed = "queue/failed"
	defaultHold   = "hold"
	refPrefix     = "refs/heads/"
)

// DefaultExcludeBranchPrefixes are forward-merge branches.
var DefaultExcludeBranchPrefixes = []string{"sync/", "topup/"}

// Config selects the repository and the labels that carry policy.
type Config struct {
	BaseURL string // https://ghe.example.com/api/v3 for GHE
	Token   string
	// TokenSource, when set, supplies the token per request (GitHub App
	// installation tokens that refresh); it replaces Token.
	TokenSource    func(context.Context) (string, error)
	Repo           string // owner/name
	QueueLabel     string
	FailedLabel    string
	HoldLabels     []string
	PriorityLabels map[string]int
	// RequiredChecks, when set, must all be present and green on a commit.
	RequiredChecks []string
	// AdmitLabels, when set, replaces QueueLabel and AdmitAnyLabels: a PR is
	// admitted when it carries every one of these labels (for example lgtm
	// and approved).
	AdmitLabels []string
	// AdmitAnyLabels, when set, replaces QueueLabel: a PR is admitted when it
	// carries any one of these labels (another governor's stage labels).
	AdmitAnyLabels []string
	// ExcludeBranchPrefixes lists head branch prefixes that never enter the
	// queue (forward-merge PRs must stay merge commits, not batched).
	// nil means DefaultExcludeBranchPrefixes; an empty non-nil slice disables.
	ExcludeBranchPrefixes []string
	// AllowForks admits PRs whose head repository is not Repo.
	AllowForks bool
	// DryRun refuses every non-GET request, so the adapter can watch a live
	// repository without any chance of writing to it.
	DryRun bool
	// Log, when set, receives one line when a rate-limit wait long enough to
	// look like a stall begins, so an operator can tell a spent budget from
	// an unreachable host.
	Log        func(format string, args ...any)
	HTTPClient *http.Client
}

// ErrDryRun is returned for a write attempted with Config.DryRun set.
var ErrDryRun = ghrest.ErrDryRun

// Forge is the GitHub adapter.
type Forge struct {
	c  Config
	rc *ghrest.Client // the shared GitHub REST transport: headers, retries, rate-limit waits

	// cleanupErrors counts temp ref deletes that failed while rolling back a
	// failed batch build, so a leaked branch is visible without a log.
	cleanupErrors atomic.Int64
}

// New fills defaults.
func New(c Config) *Forge {
	if c.BaseURL == "" {
		c.BaseURL = ghrest.DefaultBaseURL
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.QueueLabel == "" {
		c.QueueLabel = defaultLabel
	}
	if c.FailedLabel == "" {
		c.FailedLabel = defaultFailed
	}
	if len(c.HoldLabels) == 0 {
		c.HoldLabels = []string{defaultHold}
	}
	if c.ExcludeBranchPrefixes == nil {
		c.ExcludeBranchPrefixes = DefaultExcludeBranchPrefixes
	}
	// No retries: the queue's writes are batch builds, and a retried create
	// that actually landed answers 422 on the already-created ref, which
	// reads as a conflict and tears the batch down. Rate-limit resets due
	// within a quarter hour are waited out, as before.
	return &Forge{c: c, rc: &ghrest.Client{
		BaseURL: c.BaseURL, Token: c.Token, TokenSource: c.TokenSource,
		HTTP: c.HTTPClient, DryRun: c.DryRun, Log: c.Log,
		MaxAttempts: 1, MaxRateWait: ghrest.DefaultMaxRateWait,
	}}
}

func (g *Forge) Kind() string { return "github" }

func (g *Forge) do(ctx context.Context, method, path string, in, out any) (int, error) {
	return g.rc.Do(ctx, method, "/repos/"+g.c.Repo+path, in, out)
}

// RateRemaining is the request budget GitHub reported on the latest response.
func (g *Forge) RateRemaining() (int, bool) {
	rem, _, known := g.rc.RateBudget()
	return rem, known
}

// RateBudget implements forge.RateReporter: the budget GitHub advertised in its
// X-RateLimit-Remaining and -Reset headers on the latest response.
func (g *Forge) RateBudget() (forge.RateBudget, bool) {
	rem, reset, known := g.rc.RateBudget()
	return forge.RateBudget{Remaining: rem, Reset: reset}, known
}

// RetryStats implements forge.RetryReporter. The adapter retries nothing, so
// every reading is zero except the temp ref deletes that failed while rolling
// back a failed batch build.
func (g *Forge) RetryStats() forge.RetryStats {
	return forge.RetryStats{CleanupErrors: g.cleanupErrors.Load()}
}

// Request is one REST call under /repos/OWNER/REPO, sharing the adapter's auth,
// dry-run guard and rate-limit handling. It returns the HTTP status.
func (g *Forge) Request(ctx context.Context, method, path string, in, out any) (int, error) {
	return g.do(ctx, method, path, in, out)
}

func (g *Forge) BaseTip(ctx context.Context, base string) (string, error) {
	var r struct {
		Object struct{ SHA string } `json:"object"`
	}
	if _, err := g.do(ctx, http.MethodGet, "/git/ref/heads/"+forge.RefPath(base), nil, &r); err != nil {
		return "", err
	}
	return r.Object.SHA, nil
}

// excluded reports whether a PR must stay out of the queue.
func (g *Forge) excluded(headRef string, sameRepo bool) bool {
	if !sameRepo && !g.c.AllowForks {
		return true
	}
	for _, p := range g.c.ExcludeBranchPrefixes {
		if p != "" && strings.HasPrefix(headRef, p) {
			return true
		}
	}
	return false
}

func (g *Forge) ListQueued(ctx context.Context, base string) ([]forge.PR, error) {
	var out []forge.PR
	for page := 1; page <= maxPages; page++ {
		var prs []struct {
			Number int  `json:"number"`
			Draft  bool `json:"draft"`
			Head   struct {
				SHA  string `json:"sha"`
				Ref  string `json:"ref"`
				Repo *struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"head"`
			Labels []struct {
				Name string `json:"name"`
			} `json:"labels"`
		}
		q := url.Values{"state": {"open"}, "base": {base}, "per_page": {fmt.Sprint(perPage)}, "page": {fmt.Sprint(page)}}
		if _, err := g.do(ctx, http.MethodGet, "/pulls?"+q.Encode(), nil, &prs); err != nil {
			return nil, err
		}
		for _, p := range prs {
			if g.excluded(p.Head.Ref, p.Head.Repo != nil && strings.EqualFold(p.Head.Repo.FullName, g.c.Repo)) {
				continue
			}
			pr := forge.PR{Number: p.Number, HeadSHA: p.Head.SHA, Hold: p.Draft}
			queued, failed := false, false
			have := map[string]bool{}
			for _, l := range p.Labels {
				have[l.Name] = true
				queued = queued || l.Name == g.c.QueueLabel
				failed = failed || l.Name == g.c.FailedLabel
				for _, h := range g.c.HoldLabels {
					pr.Hold = pr.Hold || l.Name == h
				}
				if v, ok := g.c.PriorityLabels[l.Name]; ok && v > pr.Priority {
					pr.Priority = v
				}
			}
			if len(g.c.AdmitAnyLabels) > 0 {
				queued = slices.ContainsFunc(g.c.AdmitAnyLabels, func(a string) bool { return have[a] })
			}
			if len(g.c.AdmitLabels) > 0 {
				queued = true
				for _, a := range g.c.AdmitLabels {
					queued = queued && have[a]
				}
			}
			if queued && !failed {
				out = append(out, pr)
			}
		}
		if len(prs) < perPage {
			break
		}
	}
	return out, nil
}

func (g *Forge) CreateTempRef(ctx context.Context, name, parent string, members []forge.PR) (string, error) {
	body := map[string]string{"ref": refPrefix + name, "sha": parent}
	if _, err := g.do(ctx, http.MethodPost, "/git/refs", body, nil); err != nil {
		return "", err
	}
	tip := parent
	for _, m := range members {
		var r struct {
			SHA string `json:"sha"`
		}
		code, err := g.do(ctx, http.MethodPost, "/merges", map[string]string{
			"base": name, "head": m.HeadSHA, "commit_message": fmt.Sprintf("Merge #%d into queue batch", m.Number),
		}, &r)
		var ae *ghrest.APIError
		switch {
		case errors.As(err, &ae) && ae.Status == http.StatusConflict:
			forge.CleanupDelete(ctx, g, name, &g.cleanupErrors, g.c.Log)
			return "", &forge.ConflictError{PR: m.Number}
		case err != nil:
			forge.CleanupDelete(ctx, g, name, &g.cleanupErrors, g.c.Log)
			return "", err
		case code == http.StatusCreated:
			tip = r.SHA
		}
		// 204: head already contained; tip unchanged.
	}
	return tip, nil
}

// commitStatus is one status context report on a commit.
type commitStatus struct {
	Context string `json:"context"`
	State   string `json:"state"`
}

// checkRun is one check run on a commit.
type checkRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	CheckSuite struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
}

// checkSuite is one check suite on a commit.
type checkSuite struct {
	ID         int64  `json:"id"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// allPages drives fetch once per page until a page holds fewer than perPage
// items, which marks the end of a listing. Filling every page up to maxPages
// is an error, not a truncated success: a listing too long to read in full
// must never look complete to a caller that decides whether a batch lands.
func allPages(fetch func(page int) (int, error)) error {
	for page := 1; page <= maxPages; page++ {
		n, err := fetch(page)
		if err != nil {
			return err
		}
		if n < perPage {
			return nil
		}
	}
	return fmt.Errorf("github: listing filled all %d pages", maxPages)
}

// pagedListing reads every page of the /commits/{sha}/{suffix} listing into a
// slice. Each response page is decoded into a fresh envelope of type E, and
// items extracts the slice the envelope carries, whose elements are added to
// the result; what names the listing in error messages. AllPages stops at the
// first short page and refuses a listing that fills the page cap, so no page
// left unread can hide a verdict.
func pagedListing[E, T any](g *Forge, ctx context.Context, sha, suffix, what string, items func(*E) []T) ([]T, error) {
	var out []T
	if err := allPages(func(page int) (int, error) {
		var env E
		if _, err := g.do(ctx, http.MethodGet, fmt.Sprintf("/commits/%s/%s?per_page=%d&page=%d", sha, suffix, perPage, page), nil, &env); err != nil {
			return 0, err
		}
		found := items(&env)
		out = append(out, found...)
		return len(found), nil
	}); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return out, nil
}

// combinedStatus reads every page of the combined commit status listing for
// sha. It returns the statuses and the state GitHub rolled up over all of
// them, which the caller consults as the last word on the status half of a
// verdict.
func (g *Forge) combinedStatus(ctx context.Context, sha string) ([]commitStatus, string, error) {
	type envelope struct {
		State    string         `json:"state"`
		Statuses []commitStatus `json:"statuses"`
	}
	var combined string
	statuses, err := pagedListing(g, ctx, sha, "status", "commit statuses", func(e *envelope) []commitStatus {
		combined = e.State
		return e.Statuses
	})
	if err != nil {
		return nil, "", err
	}
	return statuses, combined, nil
}

// checkRunsOn reads every page of the check-run listing for sha.
func (g *Forge) checkRunsOn(ctx context.Context, sha string) ([]checkRun, error) {
	type envelope struct {
		CheckRuns []checkRun `json:"check_runs"`
	}
	return pagedListing(g, ctx, sha, "check-runs", "check runs", func(e *envelope) []checkRun {
		return e.CheckRuns
	})
}

func (g *Forge) RefStatus(ctx context.Context, _ string, sha string) (forge.Status, error) {
	statuses, combined, err := g.combinedStatus(ctx, sha)
	if err != nil {
		return forge.Status{}, err
	}
	runs, err := g.checkRunsOn(ctx, sha)
	if err != nil {
		return forge.Status{}, err
	}
	seen := map[string]bool{}
	pending := false
	for _, s := range statuses {
		seen[s.Context] = true
		switch s.State {
		case "failure", "error":
			return forge.Status{State: forge.Failure, Detail: s.Context + " " + s.State}, nil
		case "pending":
			pending = true
		}
	}
	// The combined state covers every status on the commit, so it is the last
	// word: if GitHub rolled the commit up as failing, no green page one can
	// make the batch land.
	if combined == "failure" {
		return forge.Status{State: forge.Failure, Detail: "combined commit status failure"}, nil
	}
	// Several workflow runs can report the same check name on one commit: a
	// stacked batch ref is created at its parent's commit, which starts (and
	// then cancels) a second run there. A cancelled run is not a verdict.
	type verdict struct{ ok, cancelled, running bool }
	byName := map[string]*verdict{}
	// A run cancelled by its concurrency group still reports its always() jobs
	// as failed, so a failure only counts when its whole workflow run (check
	// suite) finished and was not cancelled.
	var suites map[int64]string
	for _, c := range runs {
		seen[c.Name] = true
		v := byName[c.Name]
		if v == nil {
			v = &verdict{}
			byName[c.Name] = v
		}
		if c.Status != "completed" {
			v.running = true
			continue
		}
		switch c.Conclusion {
		case "success", "neutral", "skipped":
			v.ok = true
		case "cancelled":
			v.cancelled = true
		default:
			if suites == nil {
				var err error
				if suites, err = g.suiteConclusions(ctx, sha); err != nil {
					return forge.Status{}, err
				}
			}
			switch suites[c.CheckSuite.ID] {
			case "cancelled":
				v.cancelled = true
			case "":
				v.running = true
			default:
				return forge.Status{State: forge.Failure, Detail: c.Name + " " + c.Conclusion}, nil
			}
		}
	}
	for _, v := range byName {
		if v.running || (!v.ok && v.cancelled) {
			pending = true
		}
	}
	for _, r := range g.c.RequiredChecks {
		if !seen[r] {
			pending = true
		}
	}
	if pending || len(seen) == 0 {
		return forge.Status{State: forge.Pending}, nil
	}
	return forge.Status{State: forge.Success}, nil
}

// suiteConclusions maps check suite ids on a commit to their conclusion, empty
// while the suite is still running. Every page is read, so a suite past page
// one cannot keep a finished failure looking pending.
func (g *Forge) suiteConclusions(ctx context.Context, sha string) (map[int64]string, error) {
	type envelope struct {
		CheckSuites []checkSuite `json:"check_suites"`
	}
	suites, err := pagedListing(g, ctx, sha, "check-suites", "check suites", func(e *envelope) []checkSuite {
		return e.CheckSuites
	})
	if err != nil {
		return nil, err
	}
	m := map[int64]string{}
	for _, s := range suites {
		if s.Status == "completed" {
			m[s.ID] = s.Conclusion
		}
	}
	return m, nil
}

// notFastForward is the only 422 ref update refusal that means the base
// moved; branch protection and rulesets answer 422 too.
const notFastForward = "not a fast forward"

func (g *Forge) FastForward(ctx context.Context, base, sha string) error {
	_, err := g.do(ctx, http.MethodPatch, "/git/refs/heads/"+forge.RefPath(base), map[string]any{"sha": sha, "force": false}, nil)
	var ae *ghrest.APIError
	if errors.As(err, &ae) && ae.Status == http.StatusUnprocessableEntity &&
		strings.Contains(strings.ToLower(ae.Body), notFastForward) {
		return forge.ErrBaseMoved
	}
	return err
}

func (g *Forge) DeleteRef(ctx context.Context, name string) error {
	_, err := g.do(ctx, http.MethodDelete, "/git/refs/heads/"+forge.RefPath(name), nil, nil)
	var ae *ghrest.APIError
	if errors.As(err, &ae) && (ae.Status == http.StatusUnprocessableEntity || ae.Status == http.StatusNotFound) {
		return nil
	}
	return err
}

// ListRefs returns branch names that start with prefix.
func (g *Forge) ListRefs(ctx context.Context, prefix string) ([]string, error) {
	var refs []struct {
		Ref string `json:"ref"`
	}
	if _, err := g.do(ctx, http.MethodGet, "/git/matching-refs/heads/"+forge.RefPath(prefix), nil, &refs); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, strings.TrimPrefix(r.Ref, refPrefix))
	}
	return out, nil
}

func (g *Forge) Comment(ctx context.Context, number int, body string) error {
	_, err := g.do(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/comments", number), map[string]string{"body": body}, nil)
	return err
}

func (g *Forge) Dequeue(ctx context.Context, number int, reason string) error {
	if _, err := g.do(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/labels", number), map[string][]string{"labels": {g.c.FailedLabel}}, nil); err != nil {
		return err
	}
	_, err := g.do(ctx, http.MethodDelete, fmt.Sprintf("/issues/%d/labels/%s", number, url.PathEscape(g.c.QueueLabel)), nil, nil)
	var ae *ghrest.APIError
	if err != nil && !(errors.As(err, &ae) && ae.Status == http.StatusNotFound) {
		return err
	}
	return g.Comment(ctx, number, "Removed from the merge queue: "+reason)
}

var _ forge.Forge = (*Forge)(nil)
var _ forge.RateReporter = (*Forge)(nil)

// PRInfo is the read-only state of one pull request.
type PRInfo struct {
	Number    int
	State     string
	Merged    bool
	HeadSHA   string
	CreatedAt time.Time
	MergedAt  time.Time
}

type prJSON struct {
	Number    int        `json:"number"`
	State     string     `json:"state"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	MergedAt  *time.Time `json:"merged_at"`
	Head      struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

func (p prJSON) info() PRInfo {
	i := PRInfo{Number: p.Number, State: p.State, HeadSHA: p.Head.SHA, CreatedAt: p.CreatedAt}
	if p.MergedAt != nil {
		i.Merged, i.MergedAt = true, *p.MergedAt
	}
	return i
}

// PRInfo reads one pull request.
func (g *Forge) PRInfo(ctx context.Context, number int) (PRInfo, error) {
	var p prJSON
	if _, err := g.do(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d", number), nil, &p); err != nil {
		return PRInfo{}, err
	}
	return p.info(), nil
}

// MergedSince lists PRs merged into base at or after since, newest update first.
func (g *Forge) MergedSince(ctx context.Context, base string, since time.Time) ([]PRInfo, error) {
	var out []PRInfo
	for page := 1; page <= maxPages; page++ {
		var prs []prJSON
		q := url.Values{"state": {"closed"}, "base": {base}, "sort": {"updated"}, "direction": {"desc"},
			"per_page": {fmt.Sprint(perPage)}, "page": {fmt.Sprint(page)}}
		if _, err := g.do(ctx, http.MethodGet, "/pulls?"+q.Encode(), nil, &prs); err != nil {
			return nil, err
		}
		older := false
		for _, p := range prs {
			if p.UpdatedAt.Before(since) {
				older = true
				continue
			}
			if i := p.info(); i.Merged && !i.MergedAt.Before(since) {
				out = append(out, i)
			}
		}
		if older || len(prs) < perPage {
			break
		}
	}
	return out, nil
}

// HeadGreen reports whether every named check (a commit status context or a
// check run name) has at least one success and none failing on sha. It is for
// admission gates on PR heads that carry many unrelated or optional checks.
func (g *Forge) HeadGreen(ctx context.Context, sha string, names []string) (bool, error) {
	statuses, _, err := g.combinedStatus(ctx, sha)
	if err != nil {
		return false, err
	}
	runs, err := g.checkRunsOn(ctx, sha)
	if err != nil {
		return false, err
	}
	ok := map[string]bool{}
	bad := map[string]bool{}
	for _, s := range statuses {
		switch s.State {
		case "success":
			ok[s.Context] = true
		default:
			bad[s.Context] = true
		}
	}
	for _, c := range runs {
		switch {
		case c.Status != "completed":
			bad[c.Name] = true
		case c.Conclusion == "success" || c.Conclusion == "neutral":
			ok[c.Name] = true
		case c.Conclusion == "skipped" || c.Conclusion == "cancelled":
			// An earlier attempt or an unused path; another run of the name decides.
		default:
			bad[c.Name] = true
		}
	}
	for _, n := range names {
		if !ok[n] || bad[n] {
			return false, nil
		}
	}
	return true, nil
}
