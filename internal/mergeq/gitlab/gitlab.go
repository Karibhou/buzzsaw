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
// CI status is the pipeline status of the commit.
package gitlab

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
	"github.com/hivecommons/buzzsaw/internal/mergeq/restclient"
)

const (
	pageSize      = 100
	maxPages      = 50
	mergeRetries  = 3
	retryPause    = 500 * time.Millisecond
	scratchPrefix = "buzzsaw/scratch/"
	scratchTitle  = "buzzsaw: "
	shaDisplayLen = 12
	defaultAPI    = "https://gitlab.com/api/v4"
	// mergeabilityPolls bounds the wait for GitLab's asynchronous check.
	mergeabilityPolls = 60
	statusMergeable   = "mergeable"
	statusConflict    = "conflict"
	statusNeedRebase  = "need_rebase"
	statusChecking    = "checking"
	statusUnchecked   = "unchecked"
	statusPreparing   = "preparing"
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
}

// Forge is the GitLab adapter.
type Forge struct {
	c   Config
	api restclient.Client
}

// New fills defaults.
func New(c Config) *Forge {
	if c.BaseURL == "" {
		c.BaseURL = defaultAPI
	}
	if c.RetryPause == 0 {
		c.RetryPause = retryPause
	}
	c.Labels = c.Labels.WithDefaults()
	cl := restclient.Client{BaseURL: strings.TrimRight(c.BaseURL, "/") + "/projects/" + url.PathEscape(c.Repo),
		DryRun: c.DryRun, HTTP: c.HTTP}
	if c.Token != "" {
		cl.HeaderName, cl.HeaderVal = "PRIVATE-TOKEN", c.Token
	}
	return &Forge{c: c, api: cl}
}

func (f *Forge) Kind() string { return "gitlab" }

func (f *Forge) get(ctx context.Context, path string, out any) error {
	return f.send(ctx, http.MethodGet, path, nil, out)
}

func (f *Forge) send(ctx context.Context, method, path string, in, out any) error {
	_, err := f.api.Do(ctx, method, path, in, out)
	return err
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
			if v := f.c.Labels.Evaluate(m.Labels, m.Draft); v.Admitted {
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

// mergeScratch lands commit sha into target through a scratch branch and merge
// request. conflict is true when GitLab refuses the merge. With rebase set, a
// request that is not a fast-forward is rebased onto target first, which GitLab
// requires under the "Fast-forward merge" method to add a second member to a
// batch; landing on the base never rebases, so an untested commit cannot land.
func (f *Forge) mergeScratch(ctx context.Context, target, sha, title string, rebase bool) (conflict bool, err error) {
	if in, err := f.contains(ctx, target, sha); err != nil || in {
		return false, err
	}
	scratch := scratchPrefix + sha[:min(len(sha), shaDisplayLen)]
	if err := f.createBranch(ctx, scratch, sha); err != nil && restclient.Status(err) != http.StatusBadRequest {
		return false, err
	}
	defer func() { _ = f.DeleteRef(ctx, scratch) }()
	var mr struct {
		IID int `json:"iid"`
	}
	if err := f.send(ctx, http.MethodPost, "/merge_requests",
		map[string]any{"source_branch": scratch, "target_branch": target, "title": scratchTitle + title}, &mr); err != nil {
		return false, err
	}
	head, conflict, err := f.prepareMerge(ctx, mr.IID, rebase)
	if err != nil || conflict {
		return conflict, err
	}
	path := fmt.Sprintf("/merge_requests/%d/merge", mr.IID)
	for attempt := 0; ; attempt++ {
		err = f.send(ctx, http.MethodPut, path, map[string]any{"merge_commit_message": title, "sha": head}, nil)
		st := restclient.Status(err)
		refused := st == http.StatusMethodNotAllowed || st == http.StatusNotAcceptable
		if !refused || attempt >= mergeRetries {
			return refused, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(f.c.RetryPause):
		}
	}
}

type mrState struct {
	SHA           string `json:"sha"`
	Status        string `json:"detailed_merge_status"`
	MergeError    string `json:"merge_error"`
	RebaseRunning bool   `json:"rebase_in_progress"`
}

// pollMR reads the merge request until done reports true or the poll budget
// is spent, and returns the last state.
func (f *Forge) pollMR(ctx context.Context, iid int, done func(mrState) bool) (mrState, error) {
	for attempt := 0; ; attempt++ {
		var mr mrState
		if err := f.get(ctx, fmt.Sprintf("/merge_requests/%d?include_rebase_in_progress=true", iid), &mr); err != nil {
			return mr, err
		}
		if done(mr) || attempt >= mergeabilityPolls {
			return mr, nil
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

// prepareMerge waits for GitLab's asynchronous mergeability check, rebases when
// allowed and needed, and returns the head sha to merge. conflict is true when
// the request cannot be merged because of the content or because the base moved.
func (f *Forge) prepareMerge(ctx context.Context, iid int, rebase bool) (head string, conflict bool, err error) {
	mr, err := f.pollMR(ctx, iid, mergeabilityKnown)
	if err != nil {
		return "", false, err
	}
	if mr.Status == statusNeedRebase && rebase {
		if err := f.send(ctx, http.MethodPut, fmt.Sprintf("/merge_requests/%d/rebase", iid), nil, nil); err != nil {
			return "", false, err
		}
		settled := func(m mrState) bool {
			return !m.RebaseRunning && mergeabilityKnown(m) && (m.Status != statusNeedRebase || m.MergeError != "")
		}
		if mr, err = f.pollMR(ctx, iid, settled); err != nil {
			return "", false, err
		}
		if mr.MergeError != "" {
			return "", true, nil
		}
	}
	switch mr.Status {
	case statusMergeable:
		return mr.SHA, false, nil
	case statusConflict, statusNeedRebase:
		return "", true, nil
	}
	return "", false, fmt.Errorf("gitlab: merge request !%d cannot be merged: %s", iid, mr.Status)
}

func (f *Forge) CreateTempRef(ctx context.Context, name, parent string, members []forge.PR) (string, error) {
	if err := f.createBranch(ctx, name, parent); err != nil {
		return "", err
	}
	for _, m := range members {
		conflict, err := f.mergeScratch(ctx, name, m.HeadSHA, fmt.Sprintf("Merge !%d into queue batch", m.Number), true)
		switch {
		case conflict:
			_ = f.DeleteRef(ctx, name)
			return "", &forge.ConflictError{PR: m.Number}
		case err != nil:
			_ = f.DeleteRef(ctx, name)
			return "", err
		}
	}
	return f.BaseTip(ctx, name)
}

func (f *Forge) RefStatus(ctx context.Context, _ string, sha string) (forge.Status, error) {
	var ps []struct {
		ID     int    `json:"id"`
		Status string `json:"status"`
	}
	if err := f.get(ctx, "/pipelines?per_page="+fmt.Sprint(pageSize)+"&sha="+url.QueryEscape(sha), &ps); err != nil {
		return forge.Status{}, err
	}
	// The newest pipeline that was not cancelled decides: a cancelled run is
	// not a verdict (a newer push or a retry supersedes it).
	sort.Slice(ps, func(i, j int) bool { return ps[i].ID > ps[j].ID })
	for _, p := range ps {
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
	conflict, err := f.mergeScratch(ctx, base, sha, "Land queue batch", false)
	if conflict {
		return forge.ErrBaseMoved
	}
	return err
}

func (f *Forge) DeleteRef(ctx context.Context, name string) error {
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
