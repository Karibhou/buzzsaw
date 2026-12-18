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
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
	"github.com/hivecommons/buzzsaw/internal/mergeq/restclient"
)

const (
	pageSize      = 50
	maxPages      = 100
	mergeRetries  = 10
	retryPause    = 500 * time.Millisecond
	scratchPrefix = "buzzsaw/scratch/"
	failedColor   = "#e11d21"
	shaDisplayLen = 12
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
}

// Forge is the Forgejo/Gitea adapter.
type Forge struct {
	c   Config
	api restclient.Client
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
	return &Forge{c: c, api: cl}
}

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
		SHA string `json:"sha"`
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

func (f *Forge) ListQueued(ctx context.Context, base string) ([]forge.PR, error) {
	var out []forge.PR
	for page := 1; page <= maxPages; page++ {
		var prs []pullJSON
		q := url.Values{"state": {"open"}, "limit": {fmt.Sprint(pageSize)}, "page": {fmt.Sprint(page)}}
		if _, err := f.do(ctx, http.MethodGet, "/pulls?"+q.Encode(), nil, &prs); err != nil {
			return nil, err
		}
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
		if len(prs) < pageSize {
			break
		}
	}
	return out, nil
}

const scratchTitle = "buzzsaw: "

func (f *Forge) createBranch(ctx context.Context, name, from string) error {
	_, err := f.do(ctx, http.MethodPost, "/branches", map[string]string{"new_branch_name": name, "old_ref_name": from}, nil)
	return err
}

// mergeScratch lands commit sha into target through a scratch branch and PR.
// It returns the host status of the merge call: 0 on success.
func (f *Forge) mergeScratch(ctx context.Context, target, sha, style, title string) (int, error) {
	scratch := scratchPrefix + sha[:min(len(sha), shaDisplayLen)] + "-" + style
	if err := f.createBranch(ctx, scratch, sha); err != nil && restclient.Status(err) != http.StatusConflict {
		return 0, err
	}
	defer func() { _ = f.DeleteRef(ctx, scratch) }()
	var pr struct {
		Number int `json:"number"`
	}
	_, err := f.do(ctx, http.MethodPost, "/pulls", map[string]string{"head": scratch, "base": target, "title": scratchTitle + title}, &pr)
	switch restclient.Status(err) {
	case 0:
	case http.StatusUnprocessableEntity, http.StatusConflict:
		return http.StatusNoContent, nil // nothing to merge: already contained
	default:
		return 0, err
	}
	for attempt := 0; ; attempt++ {
		_, err = f.do(ctx, http.MethodPost, fmt.Sprintf("/pulls/%d/merge", pr.Number), map[string]any{"Do": style, "MergeTitleField": title}, nil)
		st := restclient.Status(err)
		if err == nil || (st != http.StatusMethodNotAllowed && st != http.StatusNotFound) || attempt >= mergeRetries {
			return st, err
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(f.c.RetryPause):
		}
	}
}

func (f *Forge) CreateTempRef(ctx context.Context, name, parent string, members []forge.PR) (string, error) {
	if err := f.createBranch(ctx, name, parent); err != nil {
		return "", err
	}
	for _, m := range members {
		st, err := f.mergeScratch(ctx, name, m.HeadSHA, "merge", fmt.Sprintf("Merge #%d into queue batch", m.Number))
		switch {
		case st == http.StatusMethodNotAllowed || st == http.StatusConflict:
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
	var cs struct {
		Statuses []struct {
			Context string `json:"context"`
			Status  string `json:"status"`
			State   string `json:"state"`
		} `json:"statuses"`
	}
	if err := f.get(ctx, "/commits/"+sha+"/status", &cs); err != nil {
		return forge.Status{}, err
	}
	seen := map[string]bool{}
	pending := false
	for _, s := range cs.Statuses {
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
	if st == http.StatusMethodNotAllowed || st == http.StatusConflict || divergedFastForward(err) {
		return forge.ErrBaseMoved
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

// merged reports whether sha is already contained in base. The host does not
// mark a member pull request merged when the queue lands a batch containing
// its head, so ListQueued asks.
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
