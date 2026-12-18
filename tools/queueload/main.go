// Command queueload drives the real `buzzsaw queue run` against a live
// Forgejo or Gitea with a synthetic pull request stream and measures what the
// queue does. It is a testbed: the forge and the queue are real, the pull
// requests are synthetic one-file changes, and CI is emulated by posting a
// commit status a fixed wall time after a temporary branch appears (red when
// the branch holds a file under bad/). Nothing here touches GitHub.
// Every number in the result is measured on that testbed.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
)

const (
	statusContext  = "ci"
	queueLabel     = "queue"
	tempRefPrefix  = "buzzsaw" // queue/ and integrate/ temporary branches
	workers        = 24
	emulatorPoll   = time.Second
	httpTimeout    = 60 * time.Second
	idleConns      = 128
	treePage       = 1000
	warmupFraction = 0.2
	progressEvery  = 30 * time.Second
	queueStopGrace = 20 * time.Second
	jobBuffer      = 1 << 16
	pathParts      = 4
)

type cfg struct {
	api, user, tokenEnv, repo         string
	rate, bad                         float64
	gen, drain, ciWall, poll, maxWait time.Duration
	lanes, batch, depth               int
	binary, events, out, queueLog     string
	tier, extra                       string
	seed                              int64
	integrate                         bool
	realCI                            bool
	statusCtx                         string
}

// realWorkflow is committed to main with -real-ci: Forgejo Actions builds every
// temporary queue branch on a runner. The job clones the branch, fails when the
// root holds a bad/ directory and otherwise waits the configured seconds, so the
// orchestration (runner scheduling, status reporting) is real and the build
// work is a fixed sleep. Superseded pushes to one branch are cancelled.
const realWorkflow = `name: ci
on:
  push:
    branches: ['buzzsaw/**']
concurrency:
  group: ${{ github.ref }}
  cancel-in-progress: true
jobs:
  ci:
    runs-on: RUNS_ON
    steps:
      - run: |
          u="${{ github.server_url }}"
          git clone --quiet --depth 1 --branch "${{ github.ref_name }}" "${u%%://*}://ci:${{ github.token }}@${u#*://}/${{ github.repository }}.git" w
          if [ -d w/bad ]; then echo bad change; exit 1; fi
          sleep SLEEP_SECONDS
`

const (
	realStatusContext = "ci / ci (push)"
	workflowPath      = ".forgejo/workflows/ci.yml"
	realRunsOn        = "host"
)

type client struct {
	api, token string
	h          *http.Client
	mu         sync.Mutex
	lat        map[string][]time.Duration
	errs       atomic.Int64
}

// opName reduces a repo path to its endpoint family so latencies group.
func opName(method, path string) string {
	p := strings.SplitN(path, "?", 2)[0]
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) >= pathParts && parts[0] == "repos" {
		return method + " /" + parts[3]
	}
	return method + " " + p
}

