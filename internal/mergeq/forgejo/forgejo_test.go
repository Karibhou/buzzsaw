package forgejo_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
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
	closed            bool // closed unmerged, as a host closes a deleted branch's pull requests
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
	// closeCreates makes the next creations close the pull request right
	// after answering, as a host's queued branch-deletion event closes the
	// pull requests of a re-created branch of the same name: the create
	// answers 201, then every merge of the closed pull request answers 404.
	closeCreates int
	// conflictNoPR makes the next create answer 409 although no pull request
	// is open, and merges the member into the base in the fake model first:
	// the earlier pull request was merged, so the commit really is contained.
	conflictNoPR bool
	// conflictClosed makes the next create answer 409 with no open pull
	// request and the member NOT contained: the earlier one was closed
	// unmerged.
	conflictClosed bool
	// neverChecks makes every merge answer 405 and every pull request read
	// report mergeability as still being computed, as an overloaded host does
	// past the adapter's retry budget.
	neverChecks bool
	// refusesMergeable makes every merge answer 405 while every pull request
	// read reports the host's real verdict, as a host does for a refusal that
	// is not about mergeability (branch protection, required approvals).
	refusesMergeable bool
	merges           int // merge calls received
	lists            int // open pull request list calls received
	// statusPages replaces the model's single status for a commit with a
	// listing the host serves in pages: a full page of green contexts, then
	// one failing context, so only a caller that reads past page one sees it.
	statusPages map[string][]map[string]string
	// failDeletes makes every branch delete answer 500, as a host that cannot
	// reach its ref store does.
	failDeletes bool
}

func newMock(f *fake.Forge) *mock {
	return &mock{f: f, pulls: map[int]scratchPR{}, nextPR: firstScratch,
		labels: map[string]int{"queue": labelQueue, "hold": labelHold}, nextLbl: labelFailedID}
}

// failStatusPastPageOne makes the host serve the commit's status listing in
// pages: one full page of green contexts (the adapter's page size, which
// matches the host's default) and a failing context on the next page, so a
// caller that reads only the first page rules the commit green.
func (m *mock) failStatusPastPageOne(sha string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.statusPages == nil {
		m.statusPages = map[string][]map[string]string{}
	}
	listing := make([]map[string]string, 0, 51)
	for i := range forgejo.PageSize {
		listing = append(listing, map[string]string{"context": fmt.Sprintf("green-%03d", i), "status": "success"})
	}
	listing = append(listing, map[string]string{"context": "late-fail", "status": "failure"})
	m.statusPages[sha] = listing
}

