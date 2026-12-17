package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ghapp"
	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
	"github.com/hivecommons/buzzsaw/internal/mergeq/github"
	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
	"github.com/hivecommons/buzzsaw/internal/mergeq/shadow"
)

const queueUsage = `Usage:
  buzzsaw queue run     -repo OWNER/REPO -base BRANCH   run the queue for real (-forge github|forgejo|gitea|gitlab, temp branches)
  buzzsaw queue shadow  -repo OWNER/REPO -base BRANCH   run virtual queues read-only against a live repo
  buzzsaw queue report  -events FILE                    summarise an event log (optionally compare with real merges)

Run "buzzsaw queue <sub> -h" for flags.
`

const (
	defaultPoll          = 30 * time.Second
	defaultMaxWait       = 2 * time.Minute
	defaultCIWall        = 12 * time.Minute
	defaultCIMinutes     = 135.0
	statsEvery           = time.Minute
	defaultCacheTTL      = 20 * time.Second
	variantFields        = 3
	metricsHeaderTimeout = 5 * time.Second
)

func runQueue(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, queueUsage)
		return 2
	}
	switch args[0] {
	case "run":
		return runQueueLive(args[1:], stdout, stderr)
	case "shadow":
		return runQueueShadow(args[1:], stdout, stderr)
	case "report":
		return runQueueReport(args[1:], stdout, stderr)
	}
	fmt.Fprint(stderr, queueUsage)
	return 2
}

type queueFlags struct {
	forgeName, repo, base, tokenEnv, events, label, admit, required, holds, prefix, apiURL string
	exclude, routes, codeowners                                                            string
	trigger, triggerURL, triggerSecretEnv, triggerTokenEnv, triggerWorkflow                string
	allowForks, adaptive, parallel, integrate                                              bool
	tier, metricsAddr, appKeyFile                                                          string
	appID, appInstall                                                                      int64
	batch, depth, minBatch, lanes                                                          int
	poll, maxWait, duration                                                                time.Duration
}

