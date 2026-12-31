package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/panel"
	"github.com/hivecommons/buzzsaw/internal/repostats"
)

// cannedRepoStats is a Backend.RepoStats that records the repositories it
// was asked for and answers a fixed document: one entry per named repository,
// in the order asked for, or the two canned ones when none is named.
func cannedRepoStats(asked *[][]string) func([]string, time.Time) repostats.Doc {
	return func(repos []string, now time.Time) repostats.Doc {
		if asked != nil {
			*asked = append(*asked, repos)
		}
		if repos == nil {
			repos = []string{"o/one", "o/two"}
		}
		d := repostats.Doc{SchemaVersion: repostats.SchemaVersion, WindowHours: 168, MinSamples: 5}
		for _, r := range repos {
			// o/one is below the minimum sample count, o/two is not.
			samples, below := 12, false
			if r == "o/one" {
				samples, below = 3, true
			}
			d.Repos = append(d.Repos, repostats.RepoStats{
				Repo: r, Forge: "github", Backend: "github-actions",
				Stages: []repostats.Stage{{
					Stage: repostats.StageChecks, Samples: samples, Label: "measured", BelowMin: below,
					WindowStart: now.Add(-168 * time.Hour), WindowEnd: now, AsOf: now,
				}},
			})
		}
		return d
	}
}

// TestRepoStatsEndpoint covers the endpoint contract: reading never calls the
// forge (the panel backend is not touched), the repo filter can be repeated
// and is validated, and a backend without repo stats answers 501.
func TestRepoStatsEndpoint(t *testing.T) {
	var panels atomic.Int32
	var asked [][]string
	b := Backend{
		Panel: func(context.Context, app.Source, diagnose.Options) (panel.Panel, error) {
			panels.Add(1)
			return panel.Panel{}, nil
		},
		RepoStats: cannedRepoStats(&asked),
	}
	h := New(b)
	get := func(url string) (int, repostats.Doc) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", url, nil))
		var d repostats.Doc
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
				t.Fatalf("%s: %v body=%s", url, err, rec.Body.String())
			}
		}
		return rec.Code, d
	}
	// No filter, no configured repositories: every recorded repository.
	code, d := get("/v1/repo-stats")
	if code != http.StatusOK || len(d.Repos) != 2 {
		t.Fatalf("code=%d repos=%d, want both repositories", code, len(d.Repos))
	}
	// A repeated filter names the repositories, without duplicates.
	if _, d = get("/v1/repo-stats?repo=o/two&repo=o/one&repo=o/two"); len(d.Repos) != 2 || d.Repos[0].Repo != "o/two" {
		t.Errorf("filtered repos = %+v, want the named repositories in order", d.Repos)
	}
	if len(asked) != 2 || asked[0] != nil || len(asked[1]) != 2 || asked[1][0] != "o/two" || asked[1][1] != "o/one" {
		t.Errorf("backend asked for %+v, want nil then [o/two o/one]", asked)
	}
	// Reading the endpoint never calls the forge.
	for i := 0; i < 3; i++ {
		get("/v1/repo-stats")
	}
	if panels.Load() != 0 {
		t.Errorf("panel computed %d times, want 0 (reading repo stats never calls the forge)", panels.Load())
	}
	// An invalid repository name is rejected before it reaches the store.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/repo-stats?repo=not-a-repo", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("invalid repo code=%d, want 400", rec.Code)
	}
	// A backend without repo stats says so.
	rec = httptest.NewRecorder()
	New(Backend{}).ServeHTTP(rec, httptest.NewRequest("GET", "/v1/repo-stats", nil))
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("missing backend code=%d, want 501", rec.Code)
	}
}

// TestRepoStatsServesConfiguredRepos covers the default answer and the
// failure rule: the configured repositories are the ones answered for, and a
// repository whose refresh fails keeps its last figures with their as_of and
// the error, so one failure does not hide the others.
func TestRepoStatsServesConfiguredRepos(t *testing.T) {
	boom := errors.New("rate limit spent")
	b := Backend{
		Panel: func(_ context.Context, s app.Source, _ diagnose.Options) (panel.Panel, error) {
			if s.Repo == "o/two" {
				return panel.Panel{}, boom
			}
			return panel.Panel{Repo: s.Repo}, nil
		},
		RepoStats: cannedRepoStats(nil),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := New(b, WithPanelCache(ctx, time.Hour, "o/one", "o/two"))
	// Wait for both configured panels to have run their first refresh: the
	// succeeding one leaves warming, the failing one reports its error.
	waitPanel := func(repo, wantErr string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/panel?repo="+repo, nil))
			var p panel.Panel
			if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("panel %s: code=%d err=%v", repo, rec.Code, err)
			}
			if wantErr == "" && p.State != stateWarming && p.LastError == "" {
				return
			}
			if wantErr != "" && p.LastError == wantErr {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("panel %s did not reach its first refresh: %+v", repo, p)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitPanel("o/one", "")
	waitPanel("o/two", boom.Error())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/repo-stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var d repostats.Doc
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Repos) != 2 {
		t.Fatalf("repos = %+v, want the two configured repositories", d.Repos)
	}
	if d.Repos[0].Repo != "o/one" || d.Repos[1].Repo != "o/two" {
		t.Fatalf("repo order = %+v, want the configured repositories in order", d.Repos)
	}
	if d.Repos[0].Error != "" {
		t.Errorf("o/one error = %q, want none (its refresh succeeds)", d.Repos[0].Error)
	}
	if d.Repos[1].Error != boom.Error() {
		t.Errorf("o/two error = %q, want the refresh error %q", d.Repos[1].Error, boom.Error())
	}
	if len(d.Repos[1].Stages) == 0 {
		t.Error("o/two stages are empty; a failing repository keeps its last figures")
	}
}
