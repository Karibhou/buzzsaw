// Package gitlab implements forge.Forge for gitlab.com and self-managed GitLab
// using only the v4 REST API.
//
// GitLab has no endpoint that merges a commit into a branch or moves a ref, so
// the adapter drives both through short-lived merge requests from scratch
// branches (buzzsaw/scratch/*, always deleted):
//   - a member is merged into the temporary batch branch by a scratch merge
//     request from a branch at the member's exact head SHA; a refused merge is
//     a conflict for that member;
//   - the base is advanced the same way from a branch at the batch tip, after
//     checking that the base tip is an ancestor of the batch (otherwise
//     ErrBaseMoved). With the project merge method "Fast-forward merge" the base
//     lands exactly on the tested commit; with "Merge commit" it lands on a
//     merge commit with an identical tree.
//
// A member that had to be rebased onto the batch reaches the base under a new
// SHA, so GitLab does not mark its merge request merged. The adapter closes
// that merge request itself once the batch has landed.
//
// CI status is the pipeline status of the commit.
package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
	"github.com/hivecommons/buzzsaw/internal/mergeq/restclient"
)

const (
	pageSize = 100
	maxPages = 50
	// mergeRetries bounds the rechecks of a scratch merge request that GitLab
	// refuses to merge or reports as conflicting although it cannot conflict.
	mergeRetries = 10
	// conflictRechecks is how many forced rechecks must repeat a conflict
	// before a member that could conflict is reported as conflicting.
	conflictRechecks = 3
	retryPause       = 500 * time.Millisecond
	scratchPrefix    = "buzzsaw/scratch/"
	scratchTitle     = "buzzsaw: "
	shaDisplayLen    = 12
	defaultAPI       = "https://gitlab.com/api/v4"
	// mergeabilityPolls bounds the wait for GitLab's asynchronous check.
	mergeabilityPolls = 60
	// mergeabilityWait bounds the whole wait for one scratch merge request,
	// polls, rechecks and refused merges together.
	mergeabilityWait = time.Minute
	statusMergeable  = "mergeable"
	statusConflict   = "conflict"
	statusNeedRebase = "need_rebase"
	statusChecking   = "checking"
	statusUnchecked  = "unchecked"
	statusPreparing  = "preparing"
	stateOpened      = "opened"
	// throttleWaitMax bounds the wait honored from a 429's Retry-After, so a
	// nonsensical header cannot stall the queue: a longer demand is waited
	// out in steps of this length, one log line each.
	throttleWaitMax = time.Minute
)

// Config selects the project. BaseURL is the API root, for example
// https://gitlab.example.com/api/v4 (default https://gitlab.com/api/v4).
type Config struct {
	BaseURL string
	Token   string
	Repo    string // group/project, subgroups allowed
	Labels  policy.Labels
	DryRun  bool
	HTTP    *http.Client
	// RetryPause overrides the wait between mergeability retries (tests).
	RetryPause time.Duration
	// MergeabilityWait overrides the total wait for GitLab to finish checking
	// one scratch merge request (tests).
	MergeabilityWait time.Duration
	// Log, when set, receives diagnostics for merge conflicts, refused-merge
	// retries, spent mergeability poll budgets, throttle waits and failed closes.
	Log func(format string, args ...any)
}

// Forge is the GitLab adapter.
type Forge struct {
	c   Config
	api restclient.Client

	rate *forge.RateTracker

	stats counters

	// throttleMu guards throttleUntil: when the Retry-After carried by the
	// latest 429 expires. The next request waits it out instead of failing
	// against a host that asked buzzsaw to back off.
	throttleMu    sync.Mutex
	throttleUntil time.Time

	// rebasedMu guards rebased and unclosed. rebased holds the live temp refs
	// with rebased members, by ref name; landing or deleting a ref drops its
	// entry. unclosed holds the landed members whose merge request could not
	// be closed yet, by IID.
	rebasedMu sync.Mutex
	rebased   map[string]rebasedBatch
	unclosed  map[int]landedMember
}