func (q *queueFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&q.forgeName, "forge", forges.GitHub, "git host: "+strings.Join(forges.Names(), ", "))
	fs.StringVar(&q.repo, "repo", "", "repository as OWNER/REPO (required)")
	fs.StringVar(&q.base, "base", "main", "base branch the queue lands on")
	fs.StringVar(&q.tokenEnv, "token-env", "", "environment variable holding the API token (default per forge: GITHUB_TOKEN, FORGEJO_TOKEN, GITEA_TOKEN)")
	fs.StringVar(&q.apiURL, "api-url", "", "API base URL (GitHub Enterprise: https://host/api/v3; Forgejo/Gitea: https://host/api/v1; env "+forges.URLEnv+")")
	fs.StringVar(&q.events, "events", "-", "event log file, JSON lines ('-' for stdout)")
	fs.StringVar(&q.label, "label", "queue", "admission label")
	fs.StringVar(&q.admit, "admit-labels", "", "comma list; a PR is admitted when it has all of them (replaces -label)")
	fs.StringVar(&q.required, "required-checks", "", "comma list of check names that must exist and pass on a build")
	fs.StringVar(&q.holds, "hold-labels", "hold", "comma list of labels that hold a PR")
	fs.StringVar(&q.prefix, "ref-prefix", "buzzsaw/queue", "temporary branch prefix")
	fs.StringVar(&q.exclude, "exclude-branches", "sync/,topup/", "GitHub: comma list of head branch prefixes never queued (forward-merge PRs); empty disables")
	fs.StringVar(&q.trigger, "trigger", citrigger.KindNoop, "how CI is told to build a temp branch: "+strings.Join(citrigger.Kinds(), ", ")+" (noop relies on push-triggered CI)")
	fs.StringVar(&q.triggerURL, "trigger-url", "", "webhook or Tekton EventListener URL")
	fs.StringVar(&q.triggerSecretEnv, "trigger-secret-env", "", "environment variable holding the HMAC secret for webhook and tekton")
	fs.StringVar(&q.triggerTokenEnv, "trigger-token-env", "", "environment variable holding the trigger token (github-actions or gitlab API token, default the forge token; tekton bearer token, no default: the forge token is never sent to an EventListener)")
	fs.StringVar(&q.triggerWorkflow, "trigger-workflow", "", "github-actions: workflow file name or ID that declares workflow_dispatch")
	fs.BoolVar(&q.integrate, "integrate", false, "alias for -integration")
	fs.BoolVar(&q.allowForks, "allow-forks", false, "GitHub: also admit PRs from forks (default: same-repo PRs only)")
	fs.StringVar(&q.tier, "tier", "", "preset sized for a yearly volume ("+strings.Join(mergeq.TierNames(), ", ")+"); -batch, -depth and -lanes override it; see docs/design-merge-queue.md for what is simulated")
	fs.IntVar(&q.lanes, "lanes", 1, "run this many lanes routed by PR number, each landing on its own branch BASE-lane-i; PRs must target the lane branch; lane branches reach the trunk only with -integration")
	fs.StringVar(&q.routes, "routes", "", "routing table file replacing -lanes: lines of 'PATTERN LANE' route by the files a PR touches (with -codeowners: 'OWNER LANE', routing by ownership); the '*' line names the lane taking PRs that touch several lanes; lanes land on BASE-lane-NAME, so create those branches first")
	fs.StringVar(&q.codeowners, "codeowners", "", "CODEOWNERS file consulted with -routes to route each PR by the owners of its files")
	fs.BoolVar(&q.integrate, "integration", false, "with lanes, merge the lane branches into -base through an integration queue")
	fs.BoolVar(&q.adaptive, "adaptive-batch", false, "halve the batch target after a red batch, grow it by one after each landing")
	fs.IntVar(&q.minBatch, "min-batch", 1, "floor for -adaptive-batch")
	fs.BoolVar(&q.parallel, "parallel-bisect", false, "build both halves of a red batch at once on the base tip")
	fs.StringVar(&q.metricsAddr, "metrics-addr", "", "serve Prometheus metrics at /metrics on this address (for example :9102)")
	fs.Int64Var(&q.appID, "app-id", envInt64(appIDEnv), "GitHub: App id; with -app-key-file the queue mints and refreshes installation tokens scoped to -repo (env "+appIDEnv+")")
	fs.Int64Var(&q.appInstall, "app-installation-id", envInt64(appInstallEnv), "GitHub: installation id (default: discovered from -repo)")
	fs.StringVar(&q.appKeyFile, "app-key-file", os.Getenv(appKeyEnv), "GitHub: App private key PEM file (env "+appKeyEnv+")")
	fs.IntVar(&q.batch, "batch", 6, "max PRs per batch (B)")
	fs.IntVar(&q.depth, "depth", 5, "max concurrent speculative batches (D)")
	fs.DurationVar(&q.poll, "poll", defaultPoll, "reconcile interval")
	fs.DurationVar(&q.maxWait, "max-wait", defaultMaxWait, "flush a short batch after its oldest PR waited this long")
	fs.DurationVar(&q.duration, "duration", 0, "stop after this long (0 runs until interrupted)")
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

const (
	appIDEnv      = "BUZZSAW_APP_ID"
	appInstallEnv = "BUZZSAW_APP_INSTALLATION_ID"
	appKeyEnv     = "BUZZSAW_APP_KEY_FILE"
)

func envInt64(name string) int64 {
	n, _ := strconv.ParseInt(os.Getenv(name), 10, 64)
	return n
}

// queueAppPermissions is the least privilege the queue needs on the repository.
var queueAppPermissions = map[string]string{"contents": "write", "pull_requests": "write", "issues": "write",
	"checks": "read", "statuses": "read", "metadata": "read"}

// tokenSource returns a refreshing App token source, or nil when no App is configured.
func (q *queueFlags) tokenSource() (func(context.Context) (string, error), error) {
	if q.appID == 0 {
		return nil, nil
	}
	if q.forgeName != "" && q.forgeName != forges.GitHub {
		return nil, fmt.Errorf("-app-id is GitHub only")
	}
	key, err := os.ReadFile(q.appKeyFile)
	if err != nil {
		return nil, fmt.Errorf("-app-key-file: %w", err)
	}
	src, err := ghapp.New(ghapp.Config{AppID: q.appID, InstallationID: q.appInstall, Repo: q.repo,
		Permissions: queueAppPermissions, BaseURL: forges.ResolveURL(q.apiURL), Key: key})
	if err != nil {
		return nil, err
	}
	return src.Token, nil
}

