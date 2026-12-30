package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgetest"
	"github.com/hivecommons/buzzsaw/internal/mergeq/github"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
)

const repoPath = "/api/v3/repos/o/r"

// pagedStatus is a combined commit status a host mock serves in pages: the
// state GitHub rolled up over every context, and the contexts themselves.
type pagedStatus struct {
	combined string
	statuses []map[string]string
}

// mock serves the GitHub REST subset the adapter uses, backed by the fake git model.
type mock struct {
	f  *fake.Forge
	mu sync.Mutex
	// statusPages replaces the model's single status for a commit with a
	// listing the host serves in pages: a full page of green contexts, then
	// one failing context, with the combined state rolled up over all of
	// them, so only a caller that reads to the end of the listing sees the
	// failure.
	statusPages map[string]pagedStatus
	// protected makes every ref update answer 422, as branch protection does.
	protected bool
	// failDeletes makes every branch delete answer 500, as a host that cannot
	// reach its ref store does.
	failDeletes bool
	// failMerges makes every merge answer 500.
	failMerges bool
}

// failStatusPastPageOne makes the host serve the commit's status listing in
// pages: one full page of green contexts (the adapter's page size) and a
// failing context on the next page, with the combined state rolled up over
// all of them, so a caller that reads only the first page rules the commit
// green.
func (m *mock) failStatusPastPageOne(sha string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.statusPages == nil {
		m.statusPages = map[string]pagedStatus{}
	}
	statuses := make([]map[string]string, 0, github.PerPage+1)
	for i := range github.PerPage {
		statuses = append(statuses, map[string]string{"context": fmt.Sprintf("green-%03d", i), "state": "success"})
	}
	statuses = append(statuses, map[string]string{"context": "late-fail", "state": "failure"})
	m.statusPages[sha] = pagedStatus{combined: "failure", statuses: statuses}
}

func (m *mock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.f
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
	)
	out := func(w http.ResponseWriter, code int, v any) {
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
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
		if m.protected {
			out(w, 422, map[string]string{"message": "Protected branch update failed"})
			return
		}
		if err := f.FastForward(context.Background(), refMut.FindStringSubmatch(p)[1], s("sha")); err != nil {
			out(w, 422, map[string]string{"message": "Update is not a fast forward"})
			return
		}
		out(w, 200, nil)
	case r.Method == "DELETE" && refMut.MatchString(p):
		if m.failDeletes {
			out(w, 500, map[string]string{"message": "delete failed"})
			return
		}
		_ = f.DeleteRef(context.Background(), refMut.FindStringSubmatch(p)[1])
		out(w, 204, nil)
	case r.Method == "POST" && merges.MatchString(p):
		if m.failMerges {
			out(w, 500, map[string]string{"message": "merge failed"})
			return
		}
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
		sha := status.FindStringSubmatch(p)[1]
		if ps, ok := m.statusPages[sha]; ok {
			lo, hi := pageOf(r, len(ps.statuses))
			out(w, 200, map[string]any{"state": ps.combined, "total_count": len(ps.statuses), "statuses": ps.statuses[lo:hi]})
			return
		}
		st := f.StatusOf(sha)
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
}

type env struct {
	f   *fake.Forge
	mk  *mock
	gh  *github.Forge
	now *time.Time
}

func newEnv(t *testing.T) env {
	now := time.Unix(0, 0)
	f := fake.New("main", func() time.Time { return now }, 12*time.Minute)
	mk := &mock{f: f}
	srv := httptest.NewServer(mk)
	t.Cleanup(srv.Close)
	// A GHE-style base URL proves the adapter is not hard-wired to api.github.com.
	gh := github.New(github.Config{BaseURL: srv.URL + "/api/v3", Repo: "o/r", Token: "t", PriorityLabels: map[string]int{"queue/hotfix": 100}})
	return env{f, mk, gh, &now}
}

func TestGitHubAdapterConforms(t *testing.T) {
	forgetest.Run(t, func(t *testing.T) forgetest.Harness {
		e := newEnv(t)
		h := forgetest.FakeHarness(e.f, e.gh, e.now)
		h.FailStatusPastPageOne = e.mk.failStatusPastPageOne
		h.RefuseLanding = func() { e.mk.protected = true }
		return h
	})
}

