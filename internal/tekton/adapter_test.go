package tekton

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

// recorded captures what the fake cluster received, from the handler's
// goroutines.
type recorded struct {
	mu      sync.Mutex
	auth    []string
	queries []string
}

func (r *recorded) note(auth, query string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.auth = append(r.auth, auth)
	r.queries = append(r.queries, query)
}

// listBody wraps item fixtures in a list response, with a continue token
// when next is set.
func listBody(items, next string) string {
	if next == "" {
		return `{"items":[` + items + `]}`
	}
	return `{"metadata":{"continue":"` + next + `"},"items":[` + items + `]}`
}

// tektonServer serves a fake Tekton API. pipelineRuns answers one list page
// per continue token; taskRuns answers the TaskRun list of one PipelineRun,
// taken from the labelSelector.
func tektonServer(t *testing.T, rec *recorded, pipelineRuns func(continueToken string) (items, next string), taskRuns func(run string) string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.note(r.Header.Get("Authorization"), r.URL.Path+"?"+r.URL.RawQuery)
		q := r.URL.Query()
		switch r.URL.Path {
		case apiRoot + "/namespaces/ci/pipelineruns":
			items, next := pipelineRuns(q.Get("continue"))
			fmt.Fprint(w, listBody(items, next))
		case apiRoot + "/namespaces/ci/taskruns":
			sel := q.Get("labelSelector")
			if !strings.HasPrefix(sel, labelPipelineRun+"=") {
				t.Errorf("taskrun list without a pipelinerun selector: %q", sel)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, listBody(taskRuns(strings.TrimPrefix(sel, labelPipelineRun+"=")), ""))
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// testAdapter binds the adapter to a fake cluster.
func testAdapter(t *testing.T, srv *httptest.Server, prs PRSource) *Adapter {
	t.Helper()
	ad, err := New("owner/repo", Options{Server: srv.URL, Token: "cluster-token", Namespace: "ci", PRs: prs})
	if err != nil {
		t.Fatal(err)
	}
	return ad
}

// pipelineRunFixture builds one PipelineRun item.
func pipelineRunFixture(name, created, params, labels, conditions string) string {
	return `{"metadata":{"name":"` + name + `","namespace":"ci","creationTimestamp":"` + created + `","labels":{` + labels + `}},` +
		`"spec":{"pipelineRef":{"name":"ci-pipeline"},"params":[` + params + `]},` +
		`"status":{"conditions":[` + conditions + `]}}`
}

// taskRunFixture builds one TaskRun item owned by a PipelineRun.
func taskRunFixture(name, pipelineTask, created, started, completed, conditions string) string {
	return `{"metadata":{"name":"` + name + `","namespace":"ci","creationTimestamp":"` + created + `","labels":{"` + labelPipelineRun + `":"pr-1","` + labelPipelineTask + `":"` + pipelineTask + `"}},` +
		`"spec":{"taskRef":{"name":"` + pipelineTask + `"}},` +
		`"status":{"startTime":"` + started + `","completionTime":"` + completed + `","conditions":[` + conditions + `]}}`
}

const succeededTrue = `{"type":"Succeeded","status":"True","reason":"Succeeded"}`

const triggerParams = `{"name":"sha","value":"sha1"},{"name":"base","value":"main"},{"name":"prs","value":"7"},{"name":"repo","value":"owner/repo"}`

// TestListRuns pins the PipelineRun to Run mapping and the listing filters:
// only terminal runs inside the window, attributed to this repository and
// carrying a pull request reference, are listed.
func TestListRuns(t *testing.T) {
	prs := pipelineRunFixture("pr-1", "2026-12-20T10:00:00Z", triggerParams, `"pipelinesascode.tekton.dev/sha-title":"Add feature"`, succeededTrue) + "," +
		pipelineRunFixture("pr-other-repo", "2026-12-20T11:00:00Z", `{"name":"sha","value":"sha2"},{"name":"prs","value":"8"},{"name":"repo","value":"other/repo"}`, "", succeededTrue) + "," +
		pipelineRunFixture("pr-running", "2026-12-20T12:00:00Z", `{"name":"prs","value":"9"}`, "", `{"type":"Succeeded","status":"Unknown","reason":"Running"}`) + "," +
		pipelineRunFixture("pr-no-pr", "2026-12-20T13:00:00Z", `{"name":"sha","value":"sha3"}`, "", succeededTrue) + "," +
		pipelineRunFixture("pr-old", "2026-12-01T10:00:00Z", `{"name":"prs","value":"10"}`, "", succeededTrue) + "," +
		pipelineRunFixture("pr-cancelled", "2026-12-20T14:00:00Z", `{"name":"sha","value":"sha4"},{"name":"base","value":"main"},{"name":"prs","value":"11"}`, "", `{"type":"Succeeded","status":"False","reason":"Cancelled"}`)
	taskruns := map[string]string{
		"pr-1": taskRunFixture("pr-1-build", "build", "2026-12-20T10:00:10Z", "2026-12-20T10:00:40Z", "2026-12-20T10:10:40Z", succeededTrue) + "," +
			taskRunFixture("pr-1-test", "test", "2026-12-20T10:00:10Z", "2026-12-20T10:00:41Z", "2026-12-20T10:20:41Z", `{"type":"Succeeded","status":"False","reason":"Failed"}`),
		"pr-cancelled": taskRunFixture("pr-cancelled-build", "build", "2026-12-20T14:00:10Z", "2026-12-20T14:00:20Z", "2026-12-20T14:05:20Z", `{"type":"Succeeded","status":"False","reason":"Cancelled"}`),
	}
	rec := &recorded{}
	srv := tektonServer(t, rec, func(string) (string, string) { return prs, "" }, func(run string) string { return taskruns[run] })
	ad := testAdapter(t, srv, nil)
	q := ci.Query{Since: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), Until: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)}
	runs, err := ad.ListRuns(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("listed %d runs, want 2 (pr-1 and pr-cancelled): %+v", len(runs), runs)
	}
	var first ci.Run
	for _, r := range runs {
		if r.HeadSHA == "sha1" {
			first = r
		}
	}
	if first.ID == 0 || first.Workflow != "ci-pipeline" || first.Conclusion != ci.ConclusionSuccess {
		t.Errorf("run mapping off: %+v", first)
	}
	if first.Attempt != 1 || !first.CreatedAt.Equal(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("run identity off: %+v", first)
	}
	if first.Event != ci.EventPullRequest || first.HeadMessage != "Add feature" {
		t.Errorf("run attribution off: %+v", first)
	}
	if len(first.PRs) != 1 || first.PRs[0].Number != 7 || first.PRs[0].BaseRef != "main" {
		t.Errorf("PR refs off: %+v", first.PRs)
	}
	if len(first.Jobs) != 2 {
		t.Fatalf("jobs off: %+v", first.Jobs)
	}
	build, test := first.Jobs[0], first.Jobs[1]
	if build.Name != "build" || build.Conclusion != ci.ConclusionSuccess || build.Status != statusCompleted {
		t.Errorf("build job off: %+v", build)
	}
	if qs, ok := build.QueueSeconds(); !ok || qs != 30 {
		t.Errorf("build queue seconds off: %v %v", qs, ok)
	}
	if build.Minutes() != 10 {
		t.Errorf("build minutes off: %v", build.Minutes())
	}
	if test.Name != "test" || test.Conclusion != ci.ConclusionFailure {
		t.Errorf("test job off: %+v", test)
	}
	for _, r := range runs {
		if r.HeadSHA == "sha4" && r.Conclusion != ci.ConclusionCancelled {
			t.Errorf("cancelled run conclusion off: %+v", r)
		}
	}
	if len(rec.auth) == 0 || rec.auth[0] != "Bearer cluster-token" {
		t.Errorf("authorization header off: %v", rec.auth)
	}
}

