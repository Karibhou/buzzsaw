package forgejo_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgejo"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgetest"
	"github.com/hivecommons/buzzsaw/internal/mergeq/restclient"
)

const (
	apiRoot       = "/api/v1/repos/o/r"
	firstScratch  = 10000
	labelQueue    = 1
	labelHold     = 3
	labelFailedID = 2
)

type scratchPR struct {
	head, base, title string
	done              bool // merged
	fork              bool // head repository is a fork, not o/r
}

// mock serves the Forgejo/Gitea API subset the adapter uses, backed by the fake git model.
type mock struct {
	f       *fake.Forge
	mu      sync.Mutex
	pulls   map[int]scratchPR
	nextPR  int
	labels  map[string]int
	nextLbl int
	tokens  []string
	// lagMerges makes the next merge calls answer 404, as a host does while a
	// just-created pull request is not yet visible to the merge endpoint.
	lagMerges int
	// lagForever makes every merge answer 404.
	lagForever bool
	// checkingMerges makes the next merge calls answer 405, as a host does
	// while it is still computing whether a just-created pull request merges.
	checkingMerges int
	// unnumbered makes the next creations succeed but answer 201 with a null
	// body, as the host does when it cannot serialise the new pull request.
	unnumbered int
	// dropCreates makes the next creations drop the connection after the pull
	// request exists, as a client timeout looks to the adapter.
	dropCreates int
	// conflictNoPR makes the next create answer 409 although no pull request
	// is open, and merges the member into the base in the fake model first:
	// the earlier pull request was merged, so the commit really is contained.
	conflictNoPR bool
	// conflictClosed makes the next create answer 409 with no open pull
	// request and the member NOT contained: the earlier one was closed
	// unmerged.
	conflictClosed bool
	merges         int // merge calls received
	lists          int // open pull request list calls received
}

func newMock(f *fake.Forge) *mock {
	return &mock{f: f, pulls: map[int]scratchPR{}, nextPR: firstScratch,
		labels: map[string]int{"queue": labelQueue, "hold": labelHold}, nextLbl: labelFailedID}
}