// landedMember is the base a member landed on and the head it was admitted at.
type landedMember struct{ base, sha string }

// rebasedBatch is a temp ref tip and the members whose admitted head is not in
// it because GitLab rebased them.
type rebasedBatch struct {
	tip     string
	members []forge.PR
}

// counters are the retry readings the queue exposition reports.
type counters struct{ mergeRetries, pollExhausted, cleanupErrors atomic.Int64 }

// RetryStats implements forge.RetryReporter: the refused merges retried and
// the mergeability poll budgets spent. They reach the queue exposition
// through the forge retry families the Forgejo adapter also reports.
func (f *Forge) RetryStats() forge.RetryStats {
	return forge.RetryStats{NotFoundRetries: f.stats.mergeRetries.Load(), NotFoundExhausted: f.stats.pollExhausted.Load(),
		CleanupErrors: f.stats.cleanupErrors.Load()}
}

func (f *Forge) logf(format string, args ...any) { forge.Logf(f.c.Log, format, args...) }

// New fills defaults.
func New(c Config) *Forge {
	if c.BaseURL == "" {
		c.BaseURL = defaultAPI
	}
	if c.RetryPause == 0 {
		c.RetryPause = retryPause
	}
	if c.MergeabilityWait == 0 {
		c.MergeabilityWait = mergeabilityWait
	}
	c.Labels = c.Labels.WithDefaults()
	cl := restclient.Client{BaseURL: strings.TrimRight(c.BaseURL, "/") + "/projects/" + url.PathEscape(c.Repo),
		DryRun: c.DryRun, HTTP: c.HTTP}
	if c.Token != "" {
		cl.HeaderName, cl.HeaderVal = "PRIVATE-TOKEN", c.Token
	}
	rate := forge.NewRateTracker("RateLimit-Remaining", "RateLimit-Reset")
	f := &Forge{c: c, rate: rate, rebased: map[string]rebasedBatch{}, unclosed: map[int]landedMember{}}
	cl.OnResponse = func(resp *http.Response) {
		rate.Note(resp)
		f.noteThrottle(resp)
	}
	f.api = cl
	return f
}

// RateBudget implements forge.RateReporter: the budget GitLab advertised in its
// RateLimit-Remaining and RateLimit-Reset headers on the latest response.
func (f *Forge) RateBudget() (forge.RateBudget, bool) { return f.rate.Budget() }

var (
	_ forge.RateReporter  = (*Forge)(nil)
	_ forge.RetryReporter = (*Forge)(nil)
)

func (f *Forge) Kind() string { return "gitlab" }

func (f *Forge) get(ctx context.Context, path string, out any) error {
	return f.send(ctx, http.MethodGet, path, nil, out)
}

func (f *Forge) send(ctx context.Context, method, path string, in, out any) error {
	_, err := f.request(ctx, method, path, in, out)
	return err
}

func (f *Forge) request(ctx context.Context, method, path string, in, out any) (int, error) {
	if err := f.waitThrottle(ctx); err != nil {
		return 0, err
	}
	return f.api.Do(ctx, method, path, in, out)
}

// noteThrottle records when the Retry-After carried by a 429 expires, so the
// next request waits out the host's backoff demand instead of failing the
// tick and being retried at the poll interval against the same refusal.
func (f *Forge) noteThrottle(resp *http.Response) {
	if resp.StatusCode != http.StatusTooManyRequests {
		return
	}
	ra, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || ra <= 0 {
		return
	}
	until := time.Now().Add(time.Duration(ra) * time.Second)
	if max := time.Now().Add(throttleWaitMax); until.After(max) {
		until = max
	}
	f.throttleMu.Lock()
	defer f.throttleMu.Unlock()
	if until.After(f.throttleUntil) {
		f.throttleUntil = until
	}
}