func (c *client) do(method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.api+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := c.h.Do(req)
	if err != nil {
		c.errs.Add(1)
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	c.mu.Lock()
	op := opName(method, path)
	c.lat[op] = append(c.lat[op], time.Since(start))
	c.mu.Unlock()
	if resp.StatusCode >= 300 {
		if resp.StatusCode != http.StatusNotFound {
			c.errs.Add(1)
		}
		return resp.StatusCode, fmt.Errorf("%s %s: HTTP %d: %.200s", method, path, resp.StatusCode, raw)
	}
	if out != nil {
		return resp.StatusCode, json.Unmarshal(raw, out)
	}
	return resp.StatusCode, nil
}

type arrival struct {
	n   int64
	bad bool
}

type run struct {
	cfg  cfg
	c    *client
	repo string
	made atomic.Int64
	bad  atomic.Int64

	mu        sync.Mutex
	built     map[string]bool // temp commits the CI emulator saw
	good      map[int]bool    // PR numbers offered that should land
	createLat []time.Duration
}

func main() {
	var f cfg
	flag.StringVar(&f.api, "api", "", "Forgejo or Gitea API root, for example http://forge:3000/api/v1")
	flag.StringVar(&f.user, "user", "buzzci", "forge user that owns the repository")
	flag.StringVar(&f.tokenEnv, "token-env", "FORGEJO_TOKEN", "environment variable with the API token")
	flag.StringVar(&f.repo, "repo", "", "repository name (default load-<unix>)")
	flag.Float64Var(&f.rate, "rate", 342, "offered load, PRs per hour (Poisson arrivals)")
	flag.Float64Var(&f.bad, "bad", 0.01, "fraction of PRs that fail CI once in a batch")
	flag.DurationVar(&f.gen, "gen", 10*time.Minute, "how long to offer load")
	flag.DurationVar(&f.drain, "drain", 10*time.Minute, "how long to wait after load stops for the backlog to land")
	flag.DurationVar(&f.ciWall, "ci-wall", time.Minute, "emulated CI wall time per build")
	flag.DurationVar(&f.poll, "poll", 2*time.Second, "queue reconcile interval")
	flag.DurationVar(&f.maxWait, "max-wait", 5*time.Second, "queue flush of a short batch")
	flag.IntVar(&f.lanes, "lanes", 1, "queue lanes (PR number routing)")
	flag.IntVar(&f.batch, "batch", 6, "queue batch size B")
	flag.IntVar(&f.depth, "depth", 5, "queue depth D")
	flag.StringVar(&f.tier, "tier", "", "queue tier preset; the run then follows the tier's shape")
	flag.StringVar(&f.binary, "buzzsaw", "buzzsaw", "path to the buzzsaw binary")
	flag.StringVar(&f.events, "events", "queueload-events.jsonl", "queue event log")
	flag.StringVar(&f.queueLog, "queue-log", "queueload-queue.log", "queue stderr log")
	flag.StringVar(&f.out, "out", "-", "result JSON file, - for stdout")
	flag.Int64Var(&f.seed, "seed", 70, "random seed for arrivals and failures")
	flag.StringVar(&f.extra, "queue-args", "", "extra flags passed to buzzsaw queue run, space separated (for example \"-isolate-failures -bisect-fanout 3\")")
	flag.BoolVar(&f.integrate, "integrate", false, "run the integration lane with lanes")
	flag.BoolVar(&f.realCI, "real-ci", false, "build with Forgejo Actions runners instead of the status emulator; -ci-wall becomes the job's sleep")
	flag.StringVar(&f.statusCtx, "status-context", "", "required status context (default ci, or \"ci / ci (push)\" with -real-ci)")
	flag.Parse()
	tok := os.Getenv(f.tokenEnv)
	if f.api == "" || tok == "" {
		fmt.Fprintln(os.Stderr, "queueload: -api and the token variable are required")
		os.Exit(2)
	}
	if f.tier != "" {
		t, err := mergeq.TierByName(f.tier)
		if err != nil {
			fmt.Fprintln(os.Stderr, "queueload:", err)
			os.Exit(2)
		}
		f.lanes, f.batch, f.depth = t.Lanes, t.BatchSize, t.Depth
	}
	if f.statusCtx == "" {
		f.statusCtx = statusContext
		if f.realCI {
			f.statusCtx = realStatusContext
		}
	}
	if f.repo == "" {
		f.repo = fmt.Sprintf("load-%d", time.Now().Unix())
	}
	tr := &http.Transport{MaxIdleConnsPerHost: idleConns, MaxIdleConns: idleConns}
	r := &run{cfg: f, repo: f.user + "/" + f.repo, built: map[string]bool{}, good: map[int]bool{},
		c: &client{api: strings.TrimRight(f.api, "/"), token: tok, h: &http.Client{Timeout: httpTimeout, Transport: tr},
			lat: map[string][]time.Duration{}}}
	if err := r.main(); err != nil {
		fmt.Fprintln(os.Stderr, "queueload:", err)
		os.Exit(1)
	}
}

func (r *run) p(path string) string { return "/repos/" + r.repo + path }

// setup creates the repository and, with lanes, the lane branches.
func (r *run) setup() ([]string, error) {
	steps := []struct {
		method, path string
		in           any
	}{
		{"POST", "/user/repos", map[string]any{"name": r.cfg.repo, "auto_init": true, "default_branch": "main"}},
		{"PATCH", r.p(""), map[string]any{"has_pull_requests": true, "allow_merge_commits": true, "allow_fast_forward_only_merge": true}},
		{"POST", r.p("/labels"), map[string]string{"name": queueLabel, "color": "#0e8a16"}},
	}
	for _, s := range steps {
		if _, err := r.c.do(s.method, s.path, s.in, nil); err != nil {
			return nil, err
		}
	}
	if r.cfg.realCI {
		wf := strings.NewReplacer("RUNS_ON", realRunsOn, "SLEEP_SECONDS", fmt.Sprint(int(r.cfg.ciWall.Seconds()))).Replace(realWorkflow)
		in := map[string]string{"branch": "main", "content": base64.StdEncoding.EncodeToString([]byte(wf)), "message": "ci workflow"}
		if _, err := r.c.do("POST", r.p("/contents/"+workflowPath), in, nil); err != nil {
			return nil, err
		}
	}
	if r.cfg.lanes <= 1 {
		return []string{"main"}, nil
	}
	var bases []string
	for i := 0; i < r.cfg.lanes; i++ {
		name := fmt.Sprintf("main-lane-%d", i)
		if _, err := r.c.do("POST", r.p("/branches"), map[string]string{"new_branch_name": name, "old_ref_name": "main"}, nil); err != nil {
			return nil, err
		}
		bases = append(bases, name)
	}
	return bases, nil
}

func (r *run) createPR(a arrival) error {
	var tip struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if _, err := r.c.do("GET", r.p("/branches/main"), nil, &tip); err != nil {
		return err
	}
	branch := fmt.Sprintf("pr/%d", a.n)
	if _, err := r.c.do("POST", r.p("/branches"), map[string]string{"new_branch_name": branch, "old_ref_name": tip.Commit.ID}, nil); err != nil {
		return err
	}
	dir := "good"
	if a.bad {
		dir = "bad"
	}
	file := fmt.Sprintf("%s/pr-%d.txt", dir, a.n)
	content := base64.StdEncoding.EncodeToString([]byte("synthetic change " + file + "\n"))
	if _, err := r.c.do("POST", r.p("/contents/"+file), map[string]string{"branch": branch, "content": content, "message": "synthetic " + file}, nil); err != nil {
		return err
	}
	var pr struct {
		Number int `json:"number"`
	}
	if _, err := r.c.do("POST", r.p("/pulls"), map[string]string{"head": branch, "base": "main", "title": "synthetic " + file}, &pr); err != nil {
		return err
	}
	if !a.bad {
		r.mu.Lock()
		r.good[pr.Number] = true
		r.mu.Unlock()
	}
	if r.cfg.lanes > 1 {
		lane := fmt.Sprintf("main-lane-%d", pr.Number%r.cfg.lanes)
		if _, err := r.c.do("PATCH", r.p(fmt.Sprintf("/pulls/%d", pr.Number)), map[string]string{"base": lane}, nil); err != nil {
			return err
		}
	}
	_, err := r.c.do("POST", r.p(fmt.Sprintf("/issues/%d/labels", pr.Number)), map[string][]string{"labels": {queueLabel}}, nil)
	return err
}

// generate offers Poisson arrivals at the configured rate for the configured time.
func (r *run) generate(ctx context.Context) {
	rng := rand.New(rand.NewSource(r.cfg.seed))
	jobs := make(chan arrival, jobBuffer)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range jobs {
				start := time.Now()
				if err := r.createPR(a); err != nil {
					fmt.Fprintln(os.Stderr, "create PR:", err)
					continue
				}
				r.mu.Lock()
				r.createLat = append(r.createLat, time.Since(start))
				r.mu.Unlock()
			}
		}()
	}
	end := time.Now().Add(r.cfg.gen)
	next := time.Now()
	for time.Now().Before(end) && ctx.Err() == nil {
		next = next.Add(time.Duration(-math.Log(1-rng.Float64()) * float64(time.Hour) / r.cfg.rate))
		time.Sleep(time.Until(next))
		a := arrival{n: r.made.Add(1), bad: rng.Float64() < r.cfg.bad}
		if a.bad {
			r.bad.Add(1)
		}
		jobs <- a
	}
	close(jobs)
	wg.Wait()
}