func (q *queueFlags) options(dry bool) forges.Options {
	env := q.tokenEnv
	if env == "" {
		env = forges.DefaultTokenEnv(q.forgeName)
	}
	return forges.Options{Forge: q.forgeName, Repo: q.repo, APIURL: q.apiURL, Token: os.Getenv(env), DryRun: dry,
		Labels:          policy.Labels{Queue: q.label, AdmitAll: split(q.admit), RequiredChecks: split(q.required), Hold: split(q.holds)},
		ExcludeBranches: split(q.exclude), AllowForks: q.allowForks,
		// File lists cost one request per listed PR per tick, so only the
		// live queue fetches them, and only when a routing table needs them.
		FetchFiles: q.routes != "" && !dry}
}

// queueConfig applies -tier, then explicit -batch, -depth and -lanes, then the
// tuning flags. It returns the lane count and the resolved tier, nil when no
// -tier was given.
func (q *queueFlags) queueConfig(fs *flag.FlagSet, trig citrigger.Trigger) (mergeq.Config, int, *mergeq.Tier, error) {
	cfg := mergeq.Config{Base: q.base, BatchSize: q.batch, Depth: q.depth, MaxWait: q.maxWait, RefPrefix: q.prefix,
		Now: time.Now, Trigger: trig, AdaptiveBatch: q.adaptive, MinBatch: q.minBatch, ParallelBisect: q.parallel}
	lanes := q.lanes
	if lanes < 1 {
		return cfg, 0, nil, fmt.Errorf("-lanes must be at least 1, got %d", lanes)
	}
	if q.tier == "" {
		return cfg, lanes, nil, nil
	}
	t, err := mergeq.TierByName(q.tier)
	if err != nil {
		return cfg, lanes, nil, err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	b, d := cfg.BatchSize, cfg.Depth
	cfg = t.Apply(cfg)
	if set["batch"] {
		cfg.BatchSize = b
	}
	if set["depth"] {
		cfg.Depth = d
	}
	if !set["lanes"] {
		lanes = t.Lanes // the tier's lane count unless -lanes was set explicitly
	}
	return cfg, lanes, &t, nil
}

// serveMetrics exposes the queue's counters until ctx ends; write renders the
// exposition, for one queue or one endpoint shared by lanes.
func serveMetrics(ctx context.Context, addr string, write func(io.Writer), stderr io.Writer) {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		write(w)
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: metricsHeaderTimeout}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(stderr, "metrics:", err)
		}
	}()
}

func (q *queueFlags) openTrigger() (citrigger.Trigger, error) {
	// The forge token must never default into a Tekton trigger: Tekton sends
	// it as a bearer token to the EventListener URL, which is not the forge
	// and may not even be HTTPS. github-actions and gitlab are forge API
	// callers, so they keep the forge-token default; Tekton requires an
	// explicit -trigger-token-env.
	var tok string
	if q.trigger != citrigger.KindTekton {
		tok = os.Getenv(forges.DefaultTokenEnv(q.forgeName))
		if q.tokenEnv != "" {
			tok = os.Getenv(q.tokenEnv)
		}
	}
	if q.triggerTokenEnv != "" {
		tok = os.Getenv(q.triggerTokenEnv)
	}
	var secret string
	if q.triggerSecretEnv != "" {
		secret = os.Getenv(q.triggerSecretEnv)
	}
	return citrigger.Open(citrigger.Options{Kind: q.trigger, Repo: q.repo, URL: q.triggerURL, Secret: secret,
		Token: tok, Workflow: q.triggerWorkflow, APIURL: q.apiURL})
}

func (q *queueFlags) adapter(dry bool) (forge.Forge, error) {
	o := q.options(dry)
	ts, err := q.tokenSource()
	if err != nil {
		return nil, err
	}
	o.TokenSource = ts
	return forges.Open(o)
}