// TestListRunsConclusionMapping table-tests the Succeeded condition mapping.
func TestListRunsConclusionMapping(t *testing.T) {
	tests := []struct {
		name       string
		conditions string
		want       string
		wantListed bool
	}{
		{"success", succeededTrue, ci.ConclusionSuccess, true},
		{"failure", `{"type":"Succeeded","status":"False","reason":"Failed"}`, ci.ConclusionFailure, true},
		{"cancelled", `{"type":"Succeeded","status":"False","reason":"Cancelled"}`, ci.ConclusionCancelled, true},
		{"graceful cancel", `{"type":"Succeeded","status":"False","reason":"PipelineRunCancelledGracefully"}`, ci.ConclusionCancelled, true},
		{"timeout", `{"type":"Succeeded","status":"False","reason":"PipelineRunTimeout"}`, ci.ConclusionTimedOut, true},
		{"timed out", `{"type":"Succeeded","status":"False","reason":"TimedOut"}`, ci.ConclusionTimedOut, true},
		{"still running", `{"type":"Succeeded","status":"Unknown","reason":"Running"}`, "", false},
		{"no conditions", ``, "", false},
		{"other condition type", `{"type":"PipelineRunPending","status":"Unknown","reason":"Pending"}`, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recorded{}
			srv := tektonServer(t, rec,
				func(string) (string, string) {
					return pipelineRunFixture("pr-1", "2026-12-20T10:00:00Z", triggerParams, "", tt.conditions), ""
				},
				func(string) string { return "" })
			ad := testAdapter(t, srv, nil)
			runs, err := ad.ListRuns(context.Background(), ci.Query{})
			if err != nil {
				t.Fatal(err)
			}
			if !tt.wantListed {
				if len(runs) != 0 {
					t.Fatalf("listed %d runs, want 0", len(runs))
				}
				return
			}
			if len(runs) != 1 {
				t.Fatalf("listed %d runs, want 1", len(runs))
			}
			if runs[0].Conclusion != tt.want {
				t.Fatalf("conclusion %q, want %q", runs[0].Conclusion, tt.want)
			}
		})
	}
}

