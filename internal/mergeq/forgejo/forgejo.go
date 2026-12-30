// Package forgejo implements forge.Forge for Forgejo and Gitea (including
// Codeberg and self-hosted instances) using only the v1 REST API.
//
// Neither host has a "merge two commits" or "move a ref" endpoint, so the
// adapter drives both through short-lived pull requests, which also work for
// tokens without push access to the git protocol:
//   - a member is merged into the temporary branch by opening a PR from a
//     scratch branch at the member's exact head SHA into the temporary branch
//     and merging it with the "merge" style (a failed merge is a conflict);
//   - the base is advanced by a PR from a scratch branch at the batch tip,
//     merged with "fast-forward-only", which the host refuses when the base
//     moved.
//
// Gitea computes mergeability asynchronously, so a 405 on merge is treated as a
// conflict only after a short retry.
package forgejo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
	"github.com/hivecommons/buzzsaw/internal/mergeq/restclient"
)

const (
	pageSize     = 50
	maxPages     = 100
	mergeRetries = 10
	retryPause   = 500 * time.Millisecond
	// scratch pull request lookup: pages of the open list searched, retries
	// (each waiting retryPause doubled up to maxBackoffShift times) and the
	// response body kept in a log line.
	scratchLookupPages = 3
	lookupRetries      = 6
	maxBackoffShift    = 3
	// in-place retries of one batch member after a transport error or 5xx
	transientRetries = 2
	maxLogBody       = 120
	scratchPrefix    = "buzzsaw/scratch/"
	failedColor      = "#e11d21"
	shaDisplayLen    = 12
	// attempts (each a full mergeRetries budget) in which the host may refuse
	// a merge with 405 while reporting the pull request mergeable, before the
	// refusal is read as final. Forgejo also answers 405 for refusals that are
	// not about mergeability (branch protection, required approvals), which
	// no amount of waiting clears.
	refusedMergeableRounds = 3
)

// Config selects the repository. BaseURL is the API root, for example
// https://codeberg.org/api/v1 or https://git.example.com/api/v1.
type Config struct {
	Kind    string // "forgejo" (default) or "gitea"
	BaseURL string
	Token   string
	Repo    string // owner/name
	Labels  policy.Labels
	DryRun  bool
	HTTP    *http.Client
	// RetryPause overrides the wait between mergeability retries (tests).
	RetryPause time.Duration
	// Log, when set, receives one line per retried or recovered response.
	Log func(format string, args ...any)
	// ListCacheTTL is how long one list of open pull requests is shared by
	// ListQueued callers (the lanes of a partitioned queue). Zero lists on every call.
	ListCacheTTL time.Duration
	// GitMerge builds each batch locally with git and pushes it, instead of
	// opening one scratch branch and pull request per member. It needs the git
	// binary and push access; any git failure other than a conflict falls
	// back to the pull request path.
	GitMerge bool
	// GitDir is the bare repository used as scratch space (default: a new
	// temporary directory). GitRemote overrides the clone URL derived from BaseURL.
	GitDir, GitRemote string
}

// Forge is the Forgejo/Gitea adapter.
type Forge struct {
	c     Config
	api   restclient.Client
	stats counters
	rate  *forge.RateTracker

	snapMu sync.Mutex
	snap   []pullJSON
	snapAt time.Time

	gitMu  sync.Mutex
	gitDir string

	// refusedMu guards refused: per scratch branch, the consecutive attempts
	// whose 405 came with a mergeable verdict (see refusedMergeableRounds).
	refusedMu sync.Mutex
	refused   map[string]int
}

type counters struct{ retries, exhausted, unnumbered, reused, cleanupErrors atomic.Int64 }

// RetryStats implements forge.RetryReporter.
func (f *Forge) RetryStats() forge.RetryStats {
	return forge.RetryStats{NotFoundRetries: f.stats.retries.Load(), NotFoundExhausted: f.stats.exhausted.Load(),
		Unnumbered: f.stats.unnumbered.Load(), Reused: f.stats.reused.Load(), CleanupErrors: f.stats.cleanupErrors.Load()}
}

func (f *Forge) logf(format string, args ...any) {
	if f.c.Log != nil {
		f.c.Log(format, args...)
	}
}