// githubAdapter is for shadow mode, which reads GitHub-specific PR history.
func (q *queueFlags) githubAdapter() (*github.Forge, error) {
	f, err := q.adapter(true)
	if err != nil {
		return nil, err
	}
	g, ok := f.(*github.Forge)
	if !ok {
		return nil, fmt.Errorf("queue shadow supports -forge github only, not %s", q.forgeName)
	}
	return g, nil
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func openEvents(path string, stdout io.Writer) (io.Writer, func(), error) {
	if path == "-" {
		return &lockedWriter{w: stdout}, func() {}, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, nil, err
	}
	return &lockedWriter{w: f}, func() { f.Close() }, nil
}

// ticker is one queue the loop drives: a lane queue or the integration queue.
type ticker interface {
	Tick(context.Context) error
	Stats() mergeq.Stats
	InFlight() int
}

// loop ticks t until ctx ends. Transient errors are logged and retried.
func loop(ctx context.Context, t ticker, rec *obs.Recorder, poll time.Duration, stderr io.Writer) {
	nextStats := time.Time{}
	for {
		if err := t.Tick(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(stderr, "%s tick: %v\n", rec.Variant, err)
		}
		if now := time.Now(); !now.Before(nextStats) {
			s := t.Stats()
			rec.Log(obs.Event{Ev: obs.EvStats, Detail: fmt.Sprintf(
				"inflight=%d builds=%d landed=%d ejected=%d bisects=%d invalidations=%d moved=%d",
				t.InFlight(), s.BatchesBuilt, s.Landed, s.Ejected, s.Bisects, s.Invalidations, s.BaseMovedCount)})
			nextStats = now.Add(statsEvery)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(poll):
		}
	}
}

func withDuration(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d > 0 {
		return context.WithTimeout(ctx, d)
	}
	return context.WithCancel(ctx)
}

// laneDefs names lane i's landing branch BASE-lane-i. The dash keeps the ref
// outside BASE's namespace: git cannot store refs/heads/BASE-lane-0 under a
// branch refs/heads/BASE, so a slash would collide with the trunk branch.
func laneDefs(base string, n int) []mergeq.Lane {
	defs := make([]mergeq.Lane, n)
	for i := range defs {
		defs[i] = mergeq.Lane{Name: mergeq.LaneName(i), Base: base + "-" + mergeq.LaneName(i)}
	}
	return defs
}

// namedLaneDefs names lane NAME's landing branch BASE-lane-NAME, for lanes a
// routing table names.
func namedLaneDefs(base string, names []string) []mergeq.Lane {
	defs := make([]mergeq.Lane, len(names))
	for i, n := range names {
		defs[i] = mergeq.Lane{Name: n, Base: base + "-lane-" + n}
	}
	return defs
}

// checkLaneBases fails fast when a lane's landing branch does not exist. The
// operator creates the lane branches at the trunk tip; buzzsaw never merges
// them into the trunk unless -integrate runs the integration lane.
func checkLaneBases(ctx context.Context, f forge.Forge, trunk string, defs []mergeq.Lane) error {
	for _, d := range defs {
		if _, err := f.BaseTip(ctx, d.Base); err != nil {
			return fmt.Errorf("cannot read lane branch %s (%v); if it does not exist, create it at the trunk tip first, for example: git push origin %s:refs/heads/%s; PRs merged by a lane land on its lane branch, which reaches %s only with -integration",
				d.Base, err, trunk, d.Base, trunk)
		}
	}
	return nil
}

// startLanes runs one queue per lane until ctx ends. Each lane's events carry
// the lane name as the variant, so one event log and one report cover every
// lane. The returned function waits for the lanes to stop.
func startLanes(ctx context.Context, f forge.Forge, route mergeq.Router, defs []mergeq.Lane, cfg mergeq.Config, w io.Writer, poll time.Duration, stderr io.Writer) (*mergeq.Partitioned, func(), error) {
	recs := make(map[string]*obs.Recorder, len(defs))
	for _, d := range defs {
		recs[d.Name] = obs.NewRecorder(f, w, d.Name)
	}
	p, err := mergeq.NewPartitionedFunc(func(l mergeq.Lane) forge.Forge { return recs[l.Name] },
		route, defs, cfg)
	if err != nil {
		return nil, nil, err
	}
	var wg sync.WaitGroup
	for i, d := range defs {
		wg.Add(1)
		go func(i int, rec *obs.Recorder) {
			defer wg.Done()
			loop(ctx, p.Queue(i), rec, poll, stderr)
		}(i, recs[d.Name])
	}
	return p, wg.Wait, nil
}

// laneNameRe keeps routing-table lane names safe inside branch names.
var laneNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)