// A temp ref delete that fails while rolling back a failed batch build must
// be counted and logged, not dropped: the ref stays on the host, and silence
// would hide the leak (#480).
func TestFailedRollbackDeleteIsCountedAndLogged(t *testing.T) {
	cases := []struct {
		name     string
		conflict bool // the batch fails on a member conflict, not a merge error
	}{
		{name: "conflict rollback", conflict: true},
		{name: "merge error rollback"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(0, 0)
			f := fake.New("main", func() time.Time { return now }, 12*time.Minute)
			mk := &mock{f: f, failDeletes: true, failMerges: !tc.conflict}
			srv := httptest.NewServer(mk)
			t.Cleanup(srv.Close)
			var logs []string
			gh := github.New(github.Config{BaseURL: srv.URL + "/api/v3", Repo: "o/r", Token: "t",
				Log: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }})
			h1 := f.AddPR(1, "main", map[string]string{"x": "one"}, 0)
			h2 := f.AddPR(2, "main", map[string]string{"x": "two"}, 0)
			tip, _ := gh.BaseTip(context.Background(), "main")
			members := []forge.PR{{Number: 1, HeadSHA: h1}}
			if tc.conflict {
				members = append(members, forge.PR{Number: 2, HeadSHA: h2})
			}
			_, err := gh.CreateTempRef(context.Background(), "buzzsaw/queue/t", tip, members)
			var ce *forge.ConflictError
			if tc.conflict {
				if !errors.As(err, &ce) || ce.PR != 2 {
					t.Fatalf("want a conflict naming PR 2, got %v", err)
				}
			} else if err == nil {
				t.Fatal("want the merge error to stand")
			}
			if st := gh.RetryStats(); st.CleanupErrors != 1 {
				t.Fatalf("cleanup errors = %d, want 1", st.CleanupErrors)
			}
			want := "deleting temp ref buzzsaw/queue/t"
			if !strings.Contains(strings.Join(logs, "\n"), want) {
				t.Fatalf("the failed rollback delete must be logged naming the ref, got:\n%s", strings.Join(logs, "\n"))
			}
		})
	}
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

func TestFastForwardRefusal(t *testing.T) {
	for _, tc := range []struct {
		message string
		moved   bool
	}{
		{"Update is not a fast forward", true},
		{"Update is not a Fast Forward", true},
		{"Protected branch update failed", false},
		{"Repository rule violations found", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": tc.message})
		}))
		err := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r"}).FastForward(context.Background(), "main", "x")
		srv.Close()
		if err == nil || errors.Is(err, forge.ErrBaseMoved) != tc.moved {
			t.Errorf("%q: got %v, want base moved %v", tc.message, err, tc.moved)
		}
	}
}

// TestRefPathsEscapeNames pins that the branch and prefix names the adapter
// splices into ref endpoint paths are escaped per segment: metacharacters in
// a caller's value must stay inside the path instead of opening a query
// string or fragment, and the slashes of a nested branch name (fix/123-thing)
// must stay literal, as the API addresses them as path segments.
func TestRefPathsEscapeNames(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.EscapedPath())
		w.WriteHeader(http.StatusOK)
		if strings.Contains(r.URL.Path, "matching-refs") {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`{"object":{"sha":"abc"}}`))
	}))
	defer srv.Close()
	g := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r"})
	ctx := context.Background()
	if tip, err := g.BaseTip(ctx, "fix/520-x?retry"); err != nil || tip != "abc" {
		t.Fatalf("BaseTip: %q %v", tip, err)
	}
	_ = g.FastForward(ctx, "a b#c", "sha")
	_ = g.DeleteRef(ctx, "t1/x")
	if refs, err := g.ListRefs(ctx, "queue/"); err != nil || len(refs) != 0 {
		t.Fatalf("ListRefs: %v %v", refs, err)
	}
	want := []string{
		"GET /repos/o/r/git/ref/heads/fix/520-x%3Fretry",
		"PATCH /repos/o/r/git/refs/heads/a%20b%23c",
		"DELETE /repos/o/r/git/refs/heads/t1/x",
		"GET /repos/o/r/git/matching-refs/heads/queue/",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("requests = %v, want %v", got, want)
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

// A named check past the first status page or past the fifth check-run page
// still decides the gate.
func TestHeadGreenReadsEveryPage(t *testing.T) {
	const fullPage, lastRunPage = 100, 6
	full := func(item string) string { return strings.Repeat(item+",", fullPage-1) + item }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if strings.HasSuffix(r.URL.Path, "/status") {
			if page <= 1 {
				_, _ = fmt.Fprintf(w, `{"statuses":[%s]}`, full(`{"context":"other","state":"success"}`))
				return
			}
			_, _ = w.Write([]byte(`{"statuses":[{"context":"DCO","state":"success"}]}`))
			return
		}
		if page < lastRunPage {
			_, _ = fmt.Fprintf(w, `{"check_runs":[%s]}`, full(`{"name":"gate","status":"completed","conclusion":"success"}`))
			return
		}
		_, _ = w.Write([]byte(`{"check_runs":[{"name":"gate","status":"completed","conclusion":"failure"}]}`))
	}))
	defer srv.Close()
	g := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r"})
	ctx := context.Background()
	if ok, err := g.HeadGreen(ctx, "sha", []string{"DCO"}); err != nil || !ok {
		t.Fatalf("a status on page two must be read: %v %v", ok, err)
	}
	if ok, err := g.HeadGreen(ctx, "sha", []string{"gate"}); err != nil || ok {
		t.Fatalf("a failing run past page five must block: %v %v", ok, err)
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

// A wait long enough to look like a stall is announced before it blocks, so
// an operator can tell a spent budget from an unreachable host; short waits
// are normal pacing and log nothing. The context cuts each wait short; the
// line, if any, is written when the wait begins.
func TestRateLimitWaitLogging(t *testing.T) {
	cases := []struct {
		name     string
		resetIn  time.Duration
		wantLine bool
	}{
		{name: "wait above threshold logs one line", resetIn: time.Minute, wantLine: true},
		{name: "short wait is normal pacing and logs nothing", resetIn: time.Second, wantLine: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var lines []string
			reset := time.Now().Add(tc.resetIn)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix()+1, 10))
				w.WriteHeader(http.StatusForbidden)
			}))
			defer srv.Close()
			g := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r", Log: func(format string, args ...any) {
				lines = append(lines, fmt.Sprintf(format, args...))
			}})
			if _, err := g.BaseTip(context.Background(), "main"); err == nil {
				t.Fatal("first call is rate limited")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			if _, err := g.BaseTip(ctx, "main"); err == nil {
				t.Fatal("second call must wait for the reset")
			}
			if !tc.wantLine {
				if len(lines) != 0 {
					t.Fatalf("short wait logged %q, want nothing", lines)
				}
				return
			}
			wantReset := time.Unix(reset.Unix()+1, 0).Add(2 * time.Second).Format(time.RFC3339)
			if len(lines) != 1 || !strings.Contains(lines[0], "rate budget spent") || !strings.Contains(lines[0], wantReset) {
				t.Fatalf("logged %q, want one line naming the wait and the reset at %s", lines, wantReset)
			}
		})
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