// emulateCI posts a status ciWall after each temporary commit first appears.
func (r *run) emulateCI(ctx context.Context) {
	seen, tips := map[string]bool{}, map[string]string{}
	var wg sync.WaitGroup
	tick := time.NewTicker(emulatorPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-tick.C:
		}
		var refs []struct {
			Ref    string `json:"ref"`
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if _, err := r.c.do("GET", r.p("/git/refs/heads/"+tempRefPrefix), nil, &refs); err != nil {
			continue
		}
		for _, ref := range refs {
			sha := ref.Object.SHA
			// A batch is built by several pushes; only a commit that stays put for
			// one poll is the finished batch a CI system would report on.
			stable := tips[ref.Ref] == sha
			tips[ref.Ref] = sha
			if seen[sha] || !stable {
				continue
			}
			seen[sha] = true
			r.mu.Lock()
			r.built[sha] = true
			r.mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case <-ctx.Done():
				case <-time.After(r.cfg.ciWall):
					r.finish(sha)
				}
			}()
		}
	}
}

// finish reports red when the commit's root tree holds a bad/ directory.
func (r *run) finish(sha string) {
	var tree struct {
		Tree []struct {
			Path string `json:"path"`
		} `json:"tree"`
	}
	if _, err := r.c.do("GET", r.p("/git/trees/"+sha), nil, &tree); err != nil {
		return
	}
	state := "success"
	for _, e := range tree.Tree {
		if e.Path == "bad" {
			state = "failure"
		}
	}
	_, _ = r.c.do("POST", r.p("/statuses/"+sha), map[string]string{"state": state, "context": statusContext, "description": "emulated ci"}, nil)
}