func (m *mock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens = append(m.tokens, r.Header.Get("Authorization"))
	re := func(p string) *regexp.Regexp { return regexp.MustCompile("^" + apiRoot + p + "$") }
	var (
		branch  = re(`/branches/(.+)`)
		pulls   = re(`/pulls`)
		pull    = re(`/pulls/(\d+)`)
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
		tip, ok := m.f.RefSHA(sub[1])
		if !ok {
			tip = sub[1] // a commit, not a branch
		}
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
		if m.failDeletes {
			out(500, map[string]string{"message": "delete failed"})
			return
		}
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
			if !o.done && !o.closed && o.head == s("head") && o.base == s("base") {
				out(409, map[string]string{"message": "pull request already exists for these targets"})
				return
			}
		}
		m.nextPR++
		m.pulls[m.nextPR] = scratchPR{head: s("head"), base: s("base"), title: s("title")}
		if m.closeCreates > 0 {
			m.closeCreates--
			pr := m.pulls[m.nextPR]
			pr.closed = true
			m.pulls[m.nextPR] = pr
		}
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
		if m.neverChecks || m.refusesMergeable {
			out(405, map[string]string{"message": "Please try again later"})
			return
		}
		n, _ := strconv.Atoi(merge.FindStringSubmatch(p)[1])
		pr, ok := m.pulls[n]
		if !ok || pr.done || pr.closed {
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
			// A refused fast-forward is the host's divergence answer; a refused
			// merge is its not-mergeable answer.
			if s("Do") == "fast-forward-only" {
				out(500, map[string]string{"message": "Merge DivergingFastForwardOnly Error"})
			} else {
				out(405, map[string]string{"message": "not mergeable"})
			}
			return
		}
		out(200, nil)
		pr.done = true
		m.pulls[n] = pr
	case r.Method == "GET" && pull.MatchString(p):
		n, _ := strconv.Atoi(pull.FindStringSubmatch(p)[1])
		pr, ok := m.pulls[n]
		if !ok || pr.done {
			out(404, map[string]string{"message": "pull request does not exist"})
			return
		}
		var mergeable any // null while the host is still computing
		if !m.neverChecks {
			head, _ := m.f.RefSHA(pr.head)
			mergeable = m.f.CanMerge(pr.base, head)
		}
		if pr.closed {
			out(200, map[string]any{"number": n, "state": "closed", "merged": false, "mergeable": mergeable})
			return
		}
		out(200, map[string]any{"number": n, "mergeable": mergeable})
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
			if sp.done || sp.closed {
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
		sha := status.FindStringSubmatch(p)[1]
		if listing, ok := m.statusPages[sha]; ok {
			lo, hi := forgetest.SlicePage(r, "limit", 50, len(listing))
			out(200, map[string]any{"statuses": listing[lo:hi]})
			return
		}
		st := m.f.StatusOf(sha)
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

func harness(e env) forgetest.Harness {
	h := forgetest.FakeHarness(e.f, e.fj, e.now)
	h.FailStatusPastPageOne = e.m.failStatusPastPageOne
	h.RefuseLanding = func() { e.m.refusesMergeable = true }
	return h
}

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

// A temp ref delete that fails while rolling back a failed batch build must
// be counted, not dropped: the ref stays on the host, and silence would hide
// the leak (#480). Every staging failure path rolls the temp ref back: a
// stall, a conflict and an exhausted retry budget.
func TestFailedRollbackDeleteIsCounted(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(m *mock)
		conflict bool // the failure is a member conflict naming the PR
	}{
		{name: "stalled mergeability", setup: func(m *mock) { m.neverChecks = true }},
		{name: "conflict", setup: func(m *mock) {}, conflict: true},
		{name: "merge error", setup: func(m *mock) { m.lagForever = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "forgejo")
			e.m.failDeletes = true
			tc.setup(e.m)
			h1 := e.f.AddPR(1, "main", map[string]string{"x": "one"}, 0)
			h2 := e.f.AddPR(2, "main", map[string]string{"x": "two"}, 0)
			tip, _ := e.fj.BaseTip(context.Background(), "main")
			_, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/t", tip,
				[]forge.PR{{Number: 1, HeadSHA: h1}, {Number: 2, HeadSHA: h2}})
			if err == nil {
				t.Fatal("the failed build must still fail the staging")
			}
			var ce *forge.ConflictError
			if tc.conflict && (!errors.As(err, &ce) || ce.PR != 2) {
				t.Fatalf("want a conflict naming PR 2, got %v", err)
			}
			if st := e.fj.RetryStats(); st.CleanupErrors != 1 {
				t.Fatalf("cleanup errors = %d, want 1", st.CleanupErrors)
			}
		})
	}
}