func (m *mock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens = append(m.tokens, r.Header.Get("Authorization"))
	re := func(p string) *regexp.Regexp { return regexp.MustCompile("^" + apiRoot + p + "$") }
	var (
		branch  = re(`/branches/(.+)`)
		pulls   = re(`/pulls`)
		merge   = re(`/pulls/(\d+)/merge`)
		status  = re(`/commits/([0-9a-f]+)/status`)
		cmts    = re(`/issues/(\d+)/comments`)
		issueLb = re(`/issues/(\d+)/labels`)
		issueLd = re(`/issues/(\d+)/labels/(\d+)`)
		labels  = re(`/labels`)
		compare = re(`/compare/(.+)\.\.\.([0-9a-f]+)`)
	)
	out := func(code int, v any) { forgetest.WriteJSON(w, code, v) }
	p := r.URL.Path
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	s := func(k string) string { v, _ := body[k].(string); return v }
	switch {
	case r.Method == "GET" && branch.MatchString(p):
		forgetest.ServeBranch(w, m.f, branch.FindStringSubmatch(p)[1])
	case r.Method == "GET" && compare.MatchString(p):
		sub := compare.FindStringSubmatch(p)
		tip, _ := m.f.RefSHA(sub[1])
		total := 1
		if m.f.Contains(tip, sub[2]) {
			total = 0
		}
		out(200, map[string]int{"total_commits": total})
	case r.Method == "GET" && p == apiRoot+"/branches":
		forgetest.ServeBranchList(w, m.f, "name")
	case r.Method == "POST" && p == apiRoot+"/branches":
		from := s("old_ref_name")
		if sha, ok := m.f.RefSHA(from); ok {
			from = sha
		}
		if !m.f.CreateRef(s("new_branch_name"), from) {
			out(409, map[string]string{"message": "branch already exists"})
			return
		}
		out(201, nil)
	case r.Method == "DELETE" && branch.MatchString(p):
		forgetest.ServeDeleteBranch(w, m.f, branch.FindStringSubmatch(p)[1])
	case r.Method == "POST" && pulls.MatchString(p):
		head, _ := m.f.RefSHA(s("head"))
		tip, _ := m.f.RefSHA(s("base"))
		if m.f.Contains(tip, head) {
			out(422, map[string]string{"message": "no changes between head and base"})
			return
		}
		if m.conflictNoPR {
			m.conflictNoPR = false
			// The earlier pull request was merged on the host, so the member
			// really is in the base: the fake model must agree, or compare
			// would not report containment.
			if sha, ok := m.f.RefSHA(s("head")); ok {
				_, _ = m.f.MergeInto(s("base"), sha)
			}
			out(409, map[string]string{"message": "pull request has merged"})
			return
		}
		if m.conflictClosed {
			m.conflictClosed = false
			out(409, map[string]string{"message": "pull request was closed"})
			return
		}
		for _, o := range m.pulls {
			if !o.done && o.head == s("head") && o.base == s("base") {
				out(409, map[string]string{"message": "pull request already exists for these targets"})
				return
			}
		}
		m.nextPR++
		m.pulls[m.nextPR] = scratchPR{head: s("head"), base: s("base"), title: s("title")}
		if m.unnumbered > 0 {
			m.unnumbered--
			out(201, nil)
			return
		}
		if m.dropCreates > 0 {
			m.dropCreates--
			panic(http.ErrAbortHandler) // the PR exists but the client never hears
		}
		out(201, map[string]int{"number": m.nextPR})
	case r.Method == "POST" && merge.MatchString(p):
		m.merges++
		if m.lagForever {
			out(404, map[string]string{"message": "pull request does not exist"})
			return
		}
		if m.lagMerges > 0 {
			m.lagMerges--
			out(404, map[string]string{"message": "pull request does not exist"})
			return
		}
		if m.checkingMerges > 0 {
			m.checkingMerges--
			out(405, map[string]string{"message": "Please try again later"})
			return
		}
		n, _ := strconv.Atoi(merge.FindStringSubmatch(p)[1])
		pr, ok := m.pulls[n]
		if !ok || pr.done {
			out(404, map[string]string{"message": "pull request does not exist"})
			return
		}
		head, _ := m.f.RefSHA(pr.head)
		var err error
		switch s("Do") {
		case "fast-forward-only":
			err = m.f.FastForward(context.Background(), pr.base, head)
		default:
			_, ok := m.f.MergeInto(pr.base, head)
			if !ok {
				err = http.ErrAbortHandler
			}
		}
		if err != nil {
			out(405, map[string]string{"message": "not mergeable"})
			return
		}
		out(200, nil)
		pr.done = true
		m.pulls[n] = pr
	case r.Method == "GET" && pulls.MatchString(p):
		m.lists++
		var list []map[string]any
		for _, st := range m.f.PRStates("main") {
			var ls []map[string]string
			for _, l := range []struct {
				on   bool
				name string
			}{{st.Queued, "queue"}, {st.Failed, "queue/failed"}, {st.Hold, "hold"}, {st.Priority > 0, "queue/hotfix"}} {
				if l.on {
					ls = append(ls, map[string]string{"name": l.name})
				}
			}
			list = append(list, map[string]any{"number": st.Number, "title": "change", "head": map[string]string{"sha": st.Head},
				"base": map[string]string{"ref": "main"}, "labels": ls})
		}
		for n, sp := range m.pulls {
			if sp.done {
				continue
			}
			sha, _ := m.f.RefSHA(sp.head)
			repo := "o/r"
			if sp.fork {
				repo = "somebody/fork"
			}
			list = append(list, map[string]any{"number": n, "title": sp.title,
				"head": map[string]any{"sha": sha, "ref": sp.head, "repo": map[string]string{"full_name": repo}},
				"base": map[string]string{"ref": sp.base}})
		}
		out(200, list)
	case status.MatchString(p):
		st := m.f.StatusOf(status.FindStringSubmatch(p)[1])
		state := map[int]string{0: "pending", 1: "success", 2: "failure"}[int(st.State)]
		out(200, map[string]any{"statuses": []map[string]string{{"context": "ci", "status": state}}})
	case r.Method == "POST" && cmts.MatchString(p):
		n, _ := strconv.Atoi(cmts.FindStringSubmatch(p)[1])
		_ = m.f.Comment(context.Background(), n, s("body"))
		out(201, nil)
	case r.Method == "GET" && labels.MatchString(p):
		var ls []map[string]any
		for n, id := range m.labels {
			ls = append(ls, map[string]any{"id": id, "name": n})
		}
		out(200, ls)
	case r.Method == "POST" && labels.MatchString(p):
		m.nextLbl++
		m.labels[s("name")] = labelFailedID
		out(201, map[string]int{"id": labelFailedID})
	case r.Method == "POST" && issueLb.MatchString(p):
		n, _ := strconv.Atoi(issueLb.FindStringSubmatch(p)[1])
		m.f.MarkFailed(n)
		out(200, nil)
	case r.Method == "DELETE" && issueLd.MatchString(p):
		n, _ := strconv.Atoi(issueLd.FindStringSubmatch(p)[1])
		m.f.SetQueued(n, false)
		out(204, nil)
	default:
		out(404, map[string]string{"message": r.Method + " " + p})
	}
}