// routingTable is a parsed -routes file: the entries route by path (or, with
// -codeowners, the owners map routes by ownership), mixed is the lane that
// takes PRs touching several lanes, and lanes lists the distinct lane names.
type routingTable struct {
	entries []mergeq.PathPatternRule
	owners  map[string]string
	mixed   string
	lanes   []string
}

// parseRoutes reads a -routes file. Without -codeowners each line is
// "PATTERN LANE"; with it, each line is "OWNER LANE". One "*" line is required
// and names the mixed lane. Lane names must be branch-safe, since each lane
// lands on BASE-lane-NAME.
func parseRoutes(path, codeowners string) (*routingTable, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	t := &routingTable{owners: map[string]string{}}
	seen := map[string]bool{}
	mixedLines := 0
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("%s: line %q: want two fields, PATTERN or OWNER, then LANE", path, line)
		}
		key, lane := fields[0], fields[1]
		if !laneNameRe.MatchString(lane) {
			return nil, fmt.Errorf("%s: lane name %q must be letters, digits and dashes", path, lane)
		}
		if key == "*" {
			t.mixed, mixedLines = lane, mixedLines+1
		} else if codeowners != "" {
			t.owners[key] = lane
		} else {
			t.entries = append(t.entries, mergeq.PathPatternRule{Pattern: key, Lane: lane})
		}
		if !seen[lane] {
			seen[lane] = true
			t.lanes = append(t.lanes, lane)
		}
	}
	if mixedLines != 1 {
		return nil, fmt.Errorf("%s: want exactly one '*' line naming the lane for PRs that touch several lanes, got %d", path, mixedLines)
	}
	sort.Strings(t.lanes)
	return t, nil
}

// routerFor builds the router a routing table describes: by path, or by
// CODEOWNERS ownership when -codeowners is set.
func (q *queueFlags) routerFor(t *routingTable) (mergeq.Router, error) {
	if q.codeowners == "" {
		return mergeq.ByPathPatterns(t.entries, t.mixed), nil
	}
	data, err := os.ReadFile(q.codeowners)
	if err != nil {
		return nil, err
	}
	rules := mergeq.ParseCodeowners(string(data))
	return mergeq.ByCodeowners(rules, func(owner string) string { return t.owners[owner] }, t.mixed), nil
}