// New fills defaults.
func New(c Config) *Forge {
	if c.Kind == "" {
		c.Kind = "forgejo"
	}
	if c.RetryPause == 0 {
		c.RetryPause = retryPause
	}
	c.Labels = c.Labels.WithDefaults()
	cl := restclient.Client{BaseURL: strings.TrimRight(c.BaseURL, "/") + "/repos/" + c.Repo, DryRun: c.DryRun, HTTP: c.HTTP}
	if c.Token != "" {
		cl.HeaderName, cl.HeaderVal = "Authorization", "token "+c.Token
	}
	rate := forge.NewRateTracker("X-RateLimit-Remaining", "X-RateLimit-Reset")
	cl.OnResponse = rate.Note
	return &Forge{c: c, api: cl, rate: rate}
}

// RateBudget implements forge.RateReporter: the budget the host advertised in
// its X-RateLimit-Remaining and X-RateLimit-Reset headers on the latest
// response. A host with rate limiting disabled sends no headers, so the budget
// stays unknown and the queue omits the series.
func (f *Forge) RateBudget() (forge.RateBudget, bool) { return f.rate.Budget() }

var _ forge.RateReporter = (*Forge)(nil)

func (f *Forge) Kind() string { return f.c.Kind }

func (f *Forge) do(ctx context.Context, method, path string, in, out any) (int, error) {
	return f.api.Do(ctx, method, path, in, out)
}

func (f *Forge) get(ctx context.Context, path string, out any) error {
	_, err := f.do(ctx, http.MethodGet, path, nil, out)
	return err
}

func (f *Forge) send(ctx context.Context, method, path string, in any) error {
	_, err := f.do(ctx, method, path, in, nil)
	return err
}