type env struct {
	f   *fake.Forge
	m   *mock
	fj  *forgejo.Forge
	now *time.Time
	srv *httptest.Server
}

func newEnv(t *testing.T, kind string) env {
	now := time.Unix(0, 0)
	f := fake.New("main", func() time.Time { return now }, 12*time.Minute)
	m := newMock(f)
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return env{f, m, forgejo.New(forgejo.Config{Kind: kind, BaseURL: srv.URL + "/api/v1", Repo: "o/r", Token: "tok",
		RetryPause: time.Millisecond}), &now, srv}
}

func harness(e env) forgetest.Harness { return forgetest.FakeHarness(e.f, e.fj, e.now) }

func TestForgejoConforms(t *testing.T) {
	forgetest.Run(t, func(t *testing.T) forgetest.Harness { return harness(newEnv(t, "forgejo")) })
}

func TestGiteaConformsAndSendsToken(t *testing.T) {
	var e env
	forgetest.Run(t, func(t *testing.T) forgetest.Harness { e = newEnv(t, "gitea"); return harness(e) })
	if e.fj.Kind() != "gitea" {
		t.Fatal("kind not reported")
	}
	if len(e.m.tokens) == 0 || e.m.tokens[0] != "token tok" {
		t.Fatalf("token header = %v", e.m.tokens)
	}
}

func TestMergeRetriesWhileThePullRequestIsNotYetVisible(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	e.m.lagMerges = 3
	if _, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/lag", tip, prs); err != nil {
		t.Fatalf("404 from a lagging merge endpoint must be retried: %v", err)
	}
	if st := e.fj.RetryStats(); st.NotFoundRetries != 3 || st.NotFoundExhausted != 0 {
		t.Fatalf("stats = %+v, want 3 retries and none exhausted", st)
	}
}

func TestMergeRetriesWhileTheHostIsStillCheckingMergeability(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	e.m.checkingMerges = 2
	if _, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/check", tip, prs); err != nil {
		t.Fatalf("405 while the host checks mergeability must be retried, not reported as a conflict: %v", err)
	}
	if e.m.merges != 3 {
		t.Fatalf("merge calls = %d, want 3", e.m.merges)
	}
}

func TestMergeThatStaysNotFoundFailsAfterBoundedRetries(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	e.m.lagForever = true
	_, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/gone", tip, prs)
	if restclient.Status(err) != http.StatusNotFound {
		t.Fatalf("want the 404 after the retries, got %v", err)
	}
	if want := forgejo.MergeRetries + 1; e.m.merges != want {
		t.Fatalf("merge calls = %d, want %d", e.m.merges, want)
	}
	if st := e.fj.RetryStats(); st.NotFoundRetries != forgejo.MergeRetries || st.NotFoundExhausted != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestCreateThatNeverAnswersIsNotMergedAsPullRequestZero(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	scratch := "buzzsaw/scratch/" + prs[0].HeadSHA[:12] + "-merge"
	e.m.dropCreates = 1
	sha, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/drop", tip, prs)
	if err != nil || !e.f.Contains(sha, prs[0].HeadSHA) {
		t.Fatalf("a lost create must be retried in place, not fail the batch: %v", err)
	}
	if e.m.merges != 1 {
		t.Fatalf("merge calls = %d, want 1: only the reused pull request, never one with an unknown number (404 GetPullRequestByIndex in #90)", e.m.merges)
	}
	if st := e.fj.RetryStats(); st.Reused != 1 || st.NotFoundRetries != 0 {
		t.Fatalf("stats = %+v", st)
	}
	if _, ok := e.f.RefSHA(scratch); ok {
		t.Fatal("the scratch branch should be cleaned up after the merge")
	}
}

func TestMemberCreateTimeoutIsRetriedInPlace(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	h.AddQueuedPR(2, map[string]string{"b": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	e.m.dropCreates = 1
	sha, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/inplace", tip, prs)
	if err != nil {
		t.Fatalf("one lost create must not fail the batch: %v", err)
	}
	for _, p := range prs {
		if !e.f.Contains(sha, p.HeadSHA) {
			t.Fatalf("member %d missing from the temp ref", p.Number)
		}
	}
}

func TestCreateAnsweredWithoutANumberIsRecoveredByLookup(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	e.m.unnumbered = 1
	sha, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/null", tip, prs)
	if err != nil {
		t.Fatalf("a created pull request without a number must be found and merged: %v", err)
	}
	if !e.f.Contains(sha, prs[0].HeadSHA) {
		t.Fatal("member not merged into the temporary branch")
	}
	if st := e.fj.RetryStats(); st.Unnumbered != 1 || st.NotFoundRetries != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestListCacheSharesOneOpenListBetweenCallers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ttl   time.Duration
		lists int
	}{{"off lists every call", 0, 3}, {"on lists once", time.Hour, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "forgejo")
			e.fj = forgejo.New(forgejo.Config{BaseURL: e.srv.URL + "/api/v1", Repo: "o/r", Token: "tok", ListCacheTTL: tc.ttl})
			h := harness(e)
			h.AddQueuedPR(1, map[string]string{"a": "1"})
			for range 3 {
				prs, err := e.fj.ListQueued(context.Background(), "main")
				if err != nil || len(prs) != 1 {
					t.Fatalf("ListQueued = %v, %v", prs, err)
				}
			}
			if e.m.lists != tc.lists {
				t.Fatalf("list calls = %d, want %d", e.m.lists, tc.lists)
			}
		})
	}
}