// waitThrottle waits out the Retry-After of the latest 429 before the next
// request, announcing the wait with one log line the way the GitHub adapter
// announces a rate-budget wait.
func (f *Forge) waitThrottle(ctx context.Context) error {
	f.throttleMu.Lock()
	d := time.Until(f.throttleUntil)
	f.throttleMu.Unlock()
	if d <= 0 {
		return nil
	}
	f.logf("gitlab: host answered 429, waiting %s before the next request (measured from Retry-After)", d.Round(time.Second))
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func branchURL(name string) string { return "/repository/branches/" + url.PathEscape(name) }

func (f *Forge) BaseTip(ctx context.Context, base string) (string, error) {
	var b struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := f.get(ctx, branchURL(base), &b); err != nil {
		return "", err
	}
	return b.Commit.ID, nil
}

func mrQuery(base string, page int) string {
	q := url.Values{"state": {"opened"}, "target_branch": {base}}
	q.Set("per_page", fmt.Sprint(pageSize))
	q.Set("page", fmt.Sprint(page))
	return q.Encode()
}

func (f *Forge) ListQueued(ctx context.Context, base string) ([]forge.PR, error) {
	var out []forge.PR
	for page := 1; page <= maxPages; page++ {
		var mrs []struct {
			IID    int      `json:"iid"`
			Title  string   `json:"title"`
			Draft  bool     `json:"draft"`
			SHA    string   `json:"sha"`
			Labels []string `json:"labels"`
		}
		if err := f.get(ctx, "/merge_requests?"+mrQuery(base, page), &mrs); err != nil {
			return nil, err
		}
		for _, m := range mrs {
			if strings.HasPrefix(m.Title, scratchTitle) {
				continue
			}
			if v := f.c.Labels.Evaluate(m.Labels, m.Draft); v.Admitted && !f.retryClose(ctx, base, v.PR(m.IID, m.SHA)) {
				out = append(out, v.PR(m.IID, m.SHA))
			}
		}
		if len(mrs) < pageSize {
			break
		}
	}
	return out, nil
}

func (f *Forge) createBranch(ctx context.Context, name, ref string) error {
	return f.send(ctx, http.MethodPost, "/repository/branches", map[string]string{"branch": name, "ref": ref}, nil)
}

// contains reports whether sha is already an ancestor of branch.
func (f *Forge) contains(ctx context.Context, branch, sha string) (bool, error) {
	tip, err := f.BaseTip(ctx, branch)
	if err != nil {
		return false, err
	}
	return f.isAncestor(ctx, sha, tip)
}

func (f *Forge) isAncestor(ctx context.Context, anc, desc string) (bool, error) {
	var mb struct {
		ID string `json:"id"`
	}
	q := url.Values{"refs[]": {anc, desc}}
	if err := f.get(ctx, "/repository/merge_base?"+q.Encode(), &mb); err != nil {
		return false, err
	}
	return mb.ID == anc, nil
}

// errUnsettled means GitLab never gave a usable mergeability verdict within
// the bound. It is not a conflict: the member stays queued.
var errUnsettled = errors.New("GitLab did not finish checking mergeability")

func unsettled(iid int, reason string, cause error) error {
	if cause != nil {
		return fmt.Errorf("gitlab: %w of !%d: %s: %w", errUnsettled, iid, reason, cause)
	}
	return fmt.Errorf("gitlab: %w of !%d: %s", errUnsettled, iid, reason)
}

// mergeScratch lands commit sha into target through a scratch branch and merge
// request. head is the commit GitLab merged: sha itself, or its replacement when
// the request was rebased, or empty when target already contained sha.
// conflict is true when GitLab reports a conflict and a forced recheck confirms
// it; a check that does not finish in time is errUnsettled. With rebase set, a
// request that is not a fast-forward is rebased onto target first, which GitLab
// requires under the "Fast-forward merge" method to add a second member to a
// batch; landing on the base never rebases, so an untested commit cannot land.
func (f *Forge) mergeScratch(ctx context.Context, target, sha, title string, rebase bool) (head string, conflict bool, err error) {
	if in, err := f.contains(ctx, target, sha); err != nil || in {
		return "", false, err
	}
	scratch := scratchPrefix + sha[:min(len(sha), shaDisplayLen)]
	if err := f.createBranch(ctx, scratch, sha); err != nil && restclient.Status(err) != http.StatusBadRequest {
		return "", false, err
	}
	defer func() { _ = f.DeleteRef(ctx, scratch) }()
	var mr struct {
		IID int `json:"iid"`
	}
	if err := f.send(ctx, http.MethodPost, "/merge_requests",
		map[string]any{"source_branch": scratch, "target_branch": target, "title": scratchTitle + title}, &mr); err != nil {
		return "", false, err
	}
	deadline := time.Now().Add(f.c.MergeabilityWait)
	path := fmt.Sprintf("/merge_requests/%d/merge", mr.IID)
	conflicts := 0 // consecutive reads of a conflict, one per recheck after the first
	for attempt := 0; ; attempt++ {
		state, conflictPath, err := f.prepareMerge(ctx, mr.IID, rebase, deadline)
		if err != nil {
			return "", false, err
		}
		spent := attempt >= mergeRetries || !time.Now().Before(deadline)
		var reason string
		var refusal error
		switch {
		case conflictPath == pathStatus && state.Status == statusConflict:
			if conflicts++; conflicts > conflictRechecks {
				possible, err := f.conflictPossible(ctx, target, state.SHA)
				if err != nil {
					return "", false, err
				}
				if possible {
					f.logConflict(mr.IID, target, title, conflictPath, state.httpStatus, state)
					return "", true, nil
				}
			}
			reason = fmt.Sprintf("path=%s HTTP %d detailed_merge_status=%q", conflictPath, state.httpStatus, state.Status)
		case conflictPath != "":
			f.logConflict(mr.IID, target, title, conflictPath, state.httpStatus, state)
			return "", true, nil
		default:
			conflicts = 0
			refusal = f.send(ctx, http.MethodPut, path, map[string]any{"merge_commit_message": title, "sha": state.SHA}, nil)
			st := restclient.Status(refusal)
			if !mergeRefused(st) {
				return state.SHA, false, refusal
			}
			reason = fmt.Sprintf("path=mergeScratch/merge_put HTTP %d detailed_merge_status=%q merge_error=%q", st, state.Status, state.MergeError)
			if !spent {
				f.stats.mergeRetries.Add(1)
			}
		}
		if spent {
			f.logf("gitlab: gave up on scratch !%d (%q) into %q after %d attempts: %s", mr.IID, title, target, attempt+1, reason)
			return "", false, unsettled(mr.IID, reason, refusal)
		}
		f.logf("gitlab: merge of !%d into %s refused, rechecking (%d/%d): %s", mr.IID, target, attempt+1, mergeRetries, reason)
		if err := f.recheck(ctx, mr.IID); err != nil {
			return "", false, err
		}
	}
}

// recheck waits RetryPause and then asks GitLab to check the merge request
// again. A merge request GitLab once marked unmergeable stays so until a push
// or a recheck, so polling or repeating the merge alone cannot clear a wrong
// verdict. Reading merge_ref is the REST call that forces a synchronous
// recheck; it answers 400 while the request is not mergeable, and the status
// read that follows decides, so a refused read is not an error.
func (f *Forge) recheck(ctx context.Context, iid int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(f.c.RetryPause):
	}
	err := f.get(ctx, fmt.Sprintf("/merge_requests/%d/merge_ref", iid), nil)
	if st := restclient.Status(err); st == http.StatusBadRequest || st == http.StatusNotFound {
		return nil
	}
	return err
}

