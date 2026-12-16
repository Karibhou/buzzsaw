// Package ghactions implements ci.Adapter on the GitHub Actions REST API.
package ghactions

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

const (
	perPage        = 100
	defaultPages   = 50
	maxJobPages    = 10
	fetchWorkers   = 12
	runsListEvent  = "pull_request"
	timeLayoutDate = time.RFC3339
)

// Adapter reads Actions history for one repository.
type Adapter struct {
	repo  string
	api   API
	cache Cache
}

// New binds an adapter to repo ("owner/name"). A nil cache disables caching.
func New(repo string, api API, cache Cache) *Adapter {
	if cache == nil {
		cache = NopCache{}
	}
	return &Adapter{repo: repo, api: api, cache: cache}
}

// Name implements ci.Adapter.
func (a *Adapter) Name() string { return "github-actions" }

// Repo implements ci.Adapter.
func (a *Adapter) Repo() string { return a.repo }

type apiRun struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Conclusion string    `json:"conclusion"`
	HeadSHA    string    `json:"head_sha"`
	RunAttempt int       `json:"run_attempt"`
	CreatedAt  time.Time `json:"created_at"`
	HeadBranch string    `json:"head_branch"`
	HeadRepo   struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
	PullRequests []struct {
		Number int `json:"number"`
		Base   struct {
			Ref string `json:"ref"`
		} `json:"base"`
	} `json:"pull_requests"`
}

