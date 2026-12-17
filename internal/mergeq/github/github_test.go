package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgetest"
	"github.com/hivecommons/buzzsaw/internal/mergeq/github"
)

const repoPath = "/api/v3/repos/o/r"

// mock serves the GitHub REST subset the adapter uses, backed by the fake git model.
func mock(f *fake.Forge) http.Handler {
	re := func(p string) *regexp.Regexp { return regexp.MustCompile("^" + repoPath + p + "$") }
	var (
		refGet  = re(`/git/ref/heads/(.+)`)
		refs    = re(`/git/refs`)
		refMut  = re(`/git/refs/heads/(.+)`)
		matches = re(`/git/matching-refs/heads/(.+)`)
		merges  = re(`/merges`)
		status  = re(`/commits/([0-9a-f]+)/status`)
		checks  = re(`/commits/([0-9a-f]+)/check-runs`)
		pulls   = re(`/pulls`)
		cmts    = re(`/issues/(\d+)/comments`)
		labels  = re(`/issues/(\d+)/labels`)
		labelDe = re(`/issues/(\d+)/labels/(.+)`)
		prFiles = re(`/pulls/(\d+)/files`)
	)
	out := func(w http.ResponseWriter, code int, v any) {
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		s := func(k string) string { v, _ := body[k].(string); return v }
		switch {
		case r.Method == "GET" && refGet.MatchString(p):
			sha, ok := f.RefSHA(refGet.FindStringSubmatch(p)[1])
			if !ok {
				out(w, 404, nil)
				return
			}
			out(w, 200, map[string]any{"object": map[string]string{"sha": sha}})
		case r.Method == "GET" && matches.MatchString(p):
			names, _ := f.ListRefs(context.Background(), matches.FindStringSubmatch(p)[1])
			var list []map[string]string
			for _, n := range names {
				list = append(list, map[string]string{"ref": "refs/heads/" + n})
			}
			out(w, 200, list)
		case r.Method == "POST" && refs.MatchString(p):
			name := s("ref")[len("refs/heads/"):]
			if !f.CreateRef(name, s("sha")) {
				out(w, 422, map[string]string{"message": "Reference already exists"})
				return
			}
			out(w, 201, nil)
		case r.Method == "PATCH" && refMut.MatchString(p):
			if err := f.FastForward(context.Background(), refMut.FindStringSubmatch(p)[1], s("sha")); err != nil {
				out(w, 422, map[string]string{"message": "Update is not a fast forward"})
				return
			}
			out(w, 200, nil)
		case r.Method == "DELETE" && refMut.MatchString(p):
			_ = f.DeleteRef(context.Background(), refMut.FindStringSubmatch(p)[1])
			out(w, 204, nil)
		case r.Method == "POST" && merges.MatchString(p):
			before, _ := f.RefSHA(s("base"))
			sha, ok := f.MergeInto(s("base"), s("head"))
			switch {
			case !ok:
				out(w, 409, map[string]string{"message": "Merge conflict"})
			case sha == before:
				out(w, 204, nil)
			default:
				out(w, 201, map[string]string{"sha": sha})
			}
		case status.MatchString(p):
			st := f.StatusOf(status.FindStringSubmatch(p)[1])
			state := map[int]string{0: "pending", 1: "success", 2: "failure"}[int(st.State)]
			out(w, 200, map[string]any{"state": state, "total_count": 1, "statuses": []map[string]string{{"context": "ci", "state": state}}})
		case checks.MatchString(p):
			out(w, 200, map[string]any{"total_count": 0, "check_runs": []any{}})
		case r.Method == "GET" && pulls.MatchString(p):
			var list []map[string]any
			for _, st := range f.PRStates(r.URL.Query().Get("base")) {
				var ls []map[string]string
				if st.Queued {
					ls = append(ls, map[string]string{"name": "queue"})
				}
				if st.Failed {
					ls = append(ls, map[string]string{"name": "queue/failed"})
				}
				if st.Hold {
					ls = append(ls, map[string]string{"name": "hold"})
				}
				if st.Priority > 0 {
					ls = append(ls, map[string]string{"name": "queue/hotfix"})
				}
				list = append(list, map[string]any{"number": st.Number, "head": map[string]any{"sha": st.Head, "ref": "feat/x", "repo": map[string]string{"full_name": "o/r"}}, "labels": ls})
			}
			out(w, 200, list)
		case r.Method == "GET" && prFiles.MatchString(p):
			n, _ := strconv.Atoi(prFiles.FindStringSubmatch(p)[1])
			var list []map[string]string
			for _, fn := range f.PRFiles(n) {
				list = append(list, map[string]string{"filename": fn})
			}
			out(w, 200, list)
		case r.Method == "POST" && cmts.MatchString(p):
			n, _ := strconv.Atoi(cmts.FindStringSubmatch(p)[1])
			_ = f.Comment(context.Background(), n, s("body"))
			out(w, 201, nil)
		case r.Method == "POST" && labels.MatchString(p):
			n, _ := strconv.Atoi(labels.FindStringSubmatch(p)[1])
			f.MarkFailed(n)
			out(w, 200, nil)
		case r.Method == "DELETE" && labelDe.MatchString(p):
			n, _ := strconv.Atoi(labelDe.FindStringSubmatch(p)[1])
			f.SetQueued(n, false)
			out(w, 200, nil)
		default:
			out(w, 404, map[string]string{"message": r.Method + " " + p})
		}
	})
}

