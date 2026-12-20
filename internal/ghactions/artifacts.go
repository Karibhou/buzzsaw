package ghactions

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

const (
	// ArtifactRunLookupsEnv caps how many run-metadata reads one ListArtifacts
	// makes to name the workflow of artifacts whose run was not in the PR run list.
	ArtifactRunLookupsEnv     = "BUZZSAW_ARTIFACT_RUN_LOOKUPS"
	defaultArtifactRunLookups = 50
)

type apiArtifact struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	SizeInBytes int64     `json:"size_in_bytes"`
	Expired     bool      `json:"expired"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	WorkflowRun struct {
		ID int64 `json:"id"`
	} `json:"workflow_run"`
}

func artifactRunLookups() int {
	n, err := strconv.Atoi(os.Getenv(ArtifactRunLookupsEnv))
	if err != nil || n < 0 {
		return defaultArtifactRunLookups
	}
	return n
}

// ListArtifacts implements ci.ArtifactSource with GET /actions/artifacts.
// GitHub lists artifacts newest first, so paging stops at the first page that
// falls entirely before the window. When the page cap is reached while pages
// are still full and inside the window, the result is marked Truncated.
func (a *Adapter) ListArtifacts(ctx context.Context, q ci.Query) (ci.ArtifactList, error) {
	pages := q.MaxPages
	if pages <= 0 {
		pages = defaultPages
	}
	var out ci.ArtifactList
	var d struct {
		Artifacts []apiArtifact `json:"artifacts"`
	}
	for page := 1; page <= pages; page++ {
		d.Artifacts = nil
		if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/actions/artifacts?per_page=%d&page=%d", a.repo, perPage, page), &d); err != nil {
			return ci.ArtifactList{}, err
		}
		// allOlder: every artifact on this page predates the window, so later pages do too.
		allOlder := len(d.Artifacts) > 0 && !q.Since.IsZero()
		anyOlder := false
		for _, x := range d.Artifacts {
			if x.CreatedAt.Before(q.Since) {
				anyOlder = true
				continue
			}
			allOlder = false
			if !q.Until.IsZero() && x.CreatedAt.After(q.Until) {
				continue
			}
			out.Artifacts = append(out.Artifacts, ci.Artifact{Name: x.Name, RunID: x.WorkflowRun.ID, SizeBytes: x.SizeInBytes, CreatedAt: x.CreatedAt, ExpiresAt: x.ExpiresAt, Expired: x.Expired})
		}
		if len(d.Artifacts) < perPage || allOlder {
			break
		}
		// A full last page that never reaches past the window start means more
		// in-window artifacts exist beyond the page limit.
		out.Truncated = page == pages && !anyOlder
	}
	if err := a.nameWorkflows(ctx, out.Artifacts); err != nil {
		return ci.ArtifactList{}, err
	}
	return out, nil
}

// nameWorkflows fills Artifact.Workflow from runs seen by ListRuns, then from
// cached or fetched run metadata, up to the lookup budget. Naming is best
// effort: runs past the budget and runs whose metadata cannot be read (deleted
// run, transient API error) keep an empty workflow name. Only context
// cancellation is returned as an error.
func (a *Adapter) nameWorkflows(ctx context.Context, arts []ci.Artifact) error {
	budget := artifactRunLookups()
	missed := map[int64]bool{}
	for i := range arts {
		id := arts[i].RunID
		if id == 0 || missed[id] {
			continue
		}
		if v, ok := a.runNames.Load(id); ok {
			arts[i].Workflow, _ = v.(string)
			continue
		}
		key := fmt.Sprintf("run/%s/%d", a.repo, id)
		var name string
		if !a.cache.Load(key, &name) {
			if budget <= 0 {
				continue
			}
			budget--
			var d struct {
				Name string `json:"name"`
			}
			if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/actions/runs/%d", a.repo, id), &d); err != nil {
				if ctx.Err() != nil {
					return fmt.Errorf("run %d for artifact %q: %w", id, arts[i].Name, err)
				}
				// Remember the miss for this listing only; neither the adapter
				// nor the on-disk cache keeps it, so a later listing retries.
				missed[id] = true
				continue
			}
			name = d.Name
			a.cache.Save(key, name)
		}
		a.runNames.Store(id, name)
		arts[i].Workflow = name
	}
	return nil
}