// pageOf slices a listing the way GitHub does: per_page and page query
// parameters, with GitHub's defaults (30 per page, page 1).
func pageOf(r *http.Request, items int) (lo, hi int) {
	return forgetest.SlicePage(r, "per_page", 30, items)
}

// TestRefStatusReadsEveryPage drives RefStatus against a server that pages
// its listings the way GitHub does. Page one is always green; the deciding
// signal sits on a later page or in the combined state, so a caller that
// reads only the first page would report Success for a red or unfinished
// commit.
func TestRefStatusReadsEveryPage(t *testing.T) {
	greenRuns := func(n int) []map[string]any { return forgetest.GreenCheckRuns("check", n) }
	greenStatuses := func(n int) []map[string]string { return forgetest.GreenStatuses("ctx", n) }
	completedSuites := func(n int) (out []map[string]any) {
		for i := 0; i < n; i++ {
			out = append(out, map[string]any{"id": i + 1, "status": "completed", "conclusion": "success"})
		}
		return out
	}
	cases := []struct {
		name        string
		statuses    []map[string]string
		combined    string
		runs        []map[string]any
		suites      []map[string]any
		endlessRuns bool
		required    []string
		want        forge.State
		wantDetail  string
		wantErr     bool
	}{
		{
			name:       "failing check run past page one",
			combined:   "success",
			runs:       append(greenRuns(100), map[string]any{"name": "late-fail", "status": "completed", "conclusion": "failure", "check_suite": map[string]any{"id": 1}}),
			suites:     []map[string]any{{"id": 1, "status": "completed", "conclusion": "failure"}},
			want:       forge.Failure,
			wantDetail: "late-fail failure",
		},
		{
			name:       "failing status context past page one",
			combined:   "failure",
			statuses:   append(greenStatuses(100), map[string]string{"context": "late-status", "state": "failure"}),
			want:       forge.Failure,
			wantDetail: "late-status failure",
		},
		{
			name:       "combined state failure over green pages",
			combined:   "failure",
			statuses:   greenStatuses(2),
			want:       forge.Failure,
			wantDetail: "combined commit status failure",
		},
		{
			name:     "required check green past page one",
			combined: "success",
			runs:     append(greenRuns(100), map[string]any{"name": "late-run", "status": "completed", "conclusion": "success"}),
			required: []string{"late-run"},
			want:     forge.Success,
		},
		{
			name:       "failing run in a suite past page one",
			combined:   "success",
			runs:       append(greenRuns(100), map[string]any{"name": "late-fail", "status": "completed", "conclusion": "failure", "check_suite": map[string]any{"id": 999}}),
			suites:     append(completedSuites(100), map[string]any{"id": 999, "status": "completed", "conclusion": "failure"}),
			want:       forge.Failure,
			wantDetail: "late-fail failure",
		},
		{
			name:        "check-run listing past the page cap",
			combined:    "success",
			endlessRuns: true,
			wantErr:     true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				enc := json.NewEncoder(w)
				switch {
				case strings.HasSuffix(r.URL.Path, "/status"):
					lo, hi := pageOf(r, len(tc.statuses))
					_ = enc.Encode(map[string]any{"state": tc.combined, "total_count": len(tc.statuses), "statuses": tc.statuses[lo:hi]})
				case strings.HasSuffix(r.URL.Path, "/check-suites"):
					lo, hi := pageOf(r, len(tc.suites))
					_ = enc.Encode(map[string]any{"check_suites": tc.suites[lo:hi]})
				default:
					if tc.endlessRuns {
						_ = enc.Encode(map[string]any{"total_count": 10000, "check_runs": greenRuns(100)})
						return
					}
					lo, hi := pageOf(r, len(tc.runs))
					_ = enc.Encode(map[string]any{"total_count": len(tc.runs), "check_runs": tc.runs[lo:hi]})
				}
			}))
			defer srv.Close()
			g := github.New(github.Config{BaseURL: srv.URL, Repo: "o/r", RequiredChecks: tc.required})
			st, err := g.RefStatus(context.Background(), "r", "deadbee")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want an error when the listing cannot be read in full, got %+v", st)
				}
				if st.State == forge.Success {
					t.Fatal("an unreadable listing must never pass for Success")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if st.State != tc.want {
				t.Fatalf("state %v, want %v", st.State, tc.want)
			}
			if st.Detail != tc.wantDetail {
				t.Fatalf("detail %q, want %q", st.Detail, tc.wantDetail)
			}
		})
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

