package gitlab_test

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
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgetest"
	"github.com/hivecommons/buzzsaw/internal/mergeq/gitlab"
)

const (
	apiRoot      = "/api/v4/projects/g/p" // the adapter sends g%2Fp; the server sees it decoded
	firstScratch = 5000
)

type scratchMR struct{ source, target string }

// mock serves the GitLab v4 subset the adapter uses, backed by the fake git model.
type mock struct {
	f      *fake.Forge
	mu     sync.Mutex
	mrs    map[int]scratchMR
	nextMR int
	tokens []string
	paths  []string
}

// mrSHA is the head of a scratch merge request, as GitLab reports it.
func (m *mock) mrSHA(iid int) string {
	sha, _ := m.f.RefSHA(m.mrs[iid].source)
	return sha
}

func (m *mock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens = append(m.tokens, r.Header.Get("PRIVATE-TOKEN"))
	m.paths = append(m.paths, r.URL.EscapedPath())
	re := func(p string) *regexp.Regexp { return regexp.MustCompile("^" + apiRoot + p + "$") }
	var (
		branch = re(`/repository/branches/(.+)`)
		mrList = re(`/merge_requests`)
		mrMerg = re(`/merge_requests/(\d+)/merge`)
		mrOne  = re(`/merge_requests/(\d+)`)
		notes  = re(`/merge_requests/(\d+)/notes`)
	)
	out := func(code int, v any) { forgetest.WriteJSON(w, code, v) }
	p := r.URL.Path
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	s := func(k string) string { v, _ := body[k].(string); return v }
	num := func(re *regexp.Regexp) int { n, _ := strconv.Atoi(re.FindStringSubmatch(p)[1]); return n }
	switch {
	case r.Method == "GET" && branch.MatchString(p):
		forgetest.ServeBranch(w, m.f, branch.FindStringSubmatch(p)[1])
	case r.Method == "GET" && p == apiRoot+"/repository/branches":
		forgetest.ServeBranchList(w, m.f, "name")
	case r.Method == "POST" && p == apiRoot+"/repository/branches":
		if !m.f.CreateRef(s("branch"), s("ref")) {
			out(400, map[string]string{"message": "Branch already exists"})
			return
		}
		out(201, nil)
	case r.Method == "DELETE" && branch.MatchString(p):
		forgetest.ServeDeleteBranch(w, m.f, branch.FindStringSubmatch(p)[1])
	case p == apiRoot+"/repository/merge_base":
		refs := r.URL.Query()["refs[]"]
		id := "0"
		switch {
		case m.f.Contains(refs[1], refs[0]):
			id = refs[0]
		case m.f.Contains(refs[0], refs[1]):
			id = refs[1]
		}
		out(200, map[string]string{"id": id})
	case r.Method == "POST" && mrList.MatchString(p):
		m.nextMR++
		m.mrs[m.nextMR] = scratchMR{s("source_branch"), s("target_branch")}
		out(201, map[string]int{"iid": m.nextMR})
	case r.Method == "PUT" && mrMerg.MatchString(p):
		mr := m.mrs[num(mrMerg)]
		head, _ := m.f.RefSHA(mr.source)
		// Emulates the "fast-forward merge" project setting: fast-forward when possible.
		if m.f.FastForward(context.Background(), mr.target, head) == nil {
			out(200, nil)
			return
		}
		if _, ok := m.f.MergeInto(mr.target, head); !ok {
			out(406, map[string]string{"message": "Branch cannot be merged"})
			return
		}
		out(200, nil)
	case r.Method == "GET" && mrList.MatchString(p):
		var list []map[string]any
		for _, st := range m.f.PRStates("main") {
			labels := []string{}
			for _, l := range []struct {
				on   bool
				name string
			}{{st.Queued, "queue"}, {st.Failed, "queue/failed"}, {st.Priority > 0, "queue/hotfix"}} {
				if l.on {
					labels = append(labels, l.name)
				}
			}
			list = append(list, map[string]any{"iid": st.Number, "title": "change", "draft": st.Hold, "sha": st.Head, "labels": labels})
		}
		out(200, list)
	case p == apiRoot+"/pipelines":
		st := m.f.StatusOf(r.URL.Query().Get("sha"))
		out(200, []map[string]any{{"id": 2, "status": map[int]string{0: "running", 1: "success", 2: "failed"}[int(st.State)]},
			{"id": 1, "status": "canceled"}})
	case r.Method == "POST" && notes.MatchString(p):
		_ = m.f.Comment(context.Background(), num(notes), s("body"))
		out(201, nil)
	case r.Method == "GET" && mrOne.MatchString(p):
		out(200, map[string]string{"detailed_merge_status": "mergeable", "sha": m.mrSHA(num(mrOne))})
	case r.Method == "PUT" && mrOne.MatchString(p):
		if strings.Contains(s("add_labels"), "failed") {
			m.f.MarkFailed(num(mrOne))
		}
		out(200, nil)
	default:
		out(404, map[string]string{"message": r.Method + " " + p})
	}
}

func newEnv(t *testing.T) (*fake.Forge, *mock, *gitlab.Forge, *time.Time) {
	now := time.Unix(0, 0)
	f := fake.New("main", func() time.Time { return now }, 12*time.Minute)
	m := &mock{f: f, mrs: map[int]scratchMR{}, nextMR: firstScratch}
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	gl := gitlab.New(gitlab.Config{BaseURL: srv.URL + "/api/v4", Repo: "g/p", Token: "tok", RetryPause: time.Millisecond})
	return f, m, gl, &now
}

func TestGitLabConforms(t *testing.T) {
	var m *mock
	forgetest.Run(t, func(t *testing.T) forgetest.Harness {
		f, mk, gl, now := newEnv(t)
		m = mk
		return forgetest.FakeHarness(f, gl, now)
	})
	if len(m.tokens) == 0 || m.tokens[0] != "tok" {
		t.Fatalf("PRIVATE-TOKEN header = %v", m.tokens)
	}
	if !strings.Contains(m.paths[0], "/projects/g%2Fp/") {
		t.Fatalf("project path must be url-encoded, got %s", m.paths[0])
	}
}

func TestScratchBranchesAreCleanedUp(t *testing.T) {
	f, _, gl, now := newEnv(t)
	h := forgetest.FakeHarness(f, gl, now)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	ctx := context.Background()
	prs, _ := gl.ListQueued(ctx, "main")
	tip, _ := gl.BaseTip(ctx, "main")
	sha, err := gl.CreateTempRef(ctx, "buzzsaw/queue/t", tip, prs)
	if err != nil {
		t.Fatal(err)
	}
	if err := gl.FastForward(ctx, "main", sha); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.Refs() {
		if strings.HasPrefix(r, "buzzsaw/scratch/") {
			t.Fatalf("scratch ref leaked: %s", r)
		}
	}
}
