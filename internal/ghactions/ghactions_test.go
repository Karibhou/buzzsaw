package ghactions

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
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

// cappedAPI emulates GitHub's run list: newest first, filtered by the created
// range, at most 1000 results reachable, total_count reporting the full match.
type cappedAPI struct{ runs []map[string]any }

func (c *cappedAPI) Get(_ context.Context, path string, v any) error {
	u, err := url.Parse(path)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(u.Path, "repos/o/r/actions/runs") || strings.Contains(u.Path, "/jobs") {
		return json.Unmarshal([]byte(`{"jobs":[]}`), v)
	}
	lohi := strings.SplitN(u.Query().Get("created"), "..", 2)
	var match []map[string]any
	for _, r := range c.runs {
		at, _ := time.Parse(time.RFC3339, r["created_at"].(string))
		if lohi[0] != "*" {
			if lo, _ := time.Parse(time.RFC3339, lohi[0]); at.Before(lo) {
				continue
			}
		}
		if lohi[1] != "*" {
			if hi, _ := time.Parse(time.RFC3339, lohi[1]); at.After(hi) {
				continue
			}
		}
		match = append(match, r)
	}
	sort.Slice(match, func(i, j int) bool { return match[i]["created_at"].(string) > match[j]["created_at"].(string) })
	page, _ := strconv.Atoi(u.Query().Get("page"))
	lo, hi := min((page-1)*perPage, 1000), min(page*perPage, 1000, len(match))
	if lo > hi {
		lo = hi
	}
	b, _ := json.Marshal(map[string]any{"total_count": len(match), "workflow_runs": match[lo:hi]})
	return json.Unmarshal(b, v)
}

func TestListRunsBeatsThousandResultCap(t *testing.T) {
	base := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	api := &cappedAPI{}
	add := func(id int, at time.Time, prs any) {
		api.runs = append(api.runs, map[string]any{"id": id, "name": "t", "head_sha": fmt.Sprint("s", id), "created_at": at.Format(time.RFC3339), "pull_requests": prs})
	}
	// An early merged PR's run, buried under 1500 newer runs from a load generator.
	add(1, base, []map[string]any{{"number": 7, "base": map[string]any{"ref": "v6"}}})
	for i := 0; i < 1500; i++ {
		add(100+i, base.Add(time.Hour+time.Duration(i)*time.Second), []map[string]any{{"number": 9000 + i, "base": map[string]any{"ref": "v6"}}})
	}
	runs, err := New("o/r", api, nil).ListRuns(context.Background(), ci.Query{Since: base.Add(-time.Hour), Until: base.Add(3 * time.Hour), Branch: "v6"})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1501 {
		t.Fatalf("got %d runs, want 1501 (listing truncated at the 1000 cap)", len(runs))
	}
}

type countingAPI struct {
	API
	jobCalls atomic.Int32
}

func (c *countingAPI) Get(ctx context.Context, path string, v any) error {
	if strings.Contains(path, "/jobs?") {
		c.jobCalls.Add(1)
	}
	return c.API.Get(ctx, path, v)
}