// prJSON renders one open pull request carrying labels.
func prJSON(n int, labels ...string) string {
	ls := make([]string, len(labels))
	for i, l := range labels {
		ls[i] = `{"name":"` + l + `"}`
	}
	return `{"number":` + strconv.Itoa(n) + `,"head":{"sha":"s` + strconv.Itoa(n) +
		`","ref":"feat/x","repo":{"full_name":"o/r"}},"labels":[` + strings.Join(ls, ",") + `]}`
}

// TestListQueuedAdmitAnyLabels pins the AdmitAnyLabels config: any one of the
// labels admits and replaces QueueLabel, AdmitLabels still replaces both, and
// the failed label still rejects. These are the semantics policy.Labels.Evaluate
// already gives the Forgejo, Gitea and GitLab adapters, which the hive label
// profile (issue #382) relies on.
func TestListQueuedAdmitAnyLabels(t *testing.T) {
	cases := []struct {
		name   string
		config github.Config
		prs    []string
		want   []int
	}{
		{
			name:   "any one admit label admits, the queue label alone does not",
			config: github.Config{AdmitAnyLabels: []string{policy.HiveActionableLabel, policy.HiveClaimedLabel}},
			prs:    []string{prJSON(1, policy.HiveActionableLabel), prJSON(2, policy.HiveClaimedLabel), prJSON(3, "queue")},
			want:   []int{1, 2},
		},
		{
			name:   "the failed label still rejects",
			config: github.Config{AdmitAnyLabels: []string{policy.HiveActionableLabel}},
			prs:    []string{prJSON(1, policy.HiveActionableLabel, "queue/failed")},
			want:   nil,
		},
		{
			name:   "admit labels replace admit any",
			config: github.Config{AdmitAnyLabels: []string{policy.HiveActionableLabel}, AdmitLabels: []string{"lgtm", "approved"}},
			prs:    []string{prJSON(1, policy.HiveActionableLabel), prJSON(2, "lgtm", "approved")},
			want:   []int{2},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("[" + strings.Join(tc.prs, ",") + "]"))
			}))
			defer srv.Close()
			tc.config.BaseURL = srv.URL
			tc.config.Repo = "o/r"
			got, err := github.New(tc.config).ListQueued(context.Background(), "main")
			if err != nil {
				t.Fatal(err)
			}
			nums := make([]int, len(got))
			for i, p := range got {
				nums[i] = p.Number
			}
			if !slices.Equal(nums, tc.want) {
				t.Errorf("admitted %v, want %v", nums, tc.want)
			}
		})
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
