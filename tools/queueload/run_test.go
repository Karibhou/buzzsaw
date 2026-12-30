package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
)

// newTestRun wires a run to a fresh fake host. mut adjusts the config after
// the defaults, so each test names only what it cares about.
func newTestRun(t *testing.T, host *fakeForgejo, mut ...func(*cfg)) *run {
	t.Helper()
	c := cfg{
		api: host.start(t), user: "u", repo: "r", tokenEnv: "TOK",
		poll: 10 * time.Millisecond, maxWait: 10 * time.Millisecond,
		events:   filepath.Join(t.TempDir(), "events.jsonl"),
		queueLog: filepath.Join(t.TempDir(), "queue.log"),
		batch:    2, depth: 1, statusCtx: "ci",
	}
	for _, m := range mut {
		m(&c)
	}
	return &run{cfg: c, repo: "u/r", built: map[string]bool{}, good: map[int]bool{},
		c: &client{api: c.api, token: "tok", h: &http.Client{Timeout: httpTimeout}, lat: map[string][]time.Duration{}}}
}

func TestSetupCreatesRepoLabelsAndLanes(t *testing.T) {
	host := newFakeForgejo()
	r := newTestRun(t, host)
	bases, err := r.setup()
	if err != nil {
		t.Fatal(err)
	}
	if len(bases) != 1 || bases[0] != "main" {
		t.Fatalf("bases = %v, want [main]", bases)
	}
	if !host.repos["r"] {
		t.Fatal("setup did not create the repository")
	}

	host = newFakeForgejo()
	r = newTestRun(t, host, func(c *cfg) { c.lanes = 3 })
	bases, err = r.setup()
	if err != nil {
		t.Fatal(err)
	}
	if len(bases) != 3 || bases[0] != "main-lane-0" || bases[2] != "main-lane-2" {
		t.Fatalf("lane bases = %v", bases)
	}

	host = newFakeForgejo()
	r = newTestRun(t, host, func(c *cfg) { c.realCI = true; c.ciWall = 2 * time.Second })
	if _, err := r.setup(); err != nil {
		t.Fatal(err)
	}
	host.mu.Lock()
	tip := host.branches["main"]
	paths := host.trees[tip]
	host.mu.Unlock()
	found := false
	for _, p := range paths {
		if p == workflowPath {
			found = true
		}
	}
	if !found {
		t.Fatalf("real CI setup left no workflow on main; tree = %v", paths)
	}

	host = newFakeForgejo()
	host.fail["POST /user/repos"] = http.StatusInternalServerError
	r = newTestRun(t, host)
	if _, err := r.setup(); err == nil {
		t.Fatal("setup must fail when the repository cannot be created")
	}

	host = newFakeForgejo()
	host.fail["POST /repos/u/r/contents/"+workflowPath] = http.StatusInternalServerError
	r = newTestRun(t, host, func(c *cfg) { c.realCI = true })
	if _, err := r.setup(); err == nil {
		t.Fatal("setup must fail when the workflow cannot be posted")
	}

	host = newFakeForgejo()
	host.fail["POST /repos/u/r/branches"] = http.StatusBadRequest
	r = newTestRun(t, host, func(c *cfg) { c.lanes = 2 })
	if _, err := r.setup(); err == nil {
		t.Fatal("setup must fail when a lane branch cannot be created")
	}
}

func TestCreatePRGoodBadAndLanes(t *testing.T) {
	host := newFakeForgejo()
	r := newTestRun(t, host)
	if err := r.createPR(arrival{n: 1, bad: false}); err != nil {
		t.Fatal(err)
	}
	if !r.good[1] {
		t.Fatal("a good PR was not recorded as one that should land")
	}
	host.mu.Lock()
	base, tip := host.prBase[1], host.branches["pr/1"]
	host.mu.Unlock()
	if base != "main" {
		t.Fatalf("PR 1 base = %q, want main", base)
	}
	// The synthetic change sits under good/ on its own branch.
	if !strings.HasPrefix(hostFile(t, host, tip), "good/pr-1.txt") {
		t.Fatalf("PR 1 file = %q", hostFile(t, host, tip))
	}

	if err := r.createPR(arrival{n: 2, bad: true}); err != nil {
		t.Fatal(err)
	}
	if r.good[2] {
		t.Fatal("a bad PR must not be recorded as one that should land")
	}
	host.mu.Lock()
	tip2 := host.branches["pr/2"]
	host.mu.Unlock()
	if got := hostFile(t, host, tip2); got != "bad/pr-2.txt" {
		t.Fatalf("PR 2 file = %q, want under bad/", got)
	}

	host = newFakeForgejo()
	r = newTestRun(t, host, func(c *cfg) { c.lanes = 2 })
	if err := r.createPR(arrival{n: 3, bad: false}); err != nil {
		t.Fatal(err)
	}
	host.mu.Lock()
	num, base3 := host.prCount, host.prBase[host.prCount]
	host.mu.Unlock()
	if want := fmt.Sprintf("main-lane-%d", num%2); base3 != want {
		t.Fatalf("PR %d base = %q, want lane %q", num, base3, want)
	}
}