func (r *run) queueArgs(lanes int) []string {
	args := []string{"queue", "run", "-forge", "forgejo", "-repo", r.repo, "-base", "main", "-api-url", r.cfg.api,
		"-token-env", r.cfg.tokenEnv, "-label", queueLabel, "-required-checks", r.cfg.statusCtx, "-hold-labels", "hold",
		"-poll", r.cfg.poll.String(), "-max-wait", r.cfg.maxWait.String(), "-events", r.cfg.events}
	if r.cfg.tier != "" {
		args = append(args, "-tier", r.cfg.tier)
	} else {
		args = append(args, "-batch", fmt.Sprint(r.cfg.batch), "-depth", fmt.Sprint(r.cfg.depth))
		if lanes > 1 {
			args = append(args, "-lanes", fmt.Sprint(lanes))
		}
	}
	if r.cfg.integrate && lanes > 1 {
		args = append(args, "-integrate")
	}
	return append(args, strings.Fields(r.cfg.extra)...)
}

// Result is what one run reports. Every field is measured on the testbed.
type Result struct {
	Config          map[string]any     `json:"config"`
	Offered         int64              `json:"offered_prs"`
	OfferedBad      int64              `json:"offered_bad"`
	GenSeconds      float64            `json:"gen_seconds"`
	TotalSeconds    float64            `json:"total_seconds"`
	Landed          int                `json:"landed"`
	GoodFilesOnBase int                `json:"good_files_on_landing_branches"`
	BadFilesOnBase  int                `json:"bad_files_on_landing_branches"`
	Ejected         int                `json:"ejected"`
	PerHrDuringLoad float64            `json:"merges_per_hr_during_load"`
	PerHrSteady     float64            `json:"merges_per_hr_steady"`
	PerHrWholeRun   float64            `json:"merges_per_hr_whole_run"`
	QueueBuilds     int                `json:"queue_builds"`
	EmulatorBuilds  int                `json:"queue_builds_seen_by_ci_emulator"`
	BuildsPerMerge  float64            `json:"builds_per_merge"`
	RedBuilds       int                `json:"red_builds"`
	RedPerEjected   float64            `json:"red_builds_per_ejected"`
	AvgBatch        float64            `json:"avg_batch"`
	WaitP50s        float64            `json:"admit_to_land_p50_s"`
	WaitP90s        float64            `json:"admit_to_land_p90_s"`
	WaitMaxs        float64            `json:"admit_to_land_max_s"`
	GoodNotLanded   int                `json:"good_offered_not_landed"`
	BacklogAtGenEnd int                `json:"good_not_landed_at_load_end"`
	CreateP50s      float64            `json:"pr_create_p50_s"`
	CreateP90s      float64            `json:"pr_create_p90_s"`
	APIErrors       int64              `json:"api_errors"`
	APIP90ms        map[string]float64 `json:"forge_api_p90_ms"`
}

