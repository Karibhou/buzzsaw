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
)

const (
	apiRoot       = "/api/v1/repos/o/r"
	firstScratch  = 10000
	labelQueue    = 1
	labelHold     = 3
	labelFailedID = 2
)

type scratchPR struct{ head, base string }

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
		m.nextPR++
		m.pulls[m.nextPR] = scratchPR{s("head"), s("base")}
		out(201, map[string]int{"number": m.nextPR})
	case r.Method == "POST" && merge.MatchString(p):
		if m.lagMerges > 0 {
			m.lagMerges--
			out(404, map[string]string{"message": "pull request does not exist"})
			return
		}
		n, _ := strconv.Atoi(merge.FindStringSubmatch(p)[1])
		pr := m.pulls[n]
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
	case r.Method == "GET" && pulls.MatchString(p):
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
}

func newEnv(t *testing.T, kind string) env {
	now := time.Unix(0, 0)
	f := fake.New("main", func() time.Time { return now }, 12*time.Minute)
	m := newMock(f)
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return env{f, m, forgejo.New(forgejo.Config{Kind: kind, BaseURL: srv.URL + "/api/v1", Repo: "o/r", Token: "tok",
		RetryPause: time.Millisecond}), &now}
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