func hostFile(t *testing.T, host *fakeForgejo, sha string) string {
	t.Helper()
	host.mu.Lock()
	defer host.mu.Unlock()
	paths := host.trees[sha]
	if len(paths) == 0 {
		return ""
	}
	return paths[len(paths)-1]
}

func TestFinishColorsByBadDirectory(t *testing.T) {
	host := newFakeForgejo()
	r := newTestRun(t, host)
	badSha := host.addBranch(t, "buzzsaw/queue/b", []string{"bad/pr-1.txt", "good/pr-2.txt"})
	goodSha := host.addBranch(t, "buzzsaw/queue/g", []string{"good/pr-3.txt"})
	r.finish(badSha)
	r.finish(goodSha)
	host.mu.Lock()
	badState, goodState := host.statuses[badSha], host.statuses[goodSha]
	host.mu.Unlock()
	if badState != "failure" {
		t.Fatalf("status for the bad tree = %q, want failure", badState)
	}
	if goodState != "success" {
		t.Fatalf("status for the good tree = %q, want success", goodState)
	}
}

// addBranch is the test-side helper for a branch the queue did not create.
func (f *fakeForgejo) addBranch(t *testing.T, name string, paths []string) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addBranchLocked(name, paths)
}

func TestEmulateCIReportsStableCommits(t *testing.T) {
	host := newFakeForgejo()
	r := newTestRun(t, host, func(c *cfg) { c.ciWall = 5 * time.Millisecond })
	sha := host.addBranch(t, "buzzsaw/queue/t1", []string{"bad/pr-1.txt"})
	ctx, cancel := context.WithTimeout(context.Background(), 3200*time.Millisecond)
	defer cancel()
	started := time.Now()
	r.emulateCI(ctx)
	if elapsed := time.Since(started); elapsed < 2*time.Second {
		t.Fatalf("emulateCI returned after %v; it must keep polling until the context ends", elapsed)
	}
	host.mu.Lock()
	state, built := host.statuses[sha], r.built[sha]
	host.mu.Unlock()
	if !built {
		t.Fatal("the stable temp commit was never marked built")
	}
	if state != "failure" {
		t.Fatalf("status for the stable bad commit = %q, want failure", state)
	}
}

func TestEmulateCISurvivesListingErrors(t *testing.T) {
	host := newFakeForgejo()
	host.fail["GET /repos/u/r/git/refs/heads/buzzsaw"] = http.StatusInternalServerError
	r := newTestRun(t, host)
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	r.emulateCI(ctx) // must not panic or spin without the lock
}