type env struct {
	f   *fake.Forge
	gh  *github.Forge
	now *time.Time
}

func newEnv(t *testing.T) env {
	now := time.Unix(0, 0)
	f := fake.New("main", func() time.Time { return now }, 12*time.Minute)
	srv := httptest.NewServer(mock(f))
	t.Cleanup(srv.Close)
	// A GHE-style base URL proves the adapter is not hard-wired to api.github.com.
	gh := github.New(github.Config{BaseURL: srv.URL + "/api/v3", Repo: "o/r", Token: "t", PriorityLabels: map[string]int{"queue/hotfix": 100}})
	return env{f, gh, &now}
}

func TestGitHubAdapterConforms(t *testing.T) {
	forgetest.Run(t, func(t *testing.T) forgetest.Harness {
		e := newEnv(t)
		return forgetest.FakeHarness(e.f, e.gh, e.now)
	})
}

// TestQueueThroughGitHubAdapter drives the real queue core over the REST adapter,
// including a bisect, with no merge_group and no native queue involved.
func TestQueueThroughGitHubAdapter(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 4; i++ {
		files := map[string]string{"f" + strconv.Itoa(i): "x"}
		if i == 3 {
			files["bad"] = fake.FailMarker
		}
		e.f.AddPR(i, "main", files, 0)
		e.f.Enqueue(i)
	}
	q := mergeq.New(e.gh, mergeq.Config{Base: "main", BatchSize: 4, Depth: 2, Now: func() time.Time { return *e.now }})
	for i := 0; i < 600; i++ {
		if err := q.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		*e.now = e.now.Add(30 * time.Second)
	}
	for _, n := range []int{1, 2, 4} {
		if !e.f.Merged(n, "main") {
			t.Fatalf("PR %d not merged", n)
		}
	}
	if e.f.Merged(3, "main") || !e.f.Failed(3) {
		t.Fatal("bad PR must be ejected and labelled failed")
	}
	if _, ok := e.f.BaseFiles("main")["bad"]; ok {
		t.Fatal("failing change reached base")
	}
}