// TestClosedScratchPullRequestIsReplaced reproduces the live Forgejo and Gitea
// race the conformance suite hit on the forge-live job: the host closes the
// pull requests of a deleted branch from a queue, after the delete itself
// answered and by branch name alone, so a scratch pull request opened into a
// re-created branch of the same name (the conflict cleanup deletes a temp
// ref, the retry re-creates it) is closed by the deletion event of the branch
// it replaced, and the merge of the dead pull request answers 404 forever.
// The adapter must replace the closed pull request with a fresh one.
func TestClosedScratchPullRequestIsReplaced(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	prs, _ := e.fj.ListQueued(context.Background(), "main")
	tip, _ := e.fj.BaseTip(context.Background(), "main")
	e.m.closeCreates = 1
	sha, err := e.fj.CreateTempRef(context.Background(), "buzzsaw/queue/raced", tip, prs)
	if err != nil {
		t.Fatalf("a scratch pull request closed under the merge must be replaced, not fail the batch: %v", err)
	}
	if !e.f.Contains(sha, prs[0].HeadSHA) {
		t.Fatal("the member must land through the replacement pull request")
	}
	if e.m.merges != 2 {
		t.Fatalf("merge calls = %d, want 2: the closed pull request, then its replacement", e.m.merges)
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

// queueOver drives a real mergeq.Queue over the adapter under test, on the
// mock host's clock.
func queueOver(e env) *mergeq.Queue {
	return mergeq.New(e.fj, mergeq.Config{Base: "main", Now: func() time.Time { return *e.now }, MaxWait: 0})
}

// TestStalledMergeabilityKeepsThePRAndLandsLater reproduces the stuck PR of
// the integration lane run (#102): a member merge whose 405 outlived the retry
// budget while the host was still computing mergeability was read as a
// conflict, and the queue ejected a good PR that then never landed.
func TestStalledMergeabilityKeepsThePRAndLandsLater(t *testing.T) {
	e := newEnv(t, "forgejo")
	e.m.neverChecks = true
	q := queueOver(e)
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	for range 3 {
		if err := q.Tick(context.Background()); err == nil {
			t.Fatal("a stalled host must surface the merge error, not swallow it")
		}
	}
	if st := e.f.PRStates("main"); len(st) != 1 || st[0].Failed {
		t.Fatalf("a stalled host must keep the good PR admitted, got %+v", st)
	}
	e.m.neverChecks = false
	for range 2 {
		if err := q.Tick(context.Background()); err != nil {
			t.Fatalf("recovered host: %v", err)
		}
	}
	if q.InFlight() != 1 {
		t.Fatalf("the recovered host must build the batch, inflight=%d", q.InFlight())
	}
	h.FinishCI()
	if err := q.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !h.Merged(1) {
		t.Fatal("the PR must land once the host recovers")
	}
}

// TestUnlandableBatchKeepsThePipeline: a landing the host does not accept while
// the base is unmoved must cost neither the tested batch nor the pipeline. The
// stalled host reproduces the raised lane invalidations of the same run: a
// landing whose 405 outlived the retry budget was read as a moved base, and the
// queue dropped and rebuilt a pipeline the host still held. The refusing host
// (branch protection) did the same once the bounded retries were spent.
func TestUnlandableBatchKeepsThePipeline(t *testing.T) {
	for _, tc := range []struct {
		name  string
		set   func(m *mock, on bool)
		ticks int
	}{
		{"stalled mergeability", func(m *mock, on bool) { m.neverChecks = on }, 1},
		{"permanent refusal", func(m *mock, on bool) { m.refusesMergeable = on }, 2 * (forgejo.RefusedMergeableRounds + 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "forgejo")
			q := queueOver(e)
			h := harness(e)
			h.AddQueuedPR(1, map[string]string{"a": "1"})
			if err := q.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if s := q.Stats(); s.BatchesBuilt != 1 || q.InFlight() != 1 {
				t.Fatalf("want one batch in flight, got %+v inflight=%d", s, q.InFlight())
			}
			h.FinishCI()
			tc.set(e.m, true)
			for i := range tc.ticks {
				if err := q.Tick(context.Background()); err == nil {
					t.Fatalf("tick %d: the landing must surface the merge error, not swallow it", i+1)
				}
			}
			if s := q.Stats(); s.Invalidations != 0 || s.BaseMovedCount != 0 || s.BatchesBuilt != 1 {
				t.Fatalf("the landing must not drop the pipeline: %+v", s)
			}
			tc.set(e.m, false)
			if err := q.Tick(context.Background()); err != nil {
				t.Fatalf("recovered host: %v", err)
			}
			if !h.Merged(1) {
				t.Fatal("the batch must land once the host recovers")
			}
			if s := q.Stats(); s.BatchesBuilt != 1 || s.Invalidations != 0 {
				t.Fatalf("landing late must reuse the tested batch: %+v", s)
			}
		})
	}
}

// TestStalledMergeabilityRebuildsEveryMember shows what a stall costs a batch
// of several members: the attempt's temp ref and its scratch pull requests are
// dropped, and the next attempt merges every member again into a new temp ref.
// No member is ejected and all of them land once the host recovers.
func TestStalledMergeabilityRebuildsEveryMember(t *testing.T) {
	e := newEnv(t, "forgejo")
	q := queueOver(e)
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	h.AddQueuedPR(2, map[string]string{"b": "2"})
	e.m.neverChecks = true
	if err := q.Tick(context.Background()); err == nil {
		t.Fatal("a stalled host must surface the merge error, not swallow it")
	}
	if q.InFlight() != 0 {
		t.Fatalf("a stalled build must not count as in flight, inflight=%d", q.InFlight())
	}
	for _, n := range []int{1, 2} {
		if e.f.Failed(n) {
			t.Fatalf("a stalled host must keep #%d admitted", n)
		}
	}
	e.m.neverChecks = false
	merges := e.m.merges
	if err := q.Tick(context.Background()); err != nil {
		t.Fatalf("recovered host: %v", err)
	}
	if got := e.m.merges - merges; got != 2 {
		t.Fatalf("the rebuild must merge both members again, got %d merge calls", got)
	}
	h.FinishCI()
	if err := q.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !h.Merged(1) || !h.Merged(2) {
		t.Fatal("both members must land once the host recovers")
	}
}

// TestRefusedMergeablePRIsEjectedAfterBoundedRetries: a host that refuses
// every merge with 405 while reporting the pull request mergeable (branch
// protection, required approvals) must not keep the queue retrying forever.
// After refusedMergeableRounds attempts the refusal is read as final again.
func TestRefusedMergeablePRIsEjectedAfterBoundedRetries(t *testing.T) {
	e := newEnv(t, "forgejo")
	e.m.refusesMergeable = true
	q := queueOver(e)
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	for i := range forgejo.RefusedMergeableRounds {
		if err := q.Tick(context.Background()); err == nil {
			t.Fatalf("attempt %d: a refused mergeable PR must surface the error while retried", i+1)
		}
		if e.f.Failed(1) {
			t.Fatalf("attempt %d: ejected before the retries were spent", i+1)
		}
	}
	if err := q.Tick(context.Background()); err != nil {
		t.Fatalf("the final refusal must eject, not error: %v", err)
	}
	if !e.f.Failed(1) {
		t.Fatal("a refusal that outlives the bounded retries must eject the PR")
	}
}

// TestRefusedMergeableLandingIsBaseMovedOnlyWhenItMoved is the landing side: a
// fast-forward refused with 405 while the pull request reads mergeable is
// retried a bounded number of times, then the base's ancestry decides. The base
// moves before the first landing, so comparing its tip around the merge call
// would not notice.
func TestRefusedMergeableLandingIsBaseMovedOnlyWhenItMoved(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("moved=%v", moved), func(t *testing.T) {
			e := newEnv(t, "forgejo")
			h := harness(e)
			ctx := context.Background()
			head := h.AddQueuedPR(1, map[string]string{"a": "1"})
			base, err := e.fj.BaseTip(ctx, "main")
			if err != nil {
				t.Fatal(err)
			}
			sha, err := e.fj.CreateTempRef(ctx, "buzzsaw/tmp/x", base, []forge.PR{{Number: 1, HeadSHA: head}})
			if err != nil {
				t.Fatal(err)
			}
			if moved {
				h.ExternalPush(map[string]string{"ext": "1"})
			}
			h.RefuseLanding()
			for i := range forgejo.RefusedMergeableRounds {
				if err := e.fj.FastForward(ctx, "main", sha); err == nil || errors.Is(err, forge.ErrBaseMoved) {
					t.Fatalf("attempt %d: want a retryable error, got %v", i+1, err)
				}
			}
			if err := e.fj.FastForward(ctx, "main", sha); err == nil || errors.Is(err, forge.ErrBaseMoved) != moved {
				t.Fatalf("after the bounded retries: got %v, want base moved %v", err, moved)
			}
		})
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

// Both hosts send X-RateLimit-Remaining and X-RateLimit-Reset when their rate
// limiting is configured; a host without it sends no headers and the budget
// must stay unknown so the queue omits the series instead of reading zero.
func TestRateBudgetIsReadFromRateLimitHeaders(t *testing.T) {
	cases := []struct {
		name    string
		kind    string
		headers bool
	}{
		{name: "forgejo reports the advertised budget", kind: "forgejo", headers: true},
		{name: "gitea reports the advertised budget", kind: "gitea", headers: true},
		{name: "host without rate limiting leaves the budget unknown", kind: "forgejo", headers: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reset := time.Now().Add(10 * time.Minute).Truncate(time.Second)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.headers {
					w.Header().Set("X-RateLimit-Remaining", "42")
					w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
				}
				_, _ = w.Write([]byte(`{"commit":{"id":"abc"}}`))
			}))
			defer srv.Close()
			fj := forgejo.New(forgejo.Config{Kind: tc.kind, BaseURL: srv.URL + "/api/v1", Repo: "o/r", Token: "tok"})
			if _, known := fj.RateBudget(); known {
				t.Fatal("budget must be unknown before any response")
			}
			tip, err := fj.BaseTip(context.Background(), "main")
			if err != nil || tip != "abc" {
				t.Fatalf("tip = %q, err = %v", tip, err)
			}
			b, known := fj.RateBudget()
			if !tc.headers {
				if known {
					t.Fatal("budget must stay unknown without the headers")
				}
				return
			}
			if !known || b.Remaining != 42 || !b.Reset.Equal(reset) {
				t.Fatalf("budget = %+v, known = %v, want remaining 42 resetting at %v", b, known, reset)
			}
		})
	}
}