// conflictPossible reports whether merging head into target can conflict at
// all: when target's tip is an ancestor of head the merge is a fast-forward,
// so a conflict GitLab reports is about its own state, not the content.
func (f *Forge) conflictPossible(ctx context.Context, target, head string) (bool, error) {
	tip, err := f.BaseTip(ctx, target)
	if err != nil {
		return false, err
	}
	ff, err := f.isAncestor(ctx, tip, head)
	return !ff, err
}

// mergeRefused reports whether a merge request answered with HTTP status st was
// refused by GitLab. "Branch cannot be merged" is a 422 on current GitLab and
// was a 406 on older versions; both also occur while GitLab is still rechecking
// a merge request it just reported as mergeable, so a refusal is retried first.
func mergeRefused(st int) bool {
	switch st {
	case http.StatusMethodNotAllowed, http.StatusNotAcceptable, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

type mrState struct {
	httpStatus    int
	SHA           string `json:"sha"`
	Status        string `json:"detailed_merge_status"`
	MergeError    string `json:"merge_error"`
	RebaseRunning bool   `json:"rebase_in_progress"`
}

// The HTTP status belongs to the deciding request. A refused merge PUT uses
// the last polled MR state, since its error response need not contain an MR.
func (f *Forge) logConflict(iid int, target, title, path string, status int, mr mrState) {
	f.logf("gitlab: conflict for scratch !%d (%q) into %q: path=%s HTTP %d detailed_merge_status=%q merge_error=%q",
		iid, title, target, path, status, mr.Status, mr.MergeError)
}

// pollMR reads the merge request until done reports true or the poll budget
// is spent, by attempts or by deadline, and returns the last state. A spent
// budget is counted, logged and returned as errUnsettled.
func (f *Forge) pollMR(ctx context.Context, iid int, deadline time.Time, done func(mrState) bool) (mrState, error) {
	for attempt := 0; ; attempt++ {
		var mr mrState
		status, err := f.request(ctx, http.MethodGet, fmt.Sprintf("/merge_requests/%d?include_rebase_in_progress=true", iid), nil, &mr)
		if err != nil {
			return mr, err
		}
		mr.httpStatus = status
		if done(mr) {
			return mr, nil
		}
		if attempt >= mergeabilityPolls || !time.Now().Before(deadline) {
			f.stats.pollExhausted.Add(1)
			f.logf("gitlab: merge request !%d mergeability still %q after %d polls (measured), giving up", iid, mr.Status, attempt+1)
			return mr, unsettled(iid, fmt.Sprintf("detailed_merge_status=%q after %d polls", mr.Status, attempt+1), nil)
		}
		select {
		case <-ctx.Done():
			return mr, ctx.Err()
		case <-time.After(f.c.RetryPause):
		}
	}
}

func mergeabilityKnown(mr mrState) bool {
	return mr.Status != statusChecking && mr.Status != statusUnchecked && mr.Status != statusPreparing
}

// pathStatus is the decision path of a conflict read from detailed_merge_status.
const pathStatus = "prepareMerge/status"

// prepareMerge waits for GitLab's asynchronous mergeability check, rebases when
// allowed and needed, and returns the last MR state and the decision path
// when that state indicates a conflict.
func (f *Forge) prepareMerge(ctx context.Context, iid int, rebase bool, deadline time.Time) (mrState, string, error) {
	mr, err := f.pollMR(ctx, iid, deadline, mergeabilityKnown)
	if err != nil {
		return mr, "", err
	}
	if mr.Status == statusNeedRebase && rebase {
		if err := f.send(ctx, http.MethodPut, fmt.Sprintf("/merge_requests/%d/rebase", iid), nil, nil); err != nil {
			return mr, "", err
		}
		settled := func(m mrState) bool {
			return !m.RebaseRunning && mergeabilityKnown(m) && (m.Status != statusNeedRebase || m.MergeError != "")
		}
		if mr, err = f.pollMR(ctx, iid, deadline, settled); err != nil {
			return mr, "", err
		}
		if mr.MergeError != "" {
			return mr, "prepareMerge/rebase_error", nil
		}
	}
	switch mr.Status {
	case statusMergeable:
		return mr, "", nil
	case statusConflict, statusNeedRebase:
		return mr, pathStatus, nil
	}
	return mr, "", fmt.Errorf("gitlab: merge request !%d cannot be merged: %s", iid, mr.Status)
}

func (f *Forge) CreateTempRef(ctx context.Context, name, parent string, members []forge.PR) (string, error) {
	if err := f.createBranch(ctx, name, parent); err != nil {
		return "", err
	}
	var rebased []forge.PR
	for _, m := range members {
		head, conflict, err := f.mergeScratch(ctx, name, m.HeadSHA, fmt.Sprintf("Merge !%d into queue batch", m.Number), true)
		switch {
		case conflict:
			forge.CleanupDelete(ctx, f, name, &f.stats.cleanupErrors, f.c.Log)
			return "", &forge.ConflictError{PR: m.Number}
		case err != nil:
			forge.CleanupDelete(ctx, f, name, &f.stats.cleanupErrors, f.c.Log)
			return "", err
		case head != "" && head != m.HeadSHA:
			rebased = append(rebased, m)
		}
	}
	tip, err := f.BaseTip(ctx, name)
	if err == nil && len(rebased) > 0 {
		f.rebasedMu.Lock()
		f.rebased[name] = rebasedBatch{tip: tip, members: rebased}
		f.rebasedMu.Unlock()
	}
	return tip, err
}

// closeRebased closes the merge requests of the members that landed on base
// under a rebased SHA in the batch at tip. The base has already moved, so a
// failure is logged and never fails the landing.
func (f *Forge) closeRebased(ctx context.Context, base, tip string) {
	var landed []forge.PR
	f.rebasedMu.Lock()
	for name, b := range f.rebased {
		if b.tip == tip {
			landed = append(landed, b.members...)
			delete(f.rebased, name)
		}
	}
	f.rebasedMu.Unlock()
	for _, m := range landed {
		f.closeOrKeep(ctx, base, m)
	}
}

// closeOrKeep closes a landed member's merge request, and remembers the member
// when that fails so ListQueued leaves it out and tries again.
func (f *Forge) closeOrKeep(ctx context.Context, base string, m forge.PR) {
	err := f.closeLanded(ctx, base, m)
	f.rebasedMu.Lock()
	if err == nil {
		delete(f.unclosed, m.Number)
	} else {
		f.unclosed[m.Number] = landedMember{base: base, sha: m.HeadSHA}
	}
	f.rebasedMu.Unlock()
	if err != nil {
		f.logf("gitlab: !%d landed on %s but its merge request could not be closed, retrying on the next queue listing: %v", m.Number, base, err)
	}
}

// retryClose reports whether m already landed on base and is only still listed
// because its merge request could not be closed, and tries to close it again.
func (f *Forge) retryClose(ctx context.Context, base string, m forge.PR) bool {
	f.rebasedMu.Lock()
	landed := f.unclosed[m.Number] == landedMember{base: base, sha: m.HeadSHA}
	f.rebasedMu.Unlock()
	if landed {
		f.closeOrKeep(ctx, base, m)
	}
	return landed
}

// closeLanded removes the queue label from m's merge request and closes it. It
// leaves the request alone unless it is open into base at the admitted head: a
// newer push has not landed, and an integration build's member number is a lane
// index that need not name a merge request at all.
func (f *Forge) closeLanded(ctx context.Context, base string, m forge.PR) error {
	path := fmt.Sprintf("/merge_requests/%d", m.Number)
	var mr struct {
		State  string `json:"state"`
		SHA    string `json:"sha"`
		Target string `json:"target_branch"`
	}
	err := f.get(ctx, path, &mr)
	if restclient.Status(err) == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if mr.State != stateOpened || mr.SHA != m.HeadSHA || mr.Target != base {
		return nil
	}
	return f.send(ctx, http.MethodPut, path, map[string]string{"remove_labels": f.c.Labels.Queue, "state_event": "close"}, nil)
}

// RefStatus rules a batch ref only after reading every page of the commit's
// pipeline listing. A read of the first page alone can miss the deciding
// pipeline past it (a page of cancelled runs hides a failed one), so the
// listing is paged to its end; filling every page up to maxPages is an error,
// not a truncated verdict, and the queue retries instead of ruling on a
// partial read.
func (f *Forge) RefStatus(ctx context.Context, _ string, sha string) (forge.Status, error) {
	var all []struct {
		ID     int    `json:"id"`
		Status string `json:"status"`
	}
	for page := 1; ; page++ {
		var ps []struct {
			ID     int    `json:"id"`
			Status string `json:"status"`
		}
		if err := f.get(ctx, "/pipelines?per_page="+fmt.Sprint(pageSize)+"&page="+fmt.Sprint(page)+"&sha="+url.QueryEscape(sha), &ps); err != nil {
			return forge.Status{}, err
		}
		all = append(all, ps...)
		if len(ps) < pageSize {
			break
		}
		if page >= maxPages {
			return forge.Status{}, fmt.Errorf("gitlab: pipeline listing of %s filled all %d pages", sha[:min(len(sha), shaDisplayLen)], maxPages)
		}
	}
	// The newest pipeline that was not cancelled decides: a cancelled run is
	// not a verdict (a newer push or a retry supersedes it).
	sort.Slice(all, func(i, j int) bool { return all[i].ID > all[j].ID })
	for _, p := range all {
		switch p.Status {
		case "success", "skipped":
			return forge.Status{State: forge.Success}, nil
		case "failed":
			return forge.Status{State: forge.Failure, Detail: fmt.Sprintf("pipeline %d failed", p.ID)}, nil
		case "canceled", "canceling":
		default:
			return forge.Status{State: forge.Pending}, nil
		}
	}
	return forge.Status{State: forge.Pending}, nil
}

// errNotMergeable is the refusal of a landing whose merge request GitLab
// reports as conflicting or in need of a rebase.
var errNotMergeable = errors.New("gitlab: the merge request conflicts or needs a rebase")

func (f *Forge) FastForward(ctx context.Context, base, sha string) error {
	tip, err := f.BaseTip(ctx, base)
	if err != nil {
		return err
	}
	ok, err := f.isAncestor(ctx, tip, sha)
	if err != nil {
		return err
	}
	if !ok {
		return forge.ErrBaseMoved
	}
	_, conflict, err := f.mergeScratch(ctx, base, sha, "Land queue batch", false)
	if conflict {
		err = errNotMergeable
	}
	switch {
	case err == nil:
		f.closeRebased(ctx, base, sha)
		return nil
	case errors.Is(err, errNotMergeable), errors.Is(err, errUnsettled):
		return forge.RefusedLanding(ctx, f, base, err, func(tip string) (bool, error) { return f.isAncestor(ctx, tip, sha) })
	}
	return err
}

func (f *Forge) DeleteRef(ctx context.Context, name string) error {
	f.rebasedMu.Lock()
	delete(f.rebased, name)
	f.rebasedMu.Unlock()
	err := f.send(ctx, http.MethodDelete, branchURL(name), nil, nil)
	if restclient.Status(err) == http.StatusNotFound {
		return nil
	}
	return err
}

// ListRefs returns branch names that start with prefix. The search is anchored
// with ^ server side and filtered again here, so a host that ignores the anchor
// still returns only matching names.
func (f *Forge) ListRefs(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	for page := 1; page <= maxPages; page++ {
		var bs []struct {
			Name string `json:"name"`
		}
		q := url.Values{"search": {"^" + prefix}, "per_page": {fmt.Sprint(pageSize)}, "page": {fmt.Sprint(page)}}
		if err := f.get(ctx, "/repository/branches?"+q.Encode(), &bs); err != nil {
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

func (f *Forge) Comment(ctx context.Context, iid int, body string) error {
	return f.send(ctx, http.MethodPost, fmt.Sprintf("/merge_requests/%d/notes", iid), map[string]string{"body": body}, nil)
}

func (f *Forge) Dequeue(ctx context.Context, iid int, reason string) error {
	labels := map[string]string{"add_labels": f.c.Labels.Failed, "remove_labels": f.c.Labels.Queue}
	if err := f.send(ctx, http.MethodPut, fmt.Sprintf("/merge_requests/%d", iid), labels, nil); err != nil {
		return err
	}
	return f.Comment(ctx, iid, "Removed from the merge queue: "+reason)
}

var (
	_ forge.Forge     = (*Forge)(nil)
	_ forge.RefLister = (*Forge)(nil)
)
