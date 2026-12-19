package loop_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/loop"
	"github.com/hivecommons/buzzsaw/internal/mergeq/github"
	"github.com/hivecommons/buzzsaw/internal/unstick"
	"github.com/hivecommons/buzzsaw/internal/unstick/ghforge"
)

// fakeGitHub serves two open PRs over the REST paths the loop uses and records
// every write: #1 is green and unqueued, #2 was ejected by the queue and is
// green at a new head.
type fakeGitHub struct {
	mu     sync.Mutex
	writes []string
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("X-RateLimit-Remaining", "4000")
	p := strings.TrimPrefix(r.URL.Path, "/repos/o/r")
	if r.Method != http.MethodGet {
		g.writes = append(g.writes, r.Method+" "+p)
		w.Write([]byte(`[]`))
		return
	}
	pr := func(n int, head, labels string) string {
		return fmt.Sprintf(`{"number":%d,"title":"pr %d","state":"open","user":{"login":"dev","type":"User"},"labels":[%s],`+
			`"head":{"sha":%q,"repo":{"full_name":"o/r"}},"base":{"repo":{"full_name":"o/r"}},"mergeable_state":"clean"}`, n, n, labels, head)
	}
	switch {
	case p == "/git/ref/heads/main":
		w.Write([]byte(`{"object":{"sha":"base0"}}`))
	case p == "/pulls":
		w.Write([]byte("[" + pr(1, "h1", "") + "," + pr(2, "h2", `{"name":"queue/failed"}`) + "]"))
	case p == "/pulls/1":
		w.Write([]byte(pr(1, "h1", "")))
	case p == "/pulls/2":
		w.Write([]byte(pr(2, "h2", `{"name":"queue/failed"}`)))
	case strings.HasSuffix(p, "/check-runs"):
		w.Write([]byte(`{"check_runs":[` + strings.Join([]string{run("build"), run("test"), run("lint"), run("PR Type")}, ",") + `]}`))
	case strings.HasSuffix(p, "/status"):
		w.Write([]byte(`{"statuses":[]}`))
	default:
		w.Write([]byte(`[]`))
	}
}

func run(name string) string {
	return fmt.Sprintf(`{"name":%q,"status":"completed","conclusion":"success","details_url":""}`, name)
}

func TestLoopAgainstFakeGitHub(t *testing.T) {
	srv := &fakeGitHub{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	rules, err := unstick.Resolve("hive", "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cfg := loop.Config{Repo: "o/r", Rules: rules, Now: func() time.Time { return now },
		Unstick: unstick.Config{Cache: unstick.NopCache{}, OwnerAck: rules.Ownership.Governor}}
	st := loop.NewState()
	st.PRs[2] = &loop.PRState{EjectHead: "h1", EjectAt: now.Add(-time.Minute)}
	ctx := context.Background()

	ro := ghforge.New(github.New(github.Config{BaseURL: ts.URL, Repo: "o/r", DryRun: true}))
	rep, err := loop.Collect(ctx, ro, cfg, st.Clone())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summary.ToQueue != 2 || rep.Summary.ToUnstick != 1 || rep.Summary.Admit != 1 || rep.Summary.Readmit != 1 {
		t.Fatalf("summary = %+v", rep.Summary)
	}
	if err := loop.Apply(ctx, ro, cfg, &rep, st); err != nil || rep.Applied[0].Status != unstick.StatusError {
		t.Fatalf("read-only adapter accepted a write: %v %+v", err, rep.Applied)
	}
	if len(srv.writes) != 0 {
		t.Fatalf("writes reached the server in dry run: %v", srv.writes)
	}

	rw := ghforge.New(github.New(github.Config{BaseURL: ts.URL, Repo: "o/r"}))
	rep, err = loop.Collect(ctx, rw, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := loop.Apply(ctx, rw, cfg, &rep, st); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"POST /issues/2/labels", "DELETE /issues/2/labels/queue/failed", "DELETE /issues/2/labels/buzzsaw/needs-author",
		"POST /issues/2/comments", "POST /issues/1/labels",
	}
	if fmt.Sprint(srv.writes) != fmt.Sprint(want) {
		t.Fatalf("writes = %v\nwant     %v", srv.writes, want)
	}
}
