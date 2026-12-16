package ghactions

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

type fakeAPI struct {
	routes map[string]string
	calls  atomic.Int32
}

func (f *fakeAPI) Get(_ context.Context, path string, v any) error {
	f.calls.Add(1)
	for prefix, body := range f.routes {
		if strings.HasPrefix(path, prefix) {
			return json.Unmarshal([]byte(body), v)
		}
	}
	return fmt.Errorf("unexpected path %s", path)
}

func TestListRunsBranchFilterAndCache(t *testing.T) {
	api := &fakeAPI{routes: map[string]string{
		"repos/o/r/actions/runs?": `{"workflow_runs":[
		 {"id":1,"name":"tests","conclusion":"success","head_sha":"a","run_attempt":2,"pull_requests":[{"number":7,"base":{"ref":"main"}}]},
		 {"id":2,"name":"tests","conclusion":"success","head_sha":"b","pull_requests":[{"number":8,"base":{"ref":"dev"}}]}]}`,
		"repos/o/r/actions/runs/": `{"jobs":[{"name":"j","conclusion":"success","created_at":"2026-12-01T00:00:00Z","started_at":"2026-12-01T00:00:30Z","completed_at":"2026-12-01T00:10:30Z"}]}`,
	}}
	cache := DirCache{Dir: t.TempDir()}
	ad := New("o/r", api, cache)
	q := ci.Query{Branch: "main", Since: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	runs, err := ad.ListRuns(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].ID != 1 || runs[0].Attempt != 2 || runs[0].Jobs[0].Minutes() != 10 {
		t.Fatalf("unexpected runs: %+v", runs)
	}
	first := api.calls.Load()
	if _, err := ad.ListRuns(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	if got := api.calls.Load() - first; got != 1 { // only the run list; jobs come from cache
		t.Fatalf("second call made %d API calls, want 1", got)
	}
}

func TestPullRequestMerged(t *testing.T) {
	api := &fakeAPI{routes: map[string]string{"repos/o/r/pulls/1": `{"state":"closed","merged_at":"2026-12-01T00:00:00Z"}`}}
	pr, err := New("o/r", api, nil).PullRequest(context.Background(), 1)
	if err != nil || !pr.Merged {
		t.Fatalf("got %+v %v", pr, err)
	}
}

func newTestClient(srv *httptest.Server, slept *[]time.Duration) *Client {
	c := NewClient("tok")
	c.BaseURL = srv.URL
	c.Sleep = func(_ context.Context, d time.Duration) error { *slept = append(*slept, d); return nil }
	c.Now = func() time.Time { return time.Unix(1000, 0) }
	return c
}

func TestClientRetries(t *testing.T) {
	tests := []struct {
		name      string
		responses []func(w http.ResponseWriter)
		wantErr   bool
		wantSleep time.Duration
	}{
		{"server error then ok", []func(http.ResponseWriter){
			func(w http.ResponseWriter) { w.WriteHeader(502) },
			func(w http.ResponseWriter) { fmt.Fprint(w, `{"ok":true}`) }}, false, baseBackoff},
		{"primary rate limit waits until reset", []func(http.ResponseWriter){
			func(w http.ResponseWriter) {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", "1030")
				w.WriteHeader(403)
			},
			func(w http.ResponseWriter) { fmt.Fprint(w, `{"ok":true}`) }}, false, 30*time.Second + rateLimitSlack},
		{"retry-after", []func(http.ResponseWriter){
			func(w http.ResponseWriter) { w.Header().Set("Retry-After", "5"); w.WriteHeader(429) },
			func(w http.ResponseWriter) { fmt.Fprint(w, `{"ok":true}`) }}, false, 5*time.Second + rateLimitSlack},
		{"plain 403 fails fast", []func(http.ResponseWriter){func(w http.ResponseWriter) { w.WriteHeader(403) }}, true, 0},
		{"reset too far away", []func(http.ResponseWriter){func(w http.ResponseWriter) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "999999")
			w.WriteHeader(403)
		}}, true, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			i := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer tok" {
					t.Error("missing auth header")
				}
				tc.responses[min(i, len(tc.responses)-1)](w)
				i++
			}))
			defer srv.Close()
			var slept []time.Duration
			var out struct{ OK bool }
			err := newTestClient(srv, &slept).Get(context.Background(), "x", &out)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr && (!out.OK || len(slept) != 1 || slept[0] != tc.wantSleep) {
				t.Fatalf("out=%+v slept=%v want %v", out, slept, tc.wantSleep)
			}
		})
	}
}

func TestAttributePRsFallback(t *testing.T) {
	api := &fakeAPI{routes: map[string]string{
		"repos/o/r/actions/runs?": `{"workflow_runs":[
		 {"id":1,"name":"t","head_sha":"a","head_branch":"feat","head_repository":{"full_name":"fork/r"},"created_at":"2026-12-02T00:00:00Z"},
		 {"id":2,"name":"t","head_sha":"b","head_branch":"feat","head_repository":{"full_name":"fork/r"},"created_at":"2026-12-09T00:00:00Z"},
		 {"id":3,"name":"t","head_sha":"c","head_branch":"other","head_repository":{"full_name":"fork/r"},"created_at":"2026-12-02T00:00:00Z"}]}`,
		"repos/o/r/actions/runs/": `{"jobs":[]}`,
		"repos/o/r/pulls?":        `[{"number":9,"state":"closed","created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-05T00:00:00Z","closed_at":"2026-12-05T00:00:00Z","merged_at":"2026-12-05T00:00:00Z","base":{"ref":"main"},"head":{"ref":"feat","repo":{"full_name":"fork/r"}}}]`,
	}}
	runs, err := New("o/r", api, nil).ListRuns(context.Background(), ci.Query{Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	// Run 2 is after the PR closed (branch name reuse) and run 3 has another branch.
	if len(runs) != 1 || runs[0].ID != 1 || runs[0].PRs[0].Number != 9 {
		t.Fatalf("unexpected: %+v", runs)
	}
}