func TestListQueuedFetchFiles(t *testing.T) {
	host := fake.New("main", func() time.Time { return time.Unix(0, 0) }, 12*time.Minute)
	host.AddPR(7, "main", map[string]string{"docs/a.md": "1", "internal/b.go": "2"}, 0)
	host.AddPR(8, "main", map[string]string{"go.mod": "3"}, 0)
	host.Enqueue(7)
	host.Enqueue(8)

	for _, tc := range []struct {
		name      string
		fetch     bool
		failFiles bool
		want      map[int][]string
	}{
		{"disabled", false, false, map[int][]string{7: nil, 8: nil}},
		{"success", true, false, map[int][]string{7: {"docs/a.md", "internal/b.go"}, 8: {"go.mod"}}},
		{"one files request fails", true, true, map[int][]string{7: nil, 8: {"go.mod"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := mock(host)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.failFiles && r.URL.Path == repoPath+"/pulls/7/files" {
					http.Error(w, "files unavailable", http.StatusBadGateway)
					return
				}
				handler.ServeHTTP(w, r)
			}))
			defer srv.Close()

			g := github.New(github.Config{BaseURL: srv.URL + "/api/v3", Repo: "o/r", FetchFiles: tc.fetch})
			prs, err := g.ListQueued(context.Background(), "main")
			if err != nil {
				t.Fatal(err)
			}
			got := make(map[int][]string, len(prs))
			for _, pr := range prs {
				got[pr.Number] = pr.Files
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ListQueued file lists = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDryRunRefusesWrites(t *testing.T) {
	var writes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes++
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"object":{"sha":"abc"}}`))
	}))
	defer srv.Close()
	g := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r", DryRun: true})
	ctx := context.Background()
	if tip, err := g.BaseTip(ctx, "main"); err != nil || tip != "abc" {
		t.Fatalf("reads must work: %q %v", tip, err)
	}
	if _, err := g.CreateTempRef(ctx, "t", "abc", []forge.PR{{Number: 1, HeadSHA: "x"}}); !errors.Is(err, github.ErrDryRun) {
		t.Fatalf("want github.ErrDryRun, got %v", err)
	}
	for _, err := range []error{g.FastForward(ctx, "main", "x"), g.Comment(ctx, 1, "hi"), g.Dequeue(ctx, 1, "r")} {
		if !errors.Is(err, github.ErrDryRun) {
			t.Fatalf("want github.ErrDryRun, got %v", err)
		}
	}
	if writes != 0 {
		t.Fatalf("%d writes reached the server", writes)
	}
}

func TestHeadGreenNamedChecks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if regexp.MustCompile(`/status$`).MatchString(r.URL.Path) {
			_, _ = w.Write([]byte(`{"statuses":[{"context":"DCO","state":"success"},{"context":"tide","state":"pending"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"check_runs":[{"name":"gate","status":"completed","conclusion":"success"},
			{"name":"build","status":"completed","conclusion":"failure"},
			{"name":"gate","status":"completed","conclusion":"skipped"}]}`))
	}))
	defer srv.Close()
	g := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r"})
	ctx := context.Background()
	if ok, err := g.HeadGreen(ctx, "sha", []string{"gate", "DCO"}); err != nil || !ok {
		t.Fatalf("gate and DCO are green, unrelated failures must not matter: %v %v", ok, err)
	}
	if ok, _ := g.HeadGreen(ctx, "sha", []string{"gate", "build"}); ok {
		t.Fatal("a failing named check must block")
	}
	if ok, _ := g.HeadGreen(ctx, "sha", []string{"missing"}); ok {
		t.Fatal("an absent named check must block")
	}
}

func TestRateLimitWaitsForReset(t *testing.T) {
	var calls int
	reset := time.Now().Add(1 * time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix()+1, 10))
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"object":{"sha":"abc"}}`))
	}))
	defer srv.Close()
	g := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r"})
	ctx := context.Background()
	if _, err := g.BaseTip(ctx, "main"); err == nil {
		t.Fatal("first call is rate limited")
	}
	start := time.Now()
	if tip, err := g.BaseTip(ctx, "main"); err != nil || tip != "abc" {
		t.Fatalf("%q %v", tip, err)
	}
	if time.Since(start) < 500*time.Millisecond {
		t.Fatal("second call must wait for the reset instead of hitting the API")
	}
}