func runQueueLive(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("queue run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var qf queueFlags
	qf.register(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	f, err := qf.adapter(false)
	if err != nil {
		fmt.Fprintln(stderr, "queue run:", err)
		return 2
	}
	trig, err := qf.openTrigger()
	if err != nil {
		fmt.Fprintln(stderr, "queue run:", err)
		return 2
	}
	w, closeFn, err := openEvents(qf.events, stdout)
	if err != nil {
		fmt.Fprintln(stderr, "queue run:", err)
		return 1
	}
	defer closeFn()
	cfg, lanes, tier, err := qf.queueConfig(fs, trig)
	if err != nil {
		fmt.Fprintln(stderr, "queue run:", err)
		return 2
	}
	if tier != nil {
		fmt.Fprintf(stderr, "queue run: tier %s: %s\n", tier.Name, tier.Status)
	}
	table, err := parseRoutes(qf.routes, qf.codeowners)
	if err != nil {
		fmt.Fprintln(stderr, "queue run:", err)
		return 2
	}
	if table != nil {
		set := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
		if set["lanes"] {
			fmt.Fprintln(stderr, "queue run: -routes replaces -lanes; the lanes come from the routing table")
			return 2
		}
	}
	ctx, stop := signalContext()
	defer stop()
	ctx, cancel := withDuration(ctx, qf.duration)
	defer cancel()
	var route mergeq.Router
	var defs []mergeq.Lane
	switch {
	case table != nil:
		defs = namedLaneDefs(qf.base, table.lanes)
		if route, err = qf.routerFor(table); err != nil {
			fmt.Fprintln(stderr, "queue run:", err)
			return 2
		}
	case lanes > 1:
		defs = laneDefs(qf.base, lanes)
		route = mergeq.ByNumber(lanes)
	}
	if qf.integrate && len(defs) == 0 {
		fmt.Fprintln(stderr, "queue run: -integration needs lanes: -lanes N or -routes FILE")
		return 2
	}
	if len(defs) > 0 {
		if err := checkLaneBases(ctx, f, qf.base, defs); err != nil {
			fmt.Fprintln(stderr, "queue run:", err)
			return 2
		}
		var integ *mergeq.Integrator
		var irec *obs.Recorder
		if qf.integrate {
			irec = obs.NewRecorder(f, w, "integration")
			integ, err = mergeq.NewIntegrator(irec, qf.base, defs, cfg)
			if err != nil {
				fmt.Fprintln(stderr, "queue run:", err)
				return 2
			}
		}
		p, wait, err := startLanes(ctx, f, route, defs, cfg, w, qf.poll, stderr)
		if err != nil {
			fmt.Fprintln(stderr, "queue run:", err)
			return 2
		}
		if integ != nil {
			done := make(chan struct{})
			go func() {
				defer close(done)
				loop(ctx, integ, irec, qf.poll, stderr)
			}()
			defer func() {
				cancel()
				<-done
			}()
		}
		if qf.metricsAddr != "" {
			pp, ii := p, integ
			serveMetrics(ctx, qf.metricsAddr, func(w io.Writer) {
				snaps := make([]mergeq.LabelledSnapshot, 0, len(defs)+1)
				for i, d := range defs {
					snaps = append(snaps, mergeq.LabelledSnapshot{Lane: d.Name, Snap: pp.Queue(i).Snapshot()})
				}
				if ii != nil {
					snaps = append(snaps, mergeq.LabelledSnapshot{Lane: "integration", Snap: ii.Snapshot()})
				}
				mergeq.WriteSnapshots(w, snaps)
			}, stderr)
		}
		wait()
		return 0
	}
	rec := obs.NewRecorder(f, w, "live")
	q := mergeq.New(rec, cfg)
	if qf.metricsAddr != "" {
		serveMetrics(ctx, qf.metricsAddr, func(w io.Writer) { q.Snapshot().WritePrometheus(w, "") }, stderr)
	}
	loop(ctx, q, rec, qf.poll, stderr)
	return 0
}

type variant struct {
	name     string
	b, d     int
	failRate float64
}

// parseVariants reads "B:D:failrate" triples, for example "6:5:0,1:4:0,6:5:0.02".
func parseVariants(s string) ([]variant, error) {
	var out []variant
	for _, v := range split(s) {
		p := strings.Split(v, ":")
		if len(p) != variantFields {
			return nil, fmt.Errorf("variant %q: want B:D:failrate", v)
		}
		b, e1 := strconv.Atoi(p[0])
		d, e2 := strconv.Atoi(p[1])
		fr, e3 := strconv.ParseFloat(p[2], 64)
		if e1 != nil || e2 != nil || e3 != nil || b < 1 || d < 1 || fr < 0 || fr > 1 {
			return nil, fmt.Errorf("variant %q is invalid", v)
		}
		out = append(out, variant{name: fmt.Sprintf("B%dD%df%s", b, d, p[2]), b: b, d: d, failRate: fr})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no variants")
	}
	return out, nil
}

func runQueueShadow(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("queue shadow", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var qf queueFlags
	qf.register(fs)
	variants := fs.String("variants", "6:5:0,1:4:0", "comma list of B:D:failrate virtual queues")
	headChecks := fs.String("head-checks", "", "comma list of check names that must be green on a PR head (default: every check)")
	ciWall := fs.Duration("ci-wall", defaultCIWall, "wall time of one virtual build")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	vs, err := parseVariants(*variants)
	if err != nil {
		fmt.Fprintln(stderr, "queue shadow:", err)
		return 2
	}
	f, err := qf.githubAdapter()
	if err != nil {
		fmt.Fprintln(stderr, "queue shadow:", err)
		return 2
	}
	w, closeFn, err := openEvents(qf.events, stdout)
	if err != nil {
		fmt.Fprintln(stderr, "queue shadow:", err)
		return 1
	}
	defer closeFn()
	ctx, stop := signalContext()
	defer stop()
	ctx, cancel := withDuration(ctx, qf.duration)
	defer cancel()
	src := shadow.NewSource(f, defaultCacheTTL)
	src.HeadChecks = split(*headChecks)
	var wg sync.WaitGroup
	for _, v := range vs {
		sf := shadow.New(src, shadow.Config{CIWall: *ciWall, FailRate: v.failRate})
		rec := obs.NewRecorder(sf, w, v.name)
		q := mergeq.New(rec, mergeq.Config{Base: qf.base, BatchSize: v.b, Depth: v.d, MaxWait: qf.maxWait,
			RefPrefix: qf.prefix, Now: time.Now})
		wg.Add(1)
		go func() {
			defer wg.Done()
			loop(ctx, q, rec, qf.poll, stderr)
		}()
	}
	wg.Wait()
	return 0
}

func runQueueReport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("queue report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	events := fs.String("events", "", "event log file (required)")
	ciMin := fs.Float64("ci-minutes", defaultCIMinutes, "runner minutes of one full build")
	repo := fs.String("repo", "", "compare with PRs actually merged in OWNER/REPO")
	base := fs.String("base", "main", "base branch for the comparison")
	tokenEnv := fs.String("token-env", "GITHUB_TOKEN", "environment variable holding the API token")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *events == "" {
		fmt.Fprintln(stderr, "queue report: -events is required")
		return 2
	}
	fh, err := os.Open(*events)
	if err != nil {
		fmt.Fprintln(stderr, "queue report:", err)
		return 1
	}
	defer fh.Close()
	evs, err := obs.Read(fh)
	if err != nil {
		fmt.Fprintln(stderr, "queue report:", err)
		return 1
	}
	var sums []obs.Summary
	for _, v := range obs.Variants(evs) {
		sums = append(sums, obs.Summarize(evs, v, *ciMin))
	}
	fmt.Fprint(stdout, obs.Markdown(sums))
	fmt.Fprintln(stdout, "\nPercentiles (TTM p50, p90) use rank ceil(n*p/100) on sorted samples, so p50 of 4 samples is the 2nd value.")
	if *repo == "" || len(evs) == 0 {
		return 0
	}
	first, last := evs[0].T, evs[len(evs)-1].T
	f := github.New(github.Config{Token: os.Getenv(*tokenEnv), Repo: *repo, DryRun: true})
	ctx, stop := signalContext()
	defer stop()
	merged, err := f.MergedSince(ctx, *base, first)
	if err != nil {
		fmt.Fprintln(stderr, "queue report:", err)
		return 1
	}
	fmt.Fprint(stdout, compare(sums, merged, first, last))
	return 0
}

// compare lines the virtual landings up against what was really merged.
func compare(sums []obs.Summary, merged []github.PRInfo, first, last time.Time) string {
	hours := last.Sub(first).Hours()
	actual := map[int]time.Time{}
	var inWindow int
	for _, m := range merged {
		if m.MergedAt.After(last) {
			continue
		}
		actual[m.Number] = m.MergedAt
		inWindow++
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nActual merges into the base in the window: %d (%.1f/hr over %.2f h)\n\n", inWindow, float64(inWindow)/hours, hours)
	b.WriteString("| Variant | PRs landed in both | Virtual earlier | Virtual later | Median virtual minus actual | Actual TTM p50 | Actual TTM p90 |\n|---|---|---|---|---|---|---|\n")
	for _, s := range sums {
		var deltas, ttm []time.Duration
		var early, late int
		for n, l := range s.LandTimes {
			a, ok := actual[n]
			if !ok {
				continue
			}
			d := l.Sub(a)
			deltas = append(deltas, d)
			if d < 0 {
				early++
			} else {
				late++
			}
			if ad, ok := s.AdmitTimes[n]; ok && !a.Before(ad) {
				ttm = append(ttm, a.Sub(ad))
			}
		}
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %s | %s | %s |\n", s.Variant, len(deltas), early, late,
			obs.Percentile(deltas, 50).Round(time.Second), obs.Percentile(ttm, 50).Round(time.Second),
			obs.Percentile(ttm, 90).Round(time.Second))
	}
	return b.String()
}