func TestListRunsJobBudget(t *testing.T) {
	t.Setenv(JobBudgetEnv, "50")
	base := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	inner := &cappedAPI{}
	for i := 0; i < 2500; i++ {
		at := base.Add(time.Duration(i) * time.Second)
		inner.runs = append(inner.runs, map[string]any{"id": i + 1, "name": "t", "head_sha": fmt.Sprint("s", i), "created_at": at.Format(time.RFC3339),
			"run_started_at": at.Format(time.RFC3339), "updated_at": at.Add(time.Minute).Format(time.RFC3339), "conclusion": "success",
			"pull_requests": []map[string]any{{"number": i, "base": map[string]any{"ref": "v6"}}}})
	}
	api := &countingAPI{API: inner}
	ad := New("o/r", api, nil)
	q := ci.Query{Since: base.Add(-time.Hour), Until: base.Add(2 * time.Hour), Branch: "v6"}
	runs, err := ad.ListRuns(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2500 || api.jobCalls.Load() != 50 || ad.Estimated.Load() != 2450 {
		t.Fatalf("runs=%d jobCalls=%d estimated=%d", len(runs), api.jobCalls.Load(), ad.Estimated.Load())
	}
	var estimatedJobs int
	for _, r := range runs {
		for _, j := range r.Jobs {
			if j.Estimated {
				estimatedJobs++
			}
		}
	}
	if estimatedJobs != 2450 {
		t.Fatalf("estimatedJobs=%d, want 2450 (one Estimated placeholder per over-budget run)", estimatedJobs)
	}
	// Fetched jobs are held in memory, so a second refresh spends the budget on new runs only.
	if _, err := ad.ListRuns(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	if got := api.jobCalls.Load(); got != 100 {
		t.Fatalf("second refresh job calls total %d, want 100", got)
	}
}

func TestClientRateLimitBuckets(t *testing.T) {
	for _, tc := range []struct {
		resource string
		sleeps   int
	}{{"", 1}, {"core", 1}, {"search", 0}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.resource != "" {
				w.Header().Set("X-RateLimit-Resource", tc.resource)
			}
			w.Header().Set("X-RateLimit-Remaining", "5")
			w.Header().Set("X-RateLimit-Reset", "1030")
			fmt.Fprint(w, `{"ok":true}`)
		}))
		var slept []time.Duration
		c := newTestClient(srv, &slept)
		c.RateFloor = 10
		var out struct{ OK bool }
		for i := 0; i < 2; i++ {
			if err := c.Get(context.Background(), "x", &out); err != nil {
				t.Fatal(err)
			}
		}
		srv.Close()
		if len(slept) != tc.sleeps || (tc.sleeps == 1 && slept[0] != 30*time.Second+rateLimitSlack) {
			t.Errorf("resource %q: slept=%v, want %d sleeps (search has its own budget)", tc.resource, slept, tc.sleeps)
		}
	}
}

func TestCacheSource(t *testing.T) {
	api := &fakeAPI{routes: map[string]string{
		"repos/o/r/actions/cache/usage": `{"full_name":"o/r","active_caches_size_in_bytes":10737418240,"active_caches_count":2}`,
		"repos/o/r/actions/caches?":     `{"total_count":2,"actions_caches":[{"id":1,"ref":"refs/heads/main","key":"go-abcdef12","version":"v","last_accessed_at":"2026-12-03T00:00:00Z","created_at":"2026-12-01T00:00:00Z","size_in_bytes":6442450944},{"id":2,"ref":"refs/pull/5/merge","key":"go-12abcdef","version":"v","last_accessed_at":"2026-12-01T00:00:00Z","created_at":"2026-12-01T00:00:00Z","size_in_bytes":4294967296}]}`,
	}}
	ad := New("o/r", api, nil)
	var cs ci.CacheSource = ad
	u, err := cs.CacheUsage(context.Background())
	if err != nil || u.ActiveCount != 2 || u.ActiveBytes != 10737418240 {
		t.Fatalf("usage %+v err %v", u, err)
	}
	tests := []struct{ limit, want int }{{10, 2}, {1, 1}}
	for _, tc := range tests {
		got, err := cs.ListCaches(context.Background(), tc.limit)
		if err != nil || len(got) != tc.want {
			t.Fatalf("limit %d: %d entries err %v", tc.limit, len(got), err)
		}
		if got[0].ID != 1 || got[0].Key != "go-abcdef12" || got[0].Ref != "refs/heads/main" || got[0].SizeBytes != 6442450944 || got[0].LastAccessedAt.Sub(got[0].CreatedAt) != 48*time.Hour {
			t.Errorf("entry %+v", got[0])
		}
	}
	bad := &fakeAPI{routes: map[string]string{}}
	if _, err := New("o/r", bad, nil).CacheUsage(context.Background()); err == nil {
		t.Error("usage error must propagate so diagnose can note it")
	}
}