func TestGenerateOffersArrivals(t *testing.T) {
	host := newFakeForgejo()
	r := newTestRun(t, host, func(c *cfg) {
		c.gen = 20 * time.Millisecond
		c.rate = 7200000 // 2000/s, so the window holds a handful of PRs
		c.bad = 1.0      // every arrival fails CI: nothing waits on landing
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.generate(ctx)
	if r.made.Load() < 1 {
		t.Fatal("no arrivals were offered in the generation window")
	}
	if r.bad.Load() != r.made.Load() {
		t.Fatalf("bad count %d != offered %d with bad fraction 1.0", r.bad.Load(), r.made.Load())
	}
	host.mu.Lock()
	created := host.prCount
	host.mu.Unlock()
	if created < 1 {
		t.Fatal("no pull requests were created on the host")
	}
}

func TestReadEventsAndOutstanding(t *testing.T) {
	host := newFakeForgejo()
	r := newTestRun(t, host)
	if evs := r.readEvents(); evs != nil {
		t.Fatalf("readEvents on a missing log = %v, want nil", evs)
	}
	t0 := time.Unix(1000000, 0)
	events := []obs.Event{
		{T: t0, Ev: obs.EvAdmit, PR: 1},
		{T: t0, Ev: obs.EvAdmit, PR: 2},
		{T: t0.Add(time.Minute), Ev: obs.EvLand, PRs: []int{1}},
	}
	b, err := json.Marshal(events[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events[1:] {
		more, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		b = append(b, '\n')
		b = append(b, more...)
	}
	b = append(b, '\n')
	b = append(b, []byte("not an event")...)
	if err := os.WriteFile(r.cfg.events, b, 0o644); err != nil {
		t.Fatal(err)
	}
	evs := r.readEvents()
	if len(evs) != 3 {
		t.Fatalf("readEvents = %d events, want 3 (the torn line skipped)", len(evs))
	}
	r.mu.Lock()
	r.good[1], r.good[2] = true, true
	r.mu.Unlock()
	if got := r.outstanding(); got != 1 {
		t.Fatalf("outstanding = %d, want the one good PR not yet landed", got)
	}
}

func TestSummarizeMeasuresARun(t *testing.T) {
	host := newFakeForgejo()
	sha := host.addBranch(t, "buzzsaw/queue/b1", []string{"good/pr-1.txt", "good/pr-2.txt", "bad/x.txt"})
	host.mu.Lock()
	mainSha := host.branches["main"]
	host.mu.Unlock()
	// verify() reads main's tree; give it more entries than one page so the
	// pagination loop runs at least twice.
	var many []string
	for i := 0; i < treePage+5; i++ {
		many = append(many, fmt.Sprintf("good/pr-%d.txt", 100+i))
	}
	host.mu.Lock()
	host.trees[mainSha] = many
	host.mu.Unlock()

	r := newTestRun(t, host)
	t0 := time.Unix(1000000, 0)
	events := []obs.Event{
		{T: t0, Variant: "v1", Ev: obs.EvAdmit, PR: 1},
		{T: t0.Add(time.Minute), Variant: "v1", Ev: obs.EvAdmit, PR: 2},
		{T: t0.Add(2 * time.Minute), Variant: "v1", Ev: obs.EvBuild, PRs: []int{1, 2}, SHA: sha},
		{T: t0.Add(3 * time.Minute), Variant: "v1", Ev: obs.EvResult, PRs: []int{1, 2}, SHA: sha, OK: true},
		{T: t0.Add(10 * time.Minute), Variant: "v1", Ev: obs.EvLand, PRs: []int{1, 2}, SHA: sha},
	}
	var b []byte
	for _, e := range events {
		m, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		b = append(b, m...)
		b = append(b, '\n')
	}
	if err := os.WriteFile(r.cfg.events, b, 0o644); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.good[1], r.good[2], r.good[3] = true, true, true
	r.built[sha] = true
	r.createLat = []time.Duration{time.Second, 2 * time.Second}
	r.mu.Unlock()
	r.c.mu.Lock()
	r.c.lat["GET /repos"] = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond}
	r.c.mu.Unlock()
	r.made.Store(3)
	r.bad.Store(1)

	res := r.summarize([]string{"main"}, t0, t0.Add(20*time.Minute), 1)
	if res.Offered != 3 || res.OfferedBad != 1 || res.BacklogAtGenEnd != 1 {
		t.Fatalf("offered fields = %+v", res)
	}
	if res.Landed != 2 || res.QueueBuilds != 1 || res.AvgBatch != 2 {
		t.Fatalf("queue fields = %+v", res)
	}
	if res.BuildsPerMerge != 0.5 {
		t.Fatalf("builds per merge = %v, want 0.5", res.BuildsPerMerge)
	}
	if res.GoodNotLanded != 1 {
		t.Fatalf("good not landed = %d, want PR 3", res.GoodNotLanded)
	}
	if res.EmulatorBuilds != 1 {
		t.Fatalf("emulator builds = %d, want the one built sha", res.EmulatorBuilds)
	}
	// Admit to land: PR 1 waits 10m, PR 2 waits 9m; nearest-rank p50 of two
	// samples is the smaller, p90 the larger.
	if res.WaitP50s != 9*60 || res.WaitP90s != 600 || res.WaitMaxs != 600 {
		t.Fatalf("waits = %v/%v/%v, want 540/600/600", res.WaitP50s, res.WaitP90s, res.WaitMaxs)
	}
	if res.CreateP50s != 1 || res.CreateP90s != 2 {
		t.Fatalf("create latencies = %v/%v, want 1s/2s", res.CreateP50s, res.CreateP90s)
	}
	if got := res.APIP90ms["GET /repos"]; got != 20 {
		t.Fatalf("api p90 = %v, want 20ms", got)
	}
	if res.Config["rate_per_hr"] != r.cfg.rate {
		t.Fatalf("config = %v", res.Config)
	}
	// verify() counted the good files on main across two pages.
	if res.GoodFilesOnBase != treePage+5 {
		t.Fatalf("good files on base = %d, want every paginated entry", res.GoodFilesOnBase)
	}
}

func TestClientDoStatusesAndErrors(t *testing.T) {
	host := newFakeForgejo()
	host.fail["GET /repos/u/r/missing"] = http.StatusNotFound
	host.fail["GET /repos/u/r/boom"] = http.StatusInternalServerError
	r := newTestRun(t, host)
	var out struct {
		Number int `json:"number"`
	}
	code, err := r.c.do(http.MethodPost, "/repos/u/r/pulls", map[string]string{"head": "h"}, &out)
	if err != nil || code != http.StatusCreated || out.Number != 1 {
		t.Fatalf("do = %d, %v, %+v", code, err, out)
	}
	if _, err := r.c.do(http.MethodGet, "/repos/u/r/missing", nil, nil); err == nil {
		t.Fatal("a 404 must still be an error")
	}
	if r.c.errs.Load() != 0 {
		t.Fatalf("a 404 counted as an API error: %d", r.c.errs.Load())
	}
	if _, err := r.c.do(http.MethodGet, "/repos/u/r/boom", nil, nil); err == nil {
		t.Fatal("a 500 must be an error")
	}
	if r.c.errs.Load() != 1 {
		t.Fatalf("api errors = %d, want the 500 only", r.c.errs.Load())
	}
	dead := &client{api: "http://127.0.0.1:1", token: "t", h: &http.Client{Timeout: time.Second}, lat: map[string][]time.Duration{}}
	if _, err := dead.do(http.MethodGet, "/x", nil, nil); err == nil {
		t.Fatal("a transport failure must be an error")
	}
	if dead.errs.Load() != 1 {
		t.Fatalf("api errors after transport failure = %d", dead.errs.Load())
	}
}

func TestRunMainEndToEnd(t *testing.T) {
	host := newFakeForgejo()
	out := filepath.Join(t.TempDir(), "result.json")
	r := newTestRun(t, host, func(c *cfg) {
		c.binary = "true" // the queue is started and stopped, nothing more
		c.gen = 20 * time.Millisecond
		c.rate = 7200000
		c.bad = 1.0
		c.drain = time.Millisecond
		c.out = out
	})
	if err := r.main(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("no result file: %v", err)
	}
	var res Result
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.Offered < 1 {
		t.Fatalf("offered = %d, want at least one arrival", res.Offered)
	}
	if res.BacklogAtGenEnd != 0 {
		t.Fatalf("backlog = %d, want none with only bad PRs", res.BacklogAtGenEnd)
	}
	if res.APIErrors != 0 {
		t.Fatalf("api errors = %d, want a clean run against the fake host", res.APIErrors)
	}
	if res.Config["integrate"] != false {
		t.Fatalf("config = %v", res.Config)
	}

	host = newFakeForgejo()
	host.fail["POST /user/repos"] = http.StatusInternalServerError
	r = newTestRun(t, host)
	if err := r.main(); err == nil {
		t.Fatal("main must fail when setup fails")
	}

	host = newFakeForgejo()
	r = newTestRun(t, host, func(c *cfg) { c.binary = "true" })
	r.cfg.queueLog = filepath.Join(t.TempDir(), "no-such-dir", "queue.log")
	if err := r.main(); err == nil {
		t.Fatal("main must fail when the queue log cannot be created")
	}

	host = newFakeForgejo()
	r = newTestRun(t, host, func(c *cfg) { c.binary = "/nonexistent/buzzsaw" })
	if err := r.main(); err == nil {
		t.Fatal("main must fail when the queue binary cannot start")
	}
}