func (r *run) main() error {
	bases, err := r.setup()
	if err != nil {
		return err
	}
	_ = os.Remove(r.cfg.events)
	qlog, err := os.Create(r.cfg.queueLog)
	if err != nil {
		return err
	}
	defer qlog.Close()
	cmd := exec.Command(r.cfg.binary, r.queueArgs(len(bases))...)
	cmd.Stderr = qlog
	if err := cmd.Start(); err != nil {
		return err
	}
	queueDone := make(chan error, 1)
	go func() { queueDone <- cmd.Wait() }()
	ctx, cancel := context.WithCancel(context.Background())
	var ciWG sync.WaitGroup
	ciWG.Add(1)
	go func() {
		defer ciWG.Done()
		if !r.cfg.realCI {
			r.emulateCI(ctx)
		}
	}()
	start := time.Now()
	fmt.Fprintf(os.Stderr, "repo %s: rate %.0f/hr bad %.3f lanes %d B %d D %d ci-wall %s\n",
		r.repo, r.cfg.rate, r.cfg.bad, len(bases), r.cfg.batch, r.cfg.depth, r.cfg.ciWall)
	r.generate(ctx)
	genEnd := time.Now()
	backlog := r.outstanding()
	for deadline := genEnd.Add(r.cfg.drain); time.Now().Before(deadline); {
		o := r.outstanding()
		if o <= 0 {
			break
		}
		fmt.Fprintf(os.Stderr, "draining: %d good PRs not yet landed\n", o)
		time.Sleep(progressEvery)
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	select {
	case <-queueDone:
	case <-time.After(queueStopGrace):
		_ = cmd.Process.Kill()
		<-queueDone
	}
	cancel()
	ciWG.Wait()
	b, _ := json.MarshalIndent(r.summarize(bases, start, genEnd, backlog), "", "  ")
	if r.cfg.out == "-" {
		fmt.Println(string(b))
		return nil
	}
	return os.WriteFile(r.cfg.out, b, 0o644)
}

func (r *run) readEvents() []obs.Event {
	f, err := os.Open(r.cfg.events)
	if err != nil {
		return nil
	}
	defer f.Close()
	evs, _ := obs.Read(f)
	return evs
}

// outstanding is the count of good PRs offered and not yet landed, from the
// queue's own event log.
func (r *run) outstanding() int {
	landed := map[int]bool{}
	for _, e := range r.readEvents() {
		if e.Ev == obs.EvLand {
			for _, p := range e.PRs {
				landed[p] = true
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for p := range r.good {
		if !landed[p] {
			n++
		}
	}
	return n
}

func (r *run) summarize(bases []string, start, genEnd time.Time, backlog int) Result {
	evs := r.readEvents()
	variants := map[string]bool{}
	for _, e := range evs {
		if e.Variant != "" && e.Variant != "integrate" {
			variants[e.Variant] = true
		}
	}
	res := Result{Offered: r.made.Load(), OfferedBad: r.bad.Load(), GenSeconds: genEnd.Sub(start).Seconds(),
		TotalSeconds: time.Since(start).Seconds(), BacklogAtGenEnd: backlog}
	land, admit := map[int]time.Time{}, map[int]time.Time{}
	var members float64
	for v := range variants {
		s := obs.Summarize(evs, v, 0)
		res.QueueBuilds += s.Builds
		res.Ejected += s.Ejected
		res.RedBuilds += s.Bisects + s.RedSingles
		members += s.AvgBatch * float64(s.Builds)
		for p, t := range s.LandTimes {
			land[p] = t
		}
		for p, t := range s.AdmitTimes {
			admit[p] = t
		}
	}
	res.Landed = len(land)
	if res.QueueBuilds > 0 {
		res.AvgBatch = members / float64(res.QueueBuilds)
	}
	if res.Landed > 0 {
		res.BuildsPerMerge = float64(res.QueueBuilds) / float64(res.Landed)
	}
	if res.Ejected > 0 {
		res.RedPerEjected = float64(res.RedBuilds) / float64(res.Ejected)
	}
	var waits []time.Duration
	var inLoad, inSteady int
	steadyFrom := start.Add(time.Duration(warmupFraction * float64(genEnd.Sub(start))))
	for p, t := range land {
		if !t.After(genEnd) {
			inLoad++
			if !t.Before(steadyFrom) {
				inSteady++
			}
		}
		if a, ok := admit[p]; ok && !t.Before(a) {
			waits = append(waits, t.Sub(a))
		}
	}
	res.PerHrDuringLoad = float64(inLoad) / genEnd.Sub(start).Hours()
	res.PerHrSteady = float64(inSteady) / genEnd.Sub(steadyFrom).Hours()
	res.PerHrWholeRun = float64(res.Landed) / (time.Duration(res.TotalSeconds * float64(time.Second))).Hours()
	res.WaitP50s = obs.Percentile(waits, 50).Seconds()
	res.WaitP90s = obs.Percentile(waits, 90).Seconds()
	res.WaitMaxs = obs.Percentile(waits, 100).Seconds()
	r.mu.Lock()
	res.GoodNotLanded = len(r.good) - res.Landed
	for _, e := range evs {
		if e.Ev == obs.EvBuild && (r.cfg.realCI || r.built[e.SHA]) {
			res.EmulatorBuilds++
		}
	}
	res.CreateP50s = obs.Percentile(r.createLat, 50).Seconds()
	res.CreateP90s = obs.Percentile(r.createLat, 90).Seconds()
	r.mu.Unlock()
	res.APIErrors = r.c.errs.Load()
	res.APIP90ms = map[string]float64{}
	r.c.mu.Lock()
	for k, d := range r.c.lat {
		res.APIP90ms[k] = float64(obs.Percentile(d, 90)) / float64(time.Millisecond)
	}
	r.c.mu.Unlock()
	r.verify(bases, &res)
	res.Config = map[string]any{"rate_per_hr": r.cfg.rate, "bad_fraction": r.cfg.bad, "lanes": len(bases),
		"batch": r.cfg.batch, "depth": r.cfg.depth, "tier": r.cfg.tier, "ci_wall_s": r.cfg.ciWall.Seconds(),
		"poll_s": r.cfg.poll.Seconds(), "max_wait_s": r.cfg.maxWait.Seconds(), "load_s": r.cfg.gen.Seconds(),
		"seed": r.cfg.seed, "integrate": r.cfg.integrate, "queue_args": r.cfg.extra}
	return res
}

// verify counts files on each landing branch straight from the forge, so the
// landed total does not rest on the queue's own log.
func (r *run) verify(bases []string, res *Result) {
	for _, b := range bases {
		var br struct {
			Commit struct {
				ID string `json:"id"`
			} `json:"commit"`
		}
		if _, err := r.c.do("GET", r.p("/branches/"+url.PathEscape(b)), nil, &br); err != nil {
			continue
		}
		for page := 1; ; page++ {
			var t struct {
				Tree []struct {
					Path string `json:"path"`
					Type string `json:"type"`
				} `json:"tree"`
			}
			q := fmt.Sprintf("?recursive=true&per_page=%d&page=%d", treePage, page)
			if _, err := r.c.do("GET", r.p("/git/trees/"+br.Commit.ID+q), nil, &t); err != nil {
				break
			}
			for _, e := range t.Tree {
				switch {
				case e.Type != "blob":
				case strings.HasPrefix(e.Path, "good/pr-"):
					res.GoodFilesOnBase++
				case strings.HasPrefix(e.Path, "bad/"):
					res.BadFilesOnBase++
				}
			}
			if len(t.Tree) < treePage {
				break
			}
		}
	}
}