func TestExistingOpenScratchPullRequestIsMergedNotSkipped(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	scratch := "buzzsaw/scratch/" + prs[0].HeadSHA[:12] + "-merge"
	e.m.pulls[1] = scratchPR{head: scratch, base: "buzzsaw/queue/dup", title: "buzzsaw: left by a timed out attempt"}
	sha, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/dup", tip, prs)
	if err != nil {
		t.Fatal(err)
	}
	if !e.f.Contains(sha, prs[0].HeadSHA) {
		t.Fatal("409 on create was taken for already contained: the member is missing from the temporary branch")
	}
	if st := e.fj.RetryStats(); st.Reused != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestConflictWithNoOpenPullRequestMeansNothingToMerge(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	scratch := "buzzsaw/scratch/" + prs[0].HeadSHA[:12] + "-merge"
	e.m.pulls[1] = scratchPR{head: scratch, base: "buzzsaw/queue/m", title: "buzzsaw: merged", done: true}
	e.m.conflictNoPR = true
	start := time.Now()
	sha, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/m", tip, prs)
	if err != nil {
		t.Fatalf("a merged pull request is not an error: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("lookup of a pull request that is not open must be bounded")
	}
	if !e.f.Contains(sha, prs[0].HeadSHA) {
		t.Fatal("the merged member must be in the temporary branch")
	}
	if e.m.merges != 0 {
		t.Fatalf("merge calls = %d, want 0: a contained member needs no pull request", e.m.merges)
	}
}

func TestConflictClosedScratchPullRequestIsNotTreatedAsContained(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	scratch := "buzzsaw/scratch/" + prs[0].HeadSHA[:12] + "-merge"
	e.m.pulls[1] = scratchPR{head: scratch, base: "buzzsaw/queue/c", title: "buzzsaw: closed unmerged", done: true}
	e.m.conflictClosed = true
	_, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/c", tip, prs)
	if err == nil {
		t.Fatal("409 with no open pull request and the member not contained must not be treated as already contained")
	}
	if e.m.merges != 0 {
		t.Fatalf("merge calls = %d, want 0: nothing may be merged on the word of a failed lookup", e.m.merges)
	}
}

func TestForkScratchPullRequestIsNotMatched(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	scratch := "buzzsaw/scratch/" + prs[0].HeadSHA[:12] + "-merge"
	e.m.pulls[1] = scratchPR{head: scratch, base: "buzzsaw/queue/f", title: "buzzsaw: same ref name from a fork", fork: true}
	_, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/f", tip, prs)
	if err == nil {
		t.Fatal("a fork pull request with the scratch ref name must not be merged as ours")
	}
	if e.m.merges != 0 {
		t.Fatalf("merge calls = %d, want 0: the fork pull request must not be merged", e.m.merges)
	}
}

func TestScratchBranchesAreCleanedUp(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	sha, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/t", tip, prs)
	if err != nil {
		t.Fatal(err)
	}
	h.FinishCI()
	if err := e.fj.FastForward(context.Background(), "main", sha); err != nil {
		t.Fatal(err)
	}
	for _, r := range e.f.Refs() {
		if strings.HasPrefix(r, "buzzsaw/scratch/") {
			t.Fatalf("scratch ref leaked: %s", r)
		}
	}
	var _ forge.Forge = e.fj
}
