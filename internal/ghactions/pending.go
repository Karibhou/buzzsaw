package ghactions

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

const (
	// pendingMaxPages caps the run list pages read per status (100 runs each).
	pendingMaxPages = 5
	// DefaultPendingBudget is how many pending runs get a job read per refresh.
	DefaultPendingBudget = 60
)

var pendingStatuses = []string{ci.StatusQueued, ci.StatusInProgress}

// PendingRuns implements ci.PendingSource. It lists queued and in progress
// runs (any event), then reads jobs for the oldest budget runs, because the
// oldest are the ones that have waited longest. Pending jobs change, so they
// are never cached.
func (a *Adapter) PendingRuns(ctx context.Context, budget int) ([]ci.Run, ci.PendingInfo, error) {
	var info ci.PendingInfo
	var raw []apiRun
	for _, status := range pendingStatuses {
		total := 0
		fetched := 0
		for page := 1; page <= pendingMaxPages; page++ {
			var d struct {
				TotalCount   int      `json:"total_count"`
				WorkflowRuns []apiRun `json:"workflow_runs"`
			}
			path := fmt.Sprintf("repos/%s/actions/runs?status=%s&per_page=%d&page=%d", a.repo, status, perPage, page)
			if err := a.api.Get(ctx, path, &d); err != nil {
				return nil, info, err
			}
			total = d.TotalCount
			fetched += len(d.WorkflowRuns)
			raw = append(raw, d.WorkflowRuns...)
			if len(d.WorkflowRuns) < perPage {
				break
			}
		}
		if status == ci.StatusQueued {
			info.QueuedRuns = total
		} else {
			info.InProgressRuns = total
		}
		if total > fetched {
			info.Truncated = true
		}
	}
	raw = dedupeRuns(raw)
	slices.SortStableFunc(raw, func(a, b apiRun) int { return a.CreatedAt.Compare(b.CreatedAt) })
	if len(raw) > budget {
		raw = raw[:max(budget, 0)]
		info.Truncated = true
	}
	out := make([]ci.Run, len(raw))
	errs := make([]error, len(raw))
	var wg sync.WaitGroup
	sem := make(chan struct{}, fetchWorkers)
	for i := range raw {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			var jobs []apiJob
			for page := 1; page <= maxJobPages; page++ {
				var d struct {
					Jobs []apiJob `json:"jobs"`
				}
				if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/actions/runs/%d/jobs?per_page=%d&page=%d", a.repo, raw[i].ID, perPage, page), &d); err != nil {
					errs[i] = err
					return
				}
				jobs = append(jobs, d.Jobs...)
				if len(d.Jobs) < perPage {
					break
				}
			}
			out[i] = toRun(raw[i], jobs)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, info, err
		}
	}
	return out, info, nil
}