type apiJob struct {
	Name        string    `json:"name"`
	Conclusion  string    `json:"conclusion"`
	CreatedAt   time.Time `json:"created_at"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
}

// ListRuns implements ci.Adapter.
func (a *Adapter) ListRuns(ctx context.Context, q ci.Query) ([]ci.Run, error) {
	pages := q.MaxPages
	if pages <= 0 {
		pages = defaultPages
	}
	rng := ""
	if !q.Since.IsZero() || !q.Until.IsZero() {
		since, until := "*", "*"
		if !q.Since.IsZero() {
			since = q.Since.UTC().Format(timeLayoutDate)
		}
		if !q.Until.IsZero() {
			until = q.Until.UTC().Format(timeLayoutDate)
		}
		rng = "&created=" + url.QueryEscape(since+".."+until)
	}
	var runs []apiRun
	for page := 1; page <= pages; page++ {
		var d struct {
			WorkflowRuns []apiRun `json:"workflow_runs"`
		}
		path := fmt.Sprintf("repos/%s/actions/runs?event=%s&status=completed&per_page=%d&page=%d%s", a.repo, runsListEvent, perPage, page, rng)
		if err := a.api.Get(ctx, path, &d); err != nil {
			return nil, err
		}
		runs = append(runs, d.WorkflowRuns...)
		if len(d.WorkflowRuns) < perPage {
			break
		}
	}

	out := make([]ci.Run, len(runs))
	errs := make([]error, len(runs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, fetchWorkers)
	for i := range runs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			jobs, err := a.jobs(ctx, runs[i].ID)
			if err != nil {
				errs[i] = err
				return
			}
			out[i] = toRun(runs[i], jobs)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}

	if err := a.attributePRs(ctx, out, runs, q); err != nil {
		return nil, err
	}
	if q.Branch == "" {
		return out, nil
	}
	var filtered []ci.Run
	for _, r := range out {
		for _, pr := range r.PRs {
			if pr.BaseRef == q.Branch {
				filtered = append(filtered, r)
				break
			}
		}
	}
	return filtered, nil
}

func toRun(r apiRun, jobs []apiJob) ci.Run {
	run := ci.Run{ID: r.ID, Workflow: r.Name, Conclusion: r.Conclusion, HeadSHA: r.HeadSHA, Attempt: max(r.RunAttempt, 1), CreatedAt: r.CreatedAt}
	for _, p := range r.PullRequests {
		run.PRs = append(run.PRs, ci.PRRef{Number: p.Number, BaseRef: p.Base.Ref})
	}
	for _, j := range jobs {
		run.Jobs = append(run.Jobs, ci.Job{Name: j.Name, Conclusion: j.Conclusion, CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, CompletedAt: j.CompletedAt})
	}
	return run
}

// jobs fetches the jobs of a completed run, which are immutable and cached.
func (a *Adapter) jobs(ctx context.Context, runID int64) ([]apiJob, error) {
	key := fmt.Sprintf("jobs/%s/%d", a.repo, runID)
	var jobs []apiJob
	if a.cache.Load(key, &jobs) {
		return jobs, nil
	}
	for page := 1; page <= maxJobPages; page++ {
		var d struct {
			Jobs []apiJob `json:"jobs"`
		}
		if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/actions/runs/%d/jobs?per_page=%d&page=%d", a.repo, runID, perPage, page), &d); err != nil {
			return nil, err
		}
		jobs = append(jobs, d.Jobs...)
		if len(d.Jobs) < perPage {
			break
		}
	}
	a.cache.Save(key, jobs)
	return jobs, nil
}

// PullRequest implements ci.Adapter. Closed PRs are final and cached.
func (a *Adapter) PullRequest(ctx context.Context, number int) (ci.PullRequest, error) {
	key := fmt.Sprintf("pr/%s/%d", a.repo, number)
	var pr ci.PullRequest
	if a.cache.Load(key, &pr) {
		return pr, nil
	}
	var d struct {
		State    string     `json:"state"`
		MergedAt *time.Time `json:"merged_at"`
	}
	if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/pulls/%d", a.repo, number), &d); err != nil {
		return pr, err
	}
	pr = ci.PullRequest{Number: number, Merged: d.MergedAt != nil}
	if d.State == "closed" {
		a.cache.Save(key, pr)
	}
	return pr, nil
}

// PullRequestFiles implements ci.Adapter.
func (a *Adapter) PullRequestFiles(ctx context.Context, number int) ([]string, error) {
	key := fmt.Sprintf("files/%s/%d", a.repo, number)
	var files []string
	if a.cache.Load(key, &files) {
		return files, nil
	}
	const maxFilePages = 30
	for page := 1; page <= maxFilePages; page++ {
		var d []struct {
			Filename string `json:"filename"`
		}
		if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/pulls/%d/files?per_page=%d&page=%d", a.repo, number, perPage, page), &d); err != nil {
			return nil, err
		}
		for _, f := range d {
			files = append(files, f.Filename)
		}
		if len(d) < perPage {
			break
		}
	}
	a.cache.Save(key, files)
	return files, nil
}

const maxPRPages = 50

type prEntry struct {
	number    int
	base      string
	created   time.Time
	closed    time.Time // zero while open
	mergedAt  *time.Time
	updatedAt time.Time
}

// attributePRs fills Run.PRs for runs whose payload has no pull_requests, which
// GitHub leaves empty for fork PRs and many others. It lists PRs once and
// matches by head repository and branch within the PR's lifetime.
func (a *Adapter) attributePRs(ctx context.Context, out []ci.Run, raw []apiRun, q ci.Query) error {
	need := false
	for _, r := range out {
		if len(r.PRs) == 0 {
			need = true
			break
		}
	}
	if !need {
		return nil
	}
	idx := map[string][]prEntry{}
	for page := 1; page <= maxPRPages; page++ {
		var d []struct {
			Number    int        `json:"number"`
			State     string     `json:"state"`
			CreatedAt time.Time  `json:"created_at"`
			UpdatedAt time.Time  `json:"updated_at"`
			ClosedAt  *time.Time `json:"closed_at"`
			MergedAt  *time.Time `json:"merged_at"`
			Base      struct {
				Ref string `json:"ref"`
			} `json:"base"`
			Head struct {
				Ref  string `json:"ref"`
				Repo *struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"head"`
		}
		path := fmt.Sprintf("repos/%s/pulls?state=all&sort=updated&direction=desc&per_page=%d&page=%d", a.repo, perPage, page)
		if err := a.api.Get(ctx, path, &d); err != nil {
			return err
		}
		stop := false
		for _, p := range d {
			if !q.Since.IsZero() && p.UpdatedAt.Before(q.Since) {
				stop = true
				continue
			}
			if p.State == "closed" {
				a.cache.Save(fmt.Sprintf("pr/%s/%d", a.repo, p.Number), ci.PullRequest{Number: p.Number, Merged: p.MergedAt != nil})
			}
			if p.Head.Repo == nil {
				continue
			}
			e := prEntry{number: p.Number, base: p.Base.Ref, created: p.CreatedAt, mergedAt: p.MergedAt, updatedAt: p.UpdatedAt}
			if p.ClosedAt != nil {
				e.closed = *p.ClosedAt
			}
			key := p.Head.Repo.FullName + ":" + p.Head.Ref
			idx[key] = append(idx[key], e)
		}
		if stop || len(d) < perPage {
			break
		}
	}
	for i := range out {
		if len(out[i].PRs) > 0 {
			continue
		}
		for _, e := range idx[raw[i].HeadRepo.FullName+":"+raw[i].HeadBranch] {
			if out[i].CreatedAt.Before(e.created) || (!e.closed.IsZero() && out[i].CreatedAt.After(e.closed)) {
				continue
			}
			out[i].PRs = append(out[i].PRs, ci.PRRef{Number: e.number, BaseRef: e.base})
		}
	}
	return nil
}