func branchPath(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func (f *Forge) BaseTip(ctx context.Context, base string) (string, error) {
	var b struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if _, err := f.do(ctx, http.MethodGet, "/branches/"+branchPath(base), nil, &b); err != nil {
		return "", err
	}
	return b.Commit.ID, nil
}

type pullJSON struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Draft  bool   `json:"draft"`
	Head   struct {
		SHA  string `json:"sha"`
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func isWIP(title string) bool {
	t := strings.ToLower(title)
	return strings.HasPrefix(t, "wip:") || strings.HasPrefix(t, "draft:") || strings.HasPrefix(t, "[wip]")
}

// openPulls returns every open pull request. Each page costs the host a full
// conversion of 50 pull requests, and a partitioned queue asks once per lane,
// so with ListCacheTTL set one list is shared by all lanes within the TTL.
// Callers must not modify the result.
func (f *Forge) openPulls(ctx context.Context) ([]pullJSON, error) {
	f.snapMu.Lock()
	defer f.snapMu.Unlock()
	if ttl := f.c.ListCacheTTL; ttl > 0 && f.snap != nil && time.Since(f.snapAt) < ttl {
		return f.snap, nil
	}
	var all []pullJSON
	for page := 1; page <= maxPages; page++ {
		var prs []pullJSON
		q := url.Values{"state": {"open"}, "limit": {fmt.Sprint(pageSize)}, "page": {fmt.Sprint(page)}}
		if _, err := f.do(ctx, http.MethodGet, "/pulls?"+q.Encode(), nil, &prs); err != nil {
			f.snap = nil
			return nil, err
		}
		all = append(all, prs...)
		if len(prs) < pageSize {
			break
		}
	}
	if all == nil {
		all = []pullJSON{}
	}
	f.snap, f.snapAt = all, time.Now()
	return all, nil
}

func (f *Forge) ListQueued(ctx context.Context, base string) ([]forge.PR, error) {
	prs, err := f.openPulls(ctx)
	if err != nil {
		return nil, err
	}
	var out []forge.PR
	for _, p := range prs {
		if p.Base.Ref != base || strings.HasPrefix(p.Title, scratchTitle) {
			continue
		}
		names := make([]string, len(p.Labels))
		for i, l := range p.Labels {
			names[i] = l.Name
		}
		v := f.c.Labels.Evaluate(names, p.Draft || isWIP(p.Title))
		if !v.Admitted {
			continue
		}
		if landed, err := f.merged(ctx, base, p.Head.SHA); err != nil {
			return nil, err
		} else if landed {
			continue
		}
		out = append(out, v.PR(p.Number, p.Head.SHA))
	}
	return out, nil
}

const scratchTitle = "buzzsaw: "

func (f *Forge) createBranch(ctx context.Context, name, from string) error {
	_, err := f.do(ctx, http.MethodPost, "/branches", map[string]string{"new_branch_name": name, "old_ref_name": from}, nil)
	return err
}

// openScratchPR opens the scratch pull request and returns its number, or 0
// when there is nothing to merge because the commit is already in target.
//
// Any create error, including a client timeout (status 0), is returned as is:
// an earlier version treated status 0 as success, so a timed-out create under
// load was merged as pull request number 0 and the host answered 404
// GetPullRequestByIndex whatever the retry (#90). A 2xx body without a number
// (the API serialises a failed lookup as null) is recovered by looking the
// pull request up by its head and base. A 409 means the same pull request is
// already open (an earlier attempt that timed out client side), and is merged
// rather than mistaken for "already contained". When the pull request that
// answered 409 is not open any more, only the host's compare can tell a
// merged one (nothing left to merge) from a closed one (the member has not
// landed), so the failed lookup alone never counts as "already contained".
func (f *Forge) openScratchPR(ctx context.Context, target, scratch, sha, title string) (int, error) {
	var raw json.RawMessage
	_, err := f.do(ctx, http.MethodPost, "/pulls", map[string]string{"head": scratch, "base": target, "title": scratchTitle + title}, &raw)
	switch restclient.Status(err) {
	case 0:
		if err != nil {
			return 0, err
		}
		var pr struct {
			Number int `json:"number"`
		}
		_ = json.Unmarshal(raw, &pr)
		if pr.Number >= 1 {
			return pr.Number, nil
		}
		f.stats.unnumbered.Add(1)
		f.logf("forgejo: create scratch pull request %s -> %s answered without a number (body %q), looking it up", scratch, target, string(raw[:min(len(raw), maxLogBody)]))
		n, err := f.findScratchPR(ctx, target, scratch, sha)
		if err != nil {
			return 0, fmt.Errorf("scratch pull request %s -> %s created without a number: %w", scratch, target, err)
		}
		return n, nil
	case http.StatusConflict:
		n, lerr := f.findScratchPR(ctx, target, scratch, sha)
		if lerr == nil {
			f.stats.reused.Add(1)
			f.logf("forgejo: scratch pull request %s -> %s already open as #%d, merging it", scratch, target, n)
			return n, nil
		}
		// Merged or closed, or the lookup failed: ask the host whether the
		// commit landed instead of guessing "already contained".
		contained, cerr := f.merged(ctx, target, sha)
		switch {
		case cerr != nil:
			return 0, fmt.Errorf("scratch pull request %s -> %s answered 409 and is not open (lookup: %v); whether %s is in %s is unknown: %w", scratch, target, lerr, shortSHA(sha), target, cerr)
		case !contained:
			return 0, fmt.Errorf("scratch pull request %s -> %s answered 409 but is not open (lookup: %v) and %s is not contained in %s", scratch, target, lerr, shortSHA(sha), target)
		}
		f.logf("forgejo: scratch pull request %s -> %s answered 409 and %s is already in %s: nothing to merge", scratch, target, shortSHA(sha), target)
		return 0, nil // merged already: nothing to merge
	case http.StatusUnprocessableEntity:
		return 0, nil // nothing to merge: already contained
	}
	return 0, err
}

// findScratchPR returns the open pull request from head into base, waiting a
// bounded time for a just-created one to show up in the list. The head must
// point at sha in this repository: a fork can carry a branch with the scratch
// name, and a pull request opened from it must not be merged as ours.
func (f *Forge) findScratchPR(ctx context.Context, base, head, sha string) (int, error) {
	for attempt := 0; ; attempt++ {
		for page := 1; page <= scratchLookupPages; page++ {
			var prs []pullJSON
			q := url.Values{"state": {"open"}, "sort": {"recentupdate"}, "limit": {fmt.Sprint(pageSize)}, "page": {fmt.Sprint(page)}}
			if _, err := f.do(ctx, http.MethodGet, "/pulls?"+q.Encode(), nil, &prs); err != nil {
				return 0, err
			}
			for _, p := range prs {
				if p.Head.Ref != head || p.Base.Ref != base || p.Head.SHA != sha {
					continue
				}
				if p.Head.Repo != nil && p.Head.Repo.FullName != f.c.Repo {
					continue // a fork's branch with the scratch name
				}
				return p.Number, nil
			}
			if len(prs) < pageSize {
				break
			}
		}
		if attempt >= lookupRetries {
			return 0, fmt.Errorf("no open pull request from %s into %s", head, base)
		}
		if err := f.backoff(ctx, attempt); err != nil {
			return 0, err
		}
	}
}

// backoff waits RetryPause doubled per attempt up to maxBackoffShift times,
// returning early with the context error when ctx is cancelled.
func (f *Forge) backoff(ctx context.Context, attempt int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(f.c.RetryPause << min(attempt, maxBackoffShift)):
		return nil
	}
}

// shortSHA shortens a commit id for logs, branch names and errors.
func shortSHA(sha string) string { return sha[:min(len(sha), shaDisplayLen)] }

// errMergeChecking wraps a merge refusal whose cause the host has not computed
// yet. A caller must not read it as a conflict or a moved base: the queue
// retries the merge on a later tick instead of ejecting a PR or dropping its
// pipeline.
var errMergeChecking = errors.New("forgejo: mergeability is still being computed")

// pullMergeable reads the host's own mergeability verdict for an open pull
// request. known is false while the host is still computing (the field is
// null) and when the read fails; a caller must not read that as a conflict.
func (f *Forge) pullMergeable(ctx context.Context, number int) (mergeable, known bool) {
	var pr struct {
		Mergeable *bool `json:"mergeable"`
	}
	if err := f.get(ctx, fmt.Sprintf("/pulls/%d", number), &pr); err != nil || pr.Mergeable == nil {
		return false, false
	}
	return *pr.Mergeable, true
}

// scratchPRClosed reports whether scratch pull request number is closed for
// good: closed without having been merged. The host closes the pull requests
// of a deleted branch after the delete itself answered (Forgejo and Gitea
// both do it from a queue), and matches them by branch name, so a pull
// request opened into a re-created branch of the same name is closed by the
// deletion event of the branch it replaced. A pull request that is not there
// (yet) is reported as not closed: the merge retries decide that case.
func (f *Forge) scratchPRClosed(ctx context.Context, number int) bool {
	var pr struct {
		State  string `json:"state"`
		Merged bool   `json:"merged"`
	}
	if err := f.get(ctx, fmt.Sprintf("/pulls/%d", number), &pr); err != nil {
		return false
	}
	return pr.State == "closed" && !pr.Merged
}

// refusedAgain counts one more attempt whose 405 came with a mergeable
// verdict on scratch, and reports whether it is still within
// refusedMergeableRounds.
func (f *Forge) refusedAgain(scratch string) bool {
	f.refusedMu.Lock()
	defer f.refusedMu.Unlock()
	if f.refused == nil {
		f.refused = map[string]int{}
	}
	f.refused[scratch]++
	return f.refused[scratch] <= refusedMergeableRounds
}

// clearRefused forgets the refusals counted on scratch.
func (f *Forge) clearRefused(scratch string) {
	f.refusedMu.Lock()
	defer f.refusedMu.Unlock()
	delete(f.refused, scratch)
}

// mergeScratch lands commit sha into target through a scratch branch and PR.
// It returns the host status of the merge call: 0 on success.
//
// The scratch branch is deleted only when no open pull request can be left
// behind on it: the host closes a pull request whose head branch is gone, and
// an error must not close the pull request a lost create left open: the next
// attempt reuses it through the 409 path of openScratchPR. A pull request the
// host closed under the merge (the deletion event of a re-created branch, see
// scratchPRClosed) is replaced with a fresh one instead of retried.
func (f *Forge) mergeScratch(ctx context.Context, target, sha, style, title string) (int, error) {
	scratch := scratchPrefix + shortSHA(sha) + "-" + style
	if err := f.createBranch(ctx, scratch, sha); err != nil && restclient.Status(err) != http.StatusConflict {
		return 0, err
	}
	keepScratch := true
	defer func() {
		if !keepScratch {
			_ = f.DeleteRef(ctx, scratch)
		}
	}()
	number, err := f.openScratchPR(ctx, target, scratch, sha, title)
	if err != nil {
		return 0, err // keep the branch: the create may have opened a pull request after all
	}
	if number == 0 {
		keepScratch = false // no pull request exists: already contained
		return http.StatusNoContent, nil
	}
	for attempt := 0; ; attempt++ {
		_, err = f.do(ctx, http.MethodPost, fmt.Sprintf("/pulls/%d/merge", number), map[string]any{"Do": style, "MergeTitleField": title}, nil)
		st := restclient.Status(err)
		if st == http.StatusNotFound {
			if attempt >= mergeRetries {
				f.stats.exhausted.Add(1)
				f.logf("forgejo: merge of scratch pull request #%d (%s -> %s) still 404 after %d retries: %v", number, scratch, target, attempt, err)
			} else {
				f.stats.retries.Add(1)
			}
		}
		if st == http.StatusNotFound && attempt < mergeRetries && f.scratchPRClosed(ctx, number) {
			// The host closes the pull requests of a deleted branch from a
			// queue, after the delete itself answered, and by branch name
			// alone: a scratch pull request opened into a re-created branch
			// of the same name is closed by the deletion event of the branch
			// it replaced, and the merge of the dead pull request answers
			// 404 forever. No retry can land it: open a fresh one (a closed
			// pull request does not block the create) and merge that.
			f.logf("forgejo: scratch pull request #%d (%s -> %s) was closed by the host, replacing it", number, scratch, target)
			number, err = f.openScratchPR(ctx, target, scratch, sha, title)
			if err != nil {
				return 0, err // keep the branch: the create may have opened a pull request after all
			}
			if number == 0 {
				keepScratch = false // no pull request exists: already contained
				return http.StatusNoContent, nil
			}
			continue
		}
		if err == nil {
			f.clearRefused(scratch)
			keepScratch = false // merged: the branch is only clutter now
			return st, nil
		}
		if st == http.StatusMethodNotAllowed && attempt >= mergeRetries {
			// 405 is what the host answers while it is still computing
			// mergeability as well as after it computed a conflict (#109), so
			// only the pull request's own verdict decides. Under the
			// integration lane's load the checks outlived this retry budget on
			// the testbed, and reading them as conflicts ejected good PRs
			// while reading their landings as moved bases rebuilt whole
			// pipelines (#14). An unknown verdict keeps the scratch branch
			// and pull request for the next attempt. A mergeable verdict
			// with a 405 is retried only refusedMergeableRounds times: the
			// host also refuses with 405 for reasons waiting does not clear.
			mergeable, known := f.pullMergeable(ctx, number)
			if !known || (mergeable && f.refusedAgain(scratch)) {
				return st, fmt.Errorf("%w: scratch pull request #%d (%s -> %s) answered %d after %d attempts: %w",
					errMergeChecking, number, scratch, target, st, attempt+1, err)
			}
			f.clearRefused(scratch)
			keepScratch = false // the host's refusal is final: closing the pull request is the cleanup
			return st, err
		}
		// 405 is also what the host answers while it is still computing
		// mergeability for a just-created pull request.
		if (st != http.StatusNotFound && st != http.StatusMethodNotAllowed) || attempt >= mergeRetries {
			return st, err // keep the branch: the pull request stays open for the next attempt
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(f.c.RetryPause):
		}
	}
}

// isTransient reports a 5xx answer or a network error such as a client timeout.
func isTransient(st int, err error) bool {
	var ne net.Error
	return st >= http.StatusInternalServerError || errors.As(err, &ne)
}

// mergeMember merges one batch member into the temp ref. A transport error or
// a 5xx answer (an overloaded host) is retried here, after a pause, instead of
// failing the whole batch: failing deletes the temp ref and throws away the
// members already merged into it, and the next tick rebuilds all of them, which
// adds load to the host that was already struggling. Retrying is safe because
// the scratch branch is kept and a pull request a lost create left open is
// reused through the 409 path.
func (f *Forge) mergeMember(ctx context.Context, name string, m forge.PR) (int, error) {
	for attempt := 0; ; attempt++ {
		st, err := f.mergeScratch(ctx, name, m.HeadSHA, "merge", fmt.Sprintf("Merge #%d into queue batch", m.Number))
		if err == nil || attempt >= transientRetries || !isTransient(st, err) {
			return st, err
		}
		f.logf("forgejo: merging #%d into %s failed (%v), retrying in place", m.Number, name, err)
		if err := f.backoff(ctx, attempt); err != nil {
			return 0, err
		}
	}
}

func (f *Forge) CreateTempRef(ctx context.Context, name, parent string, members []forge.PR) (string, error) {
	if f.c.GitMerge && !f.c.DryRun {
		sha, err := f.gitTempRef(ctx, name, parent, members)
		var ce *forge.ConflictError
		if err == nil || errors.As(err, &ce) || ctx.Err() != nil {
			return sha, err
		}
		f.logf("forgejo: git merge of %s failed (%v), using pull requests", name, err)
	}
	if err := f.createBranch(ctx, name, parent); err != nil {
		return "", err
	}
	for _, m := range members {
		st, err := f.mergeMember(ctx, name, m)
		if errors.Is(err, errMergeChecking) {
			// Not a conflict: the host has not answered yet. Abandon this
			// attempt and let the queue retry with the PR still admitted.
			// The queue names every attempt's temp ref afresh, so this one
			// is not reused: deleting it closes its scratch pull requests,
			// and the next attempt merges every member again into a new
			// temp ref (the scratch branches are kept and reused).
			forge.CleanupDelete(ctx, f, name, &f.stats.cleanupErrors, f.c.Log)
			return "", err
		}
		switch {
		case st == http.StatusMethodNotAllowed || st == http.StatusConflict:
			forge.CleanupDelete(ctx, f, name, &f.stats.cleanupErrors, f.c.Log)
			return "", &forge.ConflictError{PR: m.Number}
		case err != nil:
			forge.CleanupDelete(ctx, f, name, &f.stats.cleanupErrors, f.c.Log)
			return "", err
		}
	}
	return f.BaseTip(ctx, name)
}

// RefStatus rules a batch ref green only after reading every page of the
// commit's status listing. A read of the first page alone (the server's
// default page) can miss a failing context past it and land a red batch, so
// the listing is paged to its end; filling every page up to maxPages is an
// error, not a truncated success, and the queue retries instead of ruling on
// a partial read.
func (f *Forge) RefStatus(ctx context.Context, _ string, sha string) (forge.Status, error) {
	type statusJSON struct {
		Context string `json:"context"`
		Status  string `json:"status"`
		State   string `json:"state"`
	}
	var all []statusJSON
	for page := 1; ; page++ {
		var cs struct {
			Statuses []statusJSON `json:"statuses"`
		}
		q := url.Values{"limit": {fmt.Sprint(pageSize)}, "page": {fmt.Sprint(page)}}
		if _, err := f.do(ctx, http.MethodGet, "/commits/"+sha+"/status?"+q.Encode(), nil, &cs); err != nil {
			return forge.Status{}, err
		}
		all = append(all, cs.Statuses...)
		if len(cs.Statuses) < pageSize {
			break
		}
		if page >= maxPages {
			return forge.Status{}, fmt.Errorf("forgejo: status listing of %s filled all %d pages", shortSHA(sha), maxPages)
		}
	}
	seen := map[string]bool{}
	pending := false
	for _, s := range all {
		state := s.Status
		if state == "" {
			state = s.State
		}
		seen[s.Context] = true
		switch state {
		case "failure", "error":
			return forge.Status{State: forge.Failure, Detail: s.Context + " " + state}, nil
		case "success", "warning":
		default:
			pending = true
		}
	}
	for _, r := range f.c.Labels.RequiredChecks {
		pending = pending || !seen[r]
	}
	if pending || len(seen) == 0 {
		return forge.Status{State: forge.Pending}, nil
	}
	return forge.Status{State: forge.Success}, nil
}

func (f *Forge) FastForward(ctx context.Context, base, sha string) error {
	st, err := f.mergeScratch(ctx, base, sha, "fast-forward-only", "Land queue batch")
	if errors.Is(err, errMergeChecking) {
		return err // not a moved base: the queue keeps the batch and retries with the same scratch pull request
	}
	if st == http.StatusMethodNotAllowed || st == http.StatusConflict || divergedFastForward(err) {
		return forge.RefusedLanding(ctx, f, base, err, func(tip string) (bool, error) { return f.merged(ctx, sha, tip) })
	}
	return err
}

// divergedFastForward reports the refusal a live host sends as HTTP 500 when
// the base moved: "Merge DivergingFastForwardOnly Error".
func divergedFastForward(err error) bool {
	var ae *restclient.APIError
	return errors.As(err, &ae) && strings.Contains(ae.Body, "DivergingFastForwardOnly")
}

func (f *Forge) DeleteRef(ctx context.Context, name string) error {
	_, err := f.do(ctx, http.MethodDelete, "/branches/"+branchPath(name), nil, nil)
	switch restclient.Status(err) {
	case http.StatusNotFound, http.StatusUnprocessableEntity:
		return nil
	case http.StatusInternalServerError:
		// A live host answers 500 "object does not exist" for a branch that is
		// already gone; confirm before treating it as success.
		if _, gerr := f.do(ctx, http.MethodGet, "/branches/"+branchPath(name), nil, nil); restclient.Status(gerr) == http.StatusNotFound {
			return nil
		}
	}
	return err
}

// merged reports whether sha is already contained in base, a branch or a
// commit. The host does not mark a member pull request merged when the queue
// lands a batch containing its head, so ListQueued asks.
func (f *Forge) merged(ctx context.Context, base, sha string) (bool, error) {
	var cmp struct {
		TotalCommits int `json:"total_commits"`
	}
	if err := f.get(ctx, "/compare/"+branchPath(base)+"..."+sha, &cmp); err != nil {
		return false, err
	}
	return cmp.TotalCommits == 0, nil
}

// ListRefs returns branch names that start with prefix. The v1 API has no
// prefix filter, so every page of branches is read and filtered here.
func (f *Forge) ListRefs(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	for page := 1; page <= maxPages; page++ {
		var bs []struct {
			Name string `json:"name"`
		}
		q := url.Values{"limit": {fmt.Sprint(pageSize)}, "page": {fmt.Sprint(page)}}
		if err := f.get(ctx, "/branches?"+q.Encode(), &bs); err != nil {
			return nil, err
		}
		for _, b := range bs {
			if strings.HasPrefix(b.Name, prefix) {
				out = append(out, b.Name)
			}
		}
		if len(bs) < pageSize {
			break
		}
	}
	return out, nil
}

func (f *Forge) Comment(ctx context.Context, number int, body string) error {
	return f.send(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/comments", number), map[string]string{"body": body})
}

// labelID resolves a label name, creating it when create is set.
func (f *Forge) labelID(ctx context.Context, name string, create bool) (int64, bool, error) {
	var ls []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	for page := 1; page <= maxPages; page++ {
		ls = nil
		if _, err := f.do(ctx, http.MethodGet, fmt.Sprintf("/labels?limit=%d&page=%d", pageSize, page), nil, &ls); err != nil {
			return 0, false, err
		}
		for _, l := range ls {
			if l.Name == name {
				return l.ID, true, nil
			}
		}
		if len(ls) < pageSize {
			break
		}
	}
	if !create {
		return 0, false, nil
	}
	var l struct {
		ID int64 `json:"id"`
	}
	if _, err := f.do(ctx, http.MethodPost, "/labels", map[string]string{"name": name, "color": failedColor}, &l); err != nil {
		return 0, false, err
	}
	return l.ID, true, nil
}

func (f *Forge) Dequeue(ctx context.Context, number int, reason string) error {
	failed, _, err := f.labelID(ctx, f.c.Labels.Failed, true)
	if err != nil {
		return err
	}
	if _, err := f.do(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/labels", number), map[string][]int64{"labels": {failed}}, nil); err != nil {
		return err
	}
	if id, ok, err := f.labelID(ctx, f.c.Labels.Queue, false); err != nil {
		return err
	} else if ok {
		_, err := f.do(ctx, http.MethodDelete, fmt.Sprintf("/issues/%d/labels/%d", number, id), nil, nil)
		if err != nil && restclient.Status(err) != http.StatusNotFound {
			return err
		}
	}
	return f.Comment(ctx, number, "Removed from the merge queue: "+reason)
}

var (
	_ forge.Forge     = (*Forge)(nil)
	_ forge.RefLister = (*Forge)(nil)
)