// TestListRunsMatrixTaskRuns pins TaskRun naming: matrix instances arrive as
// separate TaskRuns sharing the pipelineTask label, so the second gets an
// ordinal suffix; a TaskRun without the label falls back to its taskRef.
func TestListRunsMatrixTaskRuns(t *testing.T) {
	trs := taskRunFixture("pr-1-build-0", "build", "2026-12-20T10:00:10Z", "2026-12-20T10:00:20Z", "2026-12-20T10:01:20Z", succeededTrue) + "," +
		taskRunFixture("pr-1-build-1", "build", "2026-12-20T10:00:10Z", "2026-12-20T10:00:21Z", "2026-12-20T10:02:21Z", succeededTrue) + "," +
		`{"metadata":{"name":"pr-1-standalone","namespace":"ci","creationTimestamp":"2026-12-20T10:00:10Z","labels":{"` + labelPipelineRun + `":"pr-1"}},"spec":{"taskRef":{"name":"lint"}},"status":{"startTime":"2026-12-20T10:00:30Z","completionTime":"2026-12-20T10:01:30Z","conditions":[` + succeededTrue + `]}}`
	rec := &recorded{}
	srv := tektonServer(t, rec,
		func(string) (string, string) {
			return pipelineRunFixture("pr-1", "2026-12-20T10:00:00Z", triggerParams, "", succeededTrue), ""
		},
		func(string) string { return trs })
	ad := testAdapter(t, srv, nil)
	runs, err := ad.ListRuns(context.Background(), ci.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || len(runs[0].Jobs) != 3 {
		t.Fatalf("runs/jobs off: %+v", runs)
	}
	want := []string{"build", "build (2)", "lint"}
	for i, j := range runs[0].Jobs {
		if j.Name != want[i] {
			t.Errorf("job %d name %q, want %q", i, j.Name, want[i])
		}
	}
}

// TestListRunsQueueBatch pins queue batches: a run started on a buzzsaw
// queue branch reads as a merge group with every PR of the batch, both via
// the trigger params and via the branch Pipelines as Code matched.
func TestListRunsQueueBatch(t *testing.T) {
	paramRun := pipelineRunFixture("pr-batch", "2026-12-20T10:00:00Z",
		`{"name":"sha","value":"shaq"},{"name":"ref","value":"buzzsaw/queue/3"},{"name":"base","value":"main"},{"name":"prs","value":"7,9"},{"name":"repo","value":"owner/repo"}`,
		"", succeededTrue)
	pacRun := pipelineRunFixture("pr-pac-batch", "2026-12-20T11:00:00Z", "",
		`"pipelinesascode.tekton.dev/target-branch":"refs/heads/buzzsaw/queue/5","pipelinesascode.tekton.dev/pull-request":"11","pipelinesascode.tekton.dev/repository-url":"https://github.com/owner/repo"`,
		succeededTrue)
	rec := &recorded{}
	srv := tektonServer(t, rec,
		func(string) (string, string) { return paramRun + "," + pacRun, "" },
		func(string) string { return "" })
	ad := testAdapter(t, srv, nil)
	runs, err := ad.ListRuns(context.Background(), ci.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("listed %d runs, want 2: %+v", len(runs), runs)
	}
	for _, r := range runs {
		if r.Event != ci.EventMergeGroup {
			t.Errorf("run %s event %q, want %q", r.HeadSHA, r.Event, ci.EventMergeGroup)
		}
	}
	batch := runs[0]
	if len(batch.PRs) != 2 || batch.PRs[0].Number != 7 || batch.PRs[1].Number != 9 || batch.PRs[0].BaseRef != "main" {
		t.Errorf("batch PR refs off: %+v", batch.PRs)
	}
	pac := runs[1]
	if len(pac.PRs) != 1 || pac.PRs[0].Number != 11 {
		t.Errorf("Pipelines as Code batch PR refs off: %+v", pac.PRs)
	}
}

// TestListRunsPacLabels pins attribution from Pipelines as Code labels
// alone, and the repository filter against the repository-url label.
func TestListRunsPacLabels(t *testing.T) {
	labels := `"pipelinesascode.tekton.dev/sha":"shap","pipelinesascode.tekton.dev/sha-title":"Fix bug","pipelinesascode.tekton.dev/event-type":"pull_request","pipelinesascode.tekton.dev/target-branch":"main","pipelinesascode.tekton.dev/original-pr-number":"12","pipelinesascode.tekton.dev/repository-url":"`
	mine := pipelineRunFixture("pr-pac", "2026-12-20T10:00:00Z", "", labels+`https://github.com/owner/repo"`, succeededTrue)
	theirs := pipelineRunFixture("pr-pac-other", "2026-12-20T11:00:00Z", "", labels+`https://github.com/other/repo.git"`, succeededTrue)
	rec := &recorded{}
	srv := tektonServer(t, rec,
		func(string) (string, string) { return mine + "," + theirs, "" },
		func(string) string { return "" })
	ad := testAdapter(t, srv, nil)
	runs, err := ad.ListRuns(context.Background(), ci.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("listed %d runs, want 1: %+v", len(runs), runs)
	}
	r := runs[0]
	if r.HeadSHA != "shap" || r.Event != ci.EventPullRequest || r.HeadMessage != "Fix bug" {
		t.Errorf("Pipelines as Code attribution off: %+v", r)
	}
	if len(r.PRs) != 1 || r.PRs[0].Number != 12 || r.PRs[0].BaseRef != "main" {
		t.Errorf("Pipelines as Code PR refs off: %+v", r.PRs)
	}
}

// TestListRunsUnmarkedRepoKept pins that a PipelineRun naming no repository
// is kept: it cannot be attributed, so dropping it would hide cost.
func TestListRunsUnmarkedRepoKept(t *testing.T) {
	rec := &recorded{}
	srv := tektonServer(t, rec,
		func(string) (string, string) {
			return pipelineRunFixture("pr-manual", "2026-12-20T10:00:00Z", `{"name":"prs","value":"7"}`, "", succeededTrue), ""
		},
		func(string) string { return "" })
	ad := testAdapter(t, srv, nil)
	runs, err := ad.ListRuns(context.Background(), ci.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("listed %d runs, want the unmarked one", len(runs))
	}
}

// TestListRunsBranchFilter pins the base-branch filter.
func TestListRunsBranchFilter(t *testing.T) {
	main := pipelineRunFixture("pr-main", "2026-12-20T10:00:00Z", `{"name":"sha","value":"sha1"},{"name":"base","value":"main"},{"name":"prs","value":"7"}`, "", succeededTrue)
	dev := pipelineRunFixture("pr-dev", "2026-12-20T11:00:00Z", `{"name":"sha","value":"sha2"},{"name":"base","value":"dev"},{"name":"prs","value":"8"}`, "", succeededTrue)
	rec := &recorded{}
	srv := tektonServer(t, rec,
		func(string) (string, string) { return main + "," + dev, "" },
		func(string) string { return "" })
	ad := testAdapter(t, srv, nil)
	runs, err := ad.ListRuns(context.Background(), ci.Query{Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].HeadSHA != "sha1" {
		t.Fatalf("branch filter off: %+v", runs)
	}
}

// TestListRunsAttempts pins attempt numbering: a rerun of the same head SHA
// and pipeline counts as attempt 2, and another pipeline on the same head
// keeps its own attempt 1.
func TestListRunsAttempts(t *testing.T) {
	first := pipelineRunFixture("pr-1", "2026-12-20T10:00:00Z", `{"name":"sha","value":"sha1"},{"name":"base","value":"main"},{"name":"prs","value":"7"}`, "", `{"type":"Succeeded","status":"False","reason":"Failed"}`)
	rerun := pipelineRunFixture("pr-1-rerun", "2026-12-20T11:00:00Z", `{"name":"sha","value":"sha1"},{"name":"base","value":"main"},{"name":"prs","value":"7"}`, "", succeededTrue)
	other := `{"metadata":{"name":"pr-2","namespace":"ci","creationTimestamp":"2026-12-20T10:30:00Z","labels":{}},` +
		`"spec":{"pipelineRef":{"name":"nightly"},"params":[{"name":"sha","value":"sha1"},{"name":"base","value":"main"},{"name":"prs","value":"7"}]},` +
		`"status":{"conditions":[` + succeededTrue + `]}}`
	rec := &recorded{}
	srv := tektonServer(t, rec,
		func(string) (string, string) { return first + "," + rerun + "," + other, "" },
		func(string) string { return "" })
	ad := testAdapter(t, srv, nil)
	runs, err := ad.ListRuns(context.Background(), ci.Query{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"pr-1": 1, "pr-1-rerun": 2, "pr-2": 1}
	byID := map[int64]ci.Run{}
	for _, r := range runs {
		byID[r.ID] = r
	}
	for name, attempt := range want {
		id := runID("ci", name)
		r, ok := byID[id]
		if !ok {
			t.Fatalf("run %s not listed", name)
		}
		if r.Attempt != attempt {
			t.Errorf("run %s attempt %d, want %d", name, r.Attempt, attempt)
		}
	}
	if byID[runID("ci", "pr-1-rerun")].Conclusion != ci.ConclusionSuccess {
		t.Errorf("rerun conclusion off: %+v", byID[runID("ci", "pr-1-rerun")])
	}
}

// TestListRunsPagination pins continue-token paging of the run list and the
// MaxPages ceiling.
func TestListRunsPagination(t *testing.T) {
	page1 := pipelineRunFixture("pr-1", "2026-12-20T10:00:00Z", triggerParams, "", succeededTrue)
	page2 := pipelineRunFixture("pr-2", "2026-12-20T11:00:00Z", triggerParams, "", succeededTrue)
	rec := &recorded{}
	srv := tektonServer(t, rec,
		func(continueToken string) (string, string) {
			if continueToken == "" {
				return page1, "page2"
			}
			return page2, ""
		},
		func(string) string { return "" })
	ad := testAdapter(t, srv, nil)
	runs, err := ad.ListRuns(context.Background(), ci.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("listed %d runs, want 2 across pages", len(runs))
	}
	sawContinue := false
	for _, q := range rec.queries {
		if strings.Contains(q, "continue=page2") {
			sawContinue = true
		}
	}
	if !sawContinue {
		t.Errorf("no request carried the continue token: %v", rec.queries)
	}

	capped, err := ad.ListRuns(context.Background(), ci.Query{MaxPages: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(capped) != 1 {
		t.Fatalf("MaxPages=1 listed %d runs, want 1", len(capped))
	}
}

// TestListRunsRetries pins that a 5xx response is retried and a persistent
// one gives up with the attempt count. Only the PipelineRun list is counted:
// a successful listing also fetches the TaskRun list of every kept run.
func TestListRunsRetries(t *testing.T) {
	var requests int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/"+resourcePipelineRuns) {
			fmt.Fprint(w, listBody("", ""))
			return
		}
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, listBody(pipelineRunFixture("pr-1", "2026-12-20T10:00:00Z", triggerParams, "", succeededTrue), ""))
	}))
	t.Cleanup(srv.Close)
	ad := testAdapter(t, srv, nil)
	runs, err := ad.ListRuns(context.Background(), ci.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || requests != 2 {
		t.Fatalf("retried listing off: %d runs, %d PipelineRun list requests", len(runs), requests)
	}

	alwaysDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(alwaysDown.Close)
	if _, err := testAdapter(t, alwaysDown, nil).ListRuns(context.Background(), ci.Query{}); err == nil || !strings.Contains(err.Error(), "giving up after 3 attempts") {
		t.Fatalf("persistent 5xx error: %v", err)
	}
}

// TestListRunsNonRetriableStatus pins that a 4xx fails at once, without
// burning retries.
func TestListRunsNonRetriableStatus(t *testing.T) {
	var requests int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"reason":"Forbidden"}`)
	}))
	t.Cleanup(srv.Close)
	ad := testAdapter(t, srv, nil)
	if _, err := ad.ListRuns(context.Background(), ci.Query{}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("forbidden error: %v", err)
	}
	if requests != 1 {
		t.Fatalf("%d requests, want 1: a 4xx is not retried", requests)
	}
}

// fakePRs is a recording forge delegate.
type fakePRs struct {
	mu   sync.Mutex
	seen []int
}

func (f *fakePRs) PullRequest(_ context.Context, n int) (ci.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, n)
	return ci.PullRequest{Number: n, Merged: true}, nil
}

func (f *fakePRs) PullRequestFiles(_ context.Context, n int) ([]string, error) {
	return []string{"docs/a.md"}, nil
}

// TestPullRequestDelegation pins that the PR calls go to the forge delegate
// and fail with a named gap when none is configured.
func TestPullRequestDelegation(t *testing.T) {
	f := &fakePRs{}
	rec := &recorded{}
	srv := tektonServer(t, rec, func(string) (string, string) { return "", "" }, func(string) string { return "" })
	ad := testAdapter(t, srv, f)
	pr, err := ad.PullRequest(context.Background(), 7)
	if err != nil || !pr.Merged {
		t.Fatalf("delegate call: %v %+v", err, pr)
	}
	files, err := ad.PullRequestFiles(context.Background(), 7)
	if err != nil || len(files) != 1 {
		t.Fatalf("delegate files: %v %v", err, files)
	}
	if len(f.seen) != 1 || f.seen[0] != 7 {
		t.Errorf("delegate saw %v, want [7]", f.seen)
	}

	bare := testAdapter(t, srv, nil)
	if _, err := bare.PullRequest(context.Background(), 7); err == nil || !strings.Contains(err.Error(), "no forge delegate") {
		t.Fatalf("missing delegate error: %v", err)
	}
	if _, err := bare.PullRequestFiles(context.Background(), 7); err == nil {
		t.Fatal("missing delegate files error: want one")
	}
}

// TestListedEvents pins what the waste table is told about the listing.
func TestListedEvents(t *testing.T) {
	rec := &recorded{}
	srv := tektonServer(t, rec, func(string) (string, string) { return "", "" }, func(string) string { return "" })
	events := testAdapter(t, srv, nil).ListedEvents()
	want := ci.EventPullRequest + "," + ci.EventMergeGroup
	if strings.Join(events, ",") != want {
		t.Fatalf("ListedEvents %v, want %s", events, want)
	}
}