func TestRefStatusIgnoresCancelledDuplicate(t *testing.T) {
	runs := `[{"name":"ci-gate","status":"completed","conclusion":"success"},{"name":"ci-gate","status":"completed","conclusion":"cancelled"}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if regexp.MustCompile(`/status$`).MatchString(r.URL.Path) {
			_, _ = w.Write([]byte(`{"statuses":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"check_runs":` + runs + `}`))
	}))
	defer srv.Close()
	g := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r", RequiredChecks: []string{"ci-gate"}})
	ctx := context.Background()
	if st, err := g.RefStatus(ctx, "r", "sha"); err != nil || st.State != forge.Success {
		t.Fatalf("a superseded cancelled run must not fail the commit: %+v %v", st, err)
	}
	runs = `[{"name":"ci-gate","status":"completed","conclusion":"cancelled"}]`
	if st, _ := g.RefStatus(ctx, "r", "sha"); st.State != forge.Pending {
		t.Fatalf("only a cancelled run is no verdict: %+v", st)
	}
}

func TestRefStatusFailureInCancelledSuite(t *testing.T) {
	suiteConclusion := "cancelled"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/status"):
			_, _ = w.Write([]byte(`{"statuses":[]}`))
		case strings.HasSuffix(r.URL.Path, "/check-suites"):
			_, _ = w.Write([]byte(`{"check_suites":[{"id":1,"status":"completed","conclusion":"` + suiteConclusion + `"},{"id":2,"status":"completed","conclusion":"success"}]}`))
		default:
			_, _ = w.Write([]byte(`{"check_runs":[{"name":"ci-gate","status":"completed","conclusion":"failure","check_suite":{"id":1}}]}`))
		}
	}))
	defer srv.Close()
	g := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r", RequiredChecks: []string{"ci-gate"}})
	ctx := context.Background()
	if st, _ := g.RefStatus(ctx, "r", "sha"); st.State != forge.Pending {
		t.Fatalf("a failure inside a cancelled run is no verdict: %+v", st)
	}
	suiteConclusion = "failure"
	if st, _ := g.RefStatus(ctx, "r", "sha"); st.State != forge.Failure {
		t.Fatalf("a failure in a finished run is a failure: %+v", st)
	}
}

func TestListQueuedExcludesForwardMergeAndForks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pr := func(n int, ref, repo string) string {
			return `{"number":` + strconv.Itoa(n) + `,"head":{"sha":"s` + strconv.Itoa(n) + `","ref":"` + ref + `","repo":{"full_name":"` + repo + `"}},"labels":[{"name":"queue"}]}`
		}
		_, _ = w.Write([]byte("[" + strings.Join([]string{pr(1, "feat/a", "o/r"), pr(2, "sync/v5-to-v6", "o/r"),
			pr(3, "topup/x", "o/r"), pr(4, "feat/b", "evil/r")}, ",") + "]"))
	}))
	defer srv.Close()
	g := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r"})
	got, err := g.ListQueued(context.Background(), "main")
	if err != nil || len(got) != 1 || got[0].Number != 1 {
		t.Fatalf("only the same-repo non-forward-merge PR is admitted: %+v %v", got, err)
	}
	g = github.New(github.Config{BaseURL: srv.URL, Repo: "o/r", AllowForks: true, ExcludeBranchPrefixes: []string{}})
	if got, _ := g.ListQueued(context.Background(), "main"); len(got) != 4 {
		t.Fatalf("exclusions can be lifted: %+v", got)
	}
}

func TestSecondaryRateLimitWithoutHeadersBacksOff(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit."}`))
	}))
	defer srv.Close()
	g := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r"})
	_, _ = g.BaseTip(context.Background(), "main")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := g.BaseTip(ctx, "main"); err == nil || calls != 1 {
		t.Fatalf("must wait instead of retrying: calls=%d err=%v", calls, err)
	}
}
