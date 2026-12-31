package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/envknob"
	"github.com/hivecommons/buzzsaw/internal/ghapp"
	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgejo"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
	"github.com/hivecommons/buzzsaw/internal/mergeq/github"
	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
	"github.com/hivecommons/buzzsaw/internal/mergeq/shadow"
	"github.com/hivecommons/buzzsaw/internal/oplog"
	"github.com/hivecommons/buzzsaw/internal/procmetrics"
)

// queueUsage is the queue's top-level usage. Its -forge synopsis derives
// from the forge registry, the same table the --forge help reads, so the
// usage cannot list a forge the queue rejects.
var queueUsage = `Usage:
  buzzsaw queue run     -repo OWNER/REPO -base BRANCH   run the queue for real (-forge ` + strings.Join(forges.Names(), "|") + `, temp branches)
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
	tickErrEvery         = time.Minute
	defaultCacheTTL      = 20 * time.Second
	variantFields        = 3
	metricsHeaderTimeout = 5 * time.Second
	// healthSinceOKPolls is how many -poll intervals the /healthz probe lets
	// pass without a successful reconcile tick before it answers 503. A small
	// multiple above one tolerates a failed or slow tick (the loop retries
	// both) while a queue failing every tick still trips the probe within
	// minutes, and it scales with -poll so a healthy idle queue never trips it.
	healthSinceOKPolls = 3
)

// metricsRetryMin and metricsRetryMax bound the backoff between attempts
// to bind the metrics listener when it fails (for example, port in use).
// They are variables, not constants, so tests can shrink the first retry
// to milliseconds instead of waiting out the production backoff; a run
// keeps whatever values were in effect when serveMetrics captured them.
var (
	metricsRetryMin = time.Second
	metricsRetryMax = time.Minute
)

// newLogger returns the operational logger on stderr: leveled key=value
// lines at the level BUZZSAW_LOG_LEVEL names (info by default), so a queue
// run's failures carry a severity and its verbosity is a tunable.
func newLogger(stderr io.Writer) *slog.Logger { return oplog.New(stderr, oplog.Level()) }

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
	exclude, admitAny, labelProfile                                                        string
	labels                                                                                 policy.Labels
	trigger, triggerURL, triggerSecretEnv, triggerTokenEnv, triggerWorkflow                string
	allowForks, adaptive, parallel, integrate, isolate, gitMerge                           bool
	tier, metricsAddr, appKeyFile                                                          string
	hiveURL, hiveTokenEnv                                                                  string
	minHeadroom                                                                            float64
	appID, appInstall                                                                      int64
	batch, depth, minBatch, lanes, fanout, maxBisect, isoSlots                             int
	poll, maxWait, duration, listCache                                                     time.Duration
	eventsRotateBytes                                                                      int64
	eventsRotateKeep                                                                       int
	// token caches the forge token, resolved once by forgeToken.
	token         string
	tokenResolved bool
	// set names the flags the operator passed explicitly (flag.FlagSet.Visit
	// after Parse), so options() can tell a per-forge flag set for a forge
	// that ignores it, which forges.Open rejects, from the flag's default
	// value, which must stay silent.
	set map[string]bool
}

func (q *queueFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&q.forgeName, "forge", forges.GitHub, "git host: "+strings.Join(forges.Names(), ", "))
	fs.StringVar(&q.repo, "repo", "", "repository as OWNER/REPO (required)")
	fs.StringVar(&q.base, "base", "main", "base branch the queue lands on")
	fs.StringVar(&q.tokenEnv, "token-env", "", "environment variable holding the API token (default per forge: GITHUB_TOKEN then GH_TOKEN then gh auth token, FORGEJO_TOKEN, GITEA_TOKEN, GITLAB_TOKEN)")
	fs.StringVar(&q.apiURL, "api-url", "", "API base URL (GitHub Enterprise: https://host/api/v3; Forgejo/Gitea: https://host/api/v1; env "+forges.URLEnv+")")
	fs.DurationVar(&q.listCache, "list-cache", 0, "Forgejo/Gitea only: share one open pull request list between lanes for this long (0 lists once per lane tick)")
	fs.BoolVar(&q.gitMerge, "git-merge", false, "Forgejo/Gitea only: build each batch with the git binary and push it (needs push access) instead of one scratch pull request per member; falls back to pull requests on git errors")
	fs.StringVar(&q.events, "events", "-", "event log file, JSON lines ('-' for stdout)")
	fs.Int64Var(&q.eventsRotateBytes, "events-rotate-bytes", defaultEventsRotateBytes, "rotate the -events file once it reaches this many bytes (0 never rotates): the old file is renamed FILE-TIMESTAMP and writing continues in a fresh file")
	fs.IntVar(&q.eventsRotateKeep, "events-rotate-keep", defaultEventsRotateKeep, "rotated event files to keep, oldest deleted beyond that (queue report reads the current file; rotated files can be fed to it by hand)")
	fs.StringVar(&q.label, "label", "queue", "admission label")
	fs.StringVar(&q.admit, "admit-labels", "", "comma list; a PR is admitted when it has all of them (replaces -label and -admit-any-labels)")
	fs.StringVar(&q.admitAny, "admit-any-labels", "", "comma list; a PR is admitted when it has any one of them (replaces -label)")
	fs.StringVar(&q.labelProfile, "label-profile", "", "map another governor's labels onto admission and hold ("+strings.Join(policy.ProfileNames(), ", ")+"); hive admits "+policy.HiveActionableLabel+" or "+policy.HiveClaimedLabel+" and holds "+policy.HiveNeedsHumanLabel+", "+policy.HiveNeedsDecisionLabel+", "+policy.HiveHoldLabel+"; explicit label flags override it")
	fs.StringVar(&q.required, "required-checks", "", "comma list of check names that must exist and pass on a build")
	fs.StringVar(&q.holds, "hold-labels", "hold", "comma list of labels that hold a PR")
	fs.StringVar(&q.prefix, "ref-prefix", "buzzsaw/queue", "temporary branch prefix")
	fs.StringVar(&q.exclude, "exclude-branches", "sync/,topup/", "GitHub: comma list of head branch prefixes never queued (forward-merge PRs); empty disables")
	fs.StringVar(&q.trigger, "trigger", citrigger.KindNoop, "how CI is told to build a temp branch: "+strings.Join(citrigger.Kinds(), ", ")+" (noop relies on push-triggered CI)")
	fs.StringVar(&q.triggerURL, "trigger-url", "", "webhook or Tekton EventListener URL")
	fs.StringVar(&q.triggerSecretEnv, "trigger-secret-env", "", "environment variable holding the HMAC secret for webhook and tekton")
	fs.StringVar(&q.triggerTokenEnv, "trigger-token-env", "", "environment variable holding the trigger token (github-actions or gitlab API token, default the forge token; tekton bearer token, no default: the forge token is never sent to an EventListener)")
	fs.StringVar(&q.triggerWorkflow, "trigger-workflow", "", "github-actions: workflow file name or ID that declares workflow_dispatch")
	fs.BoolVar(&q.integrate, "integrate", false, "with lanes: also run the integration lane, which merges the lane branches into the trunk through a CI-tested temporary branch")
	fs.BoolVar(&q.allowForks, "allow-forks", false, "GitHub: also admit PRs from forks (default: same-repo PRs only)")
	fs.StringVar(&q.tier, "tier", "", "preset sized for a yearly volume ("+strings.Join(mergeq.TierNames(), ", ")+"); -batch, -depth and -lanes override it; see docs/design-merge-queue.md for what is simulated")
	fs.IntVar(&q.lanes, "lanes", 1, "run this many lanes routed by PR number, each landing on its own branch BASE-lane-i; PRs must target the lane branch; lane branches reach the trunk only with -integrate")
	fs.BoolVar(&q.adaptive, "adaptive-batch", false, "halve the batch target after a red batch, grow it by one after each landing")
	fs.IntVar(&q.minBatch, "min-batch", 1, "floor for -adaptive-batch")
	fs.BoolVar(&q.parallel, "parallel-bisect", false, "build both halves of a red batch at once on the base tip")
	fs.BoolVar(&q.isolate, "isolate-failures", false, "find the culprit of a red batch with isolation builds off the critical path while the PRs behind keep landing; remember heads that failed alone")
	fs.IntVar(&q.fanout, "bisect-fanout", 2, "with -isolate-failures: groups a red batch splits into")
	fs.IntVar(&q.maxBisect, "max-bisect-builds", 0, "with -isolate-failures: isolation builds per red batch before members are built one per group (0 = no cap)")
	fs.IntVar(&q.isoSlots, "isolation-slots", 0, "with -isolate-failures: concurrent isolation builds (default: -depth)")
	fs.StringVar(&q.hiveURL, "hive-url", os.Getenv(app.HiveURLEnv), "hive dashboard URL; when set, only PRs with required reviews on their current head are batched, and PRs waiting for review stay queued (read-only, env "+app.HiveURLEnv+")")
	fs.StringVar(&q.hiveTokenEnv, "hive-token-env", app.HiveTokenEnv, "environment variable holding an optional bearer token for the hive dashboard")
	fs.Float64Var(&q.minHeadroom, "review-min-headroom", review.DefaultMinHeadroomPct, "reviewer provider headroom percent under which reviews count as throttled (hive's dispatch floor)")
	fs.StringVar(&q.metricsAddr, "metrics-addr", "", "serve Prometheus metrics at /metrics and the /healthz tick-health probe on this address (for example :9102); set it for any supervised queue run, since the probe target exists only here")
	fs.Int64Var(&q.appID, "app-id", envknob.NonNegativeInt64(appIDEnv, 0), "GitHub: App id; with -app-key-file the queue mints and refreshes installation tokens scoped to -repo (env "+appIDEnv+")")
	fs.Int64Var(&q.appInstall, "app-installation-id", envknob.NonNegativeInt64(appInstallEnv, 0), "GitHub: installation id (default: discovered from -repo)")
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
		Permissions: queueAppPermissions, BaseURL: forges.ResolveURL(q.apiURL), Key: key, Log: oplog.Warnf})
	if err != nil {
		return nil, err
	}
	return src.Token, nil
}

// resolveLabels builds the admission policy: the -label-profile mapping
// first, then every label flag the user set explicitly on top of it. Without
// a profile the flags alone decide, defaults included.
func (q *queueFlags) resolveLabels(fs *flag.FlagSet) error {
	l := policy.Labels{Queue: q.label, AdmitAll: split(q.admit), AdmitAny: split(q.admitAny),
		RequiredChecks: split(q.required), Hold: split(q.holds)}
	if q.labelProfile == "" {
		q.labels = l
		return nil
	}
	p, err := policy.Profile(q.labelProfile)
	if err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["label"] {
		p.Queue = l.Queue
	}
	if set["admit-labels"] {
		p.AdmitAll = l.AdmitAll
	}
	if set["admit-any-labels"] {
		p.AdmitAny = l.AdmitAny
	}
	if set["hold-labels"] {
		p.Hold = l.Hold
	}
	p.RequiredChecks = l.RequiredChecks
	q.labels = p
	return nil
}

// forgeToken resolves the forge API token once (forges.ResolveToken). With
// App auth the adapter mints its own tokens, so a missing forge token is only
// a warning there for the trigger; without it the queue would call the API
// unauthenticated, so the warning names that. The resolved API URL names the
// host the gh auth token fallback takes its credential for.
func (q *queueFlags) forgeToken() string {
	if q.tokenResolved {
		return q.token
	}
	q.tokenResolved = true
	tok, err := forges.ResolveToken(q.forgeName, q.tokenEnv, forges.ResolveURL(q.apiURL))
	if err != nil && q.appID == 0 {
		warnNoToken("queue", err)
	}
	q.token = tok
	return tok
}

// warnNoToken logs that a command goes on without an API token.
func warnNoToken(cmd string, err error) {
	oplog.Warnf("%s: %v; calling the forge API unauthenticated (on GitHub that is 60 requests an hour, and private repositories return 404)", cmd, err)
}

// noteSetFlags records the flags the operator passed explicitly. Call it
// once after fs.Parse, before options().
func (q *queueFlags) noteSetFlags(fs *flag.FlagSet) {
	q.set = map[string]bool{}
	fs.Visit(func(f *flag.Flag) { q.set[f.Name] = true })
}

func (q *queueFlags) options(dry bool) forges.Options {
	o := forges.Options{Forge: q.forgeName, Repo: q.repo, APIURL: q.apiURL, Token: q.forgeToken(), DryRun: dry,
		Labels: q.labels, AllowForks: q.allowForks, Log: oplog.Warnf, ListCacheTTL: q.listCache, GitMerge: q.gitMerge}
	// -exclude-branches defaults to the GitHub prefix list, so it is
	// forwarded only where the forge honors it or the operator set it; an
	// explicit value on a forge that ignores it reaches forges.Open, which
	// rejects it instead of dropping it (#589).
	if forges.Normalize(q.forgeName) == forges.GitHub || q.set["exclude-branches"] {
		o.ExcludeBranches = q.excludeBranches()
	}
	return o
}

// excludeBranches wires -exclude-branches into the adapter options. The
// GitHub adapter reads a nil list as "use the default prefixes" and an empty
// non-nil slice as "exclude nothing" (github.Config), so a value the operator
// set must never collapse back to nil, which split does for values with no
// non-empty parts ("" or ","). The flag's default is the default prefix
// list, so an unset flag still passes the defaults through.
func (q *queueFlags) excludeBranches() []string {
	if prefixes := split(q.exclude); prefixes != nil {
		return prefixes
	}
	return []string{}
}

// queueConfig applies -tier, then explicit -batch, -depth and -lanes, then the
// tuning flags. It returns the lane count and the resolved tier, nil when no
// -tier was given.
func (q *queueFlags) queueConfig(fs *flag.FlagSet, trig citrigger.Trigger) (mergeq.Config, int, *mergeq.Tier, error) {
	cfg := mergeq.Config{Base: q.base, BatchSize: q.batch, Depth: q.depth, MaxWait: q.maxWait, RefPrefix: q.prefix,
		Now: time.Now, Trigger: trig, AdaptiveBatch: q.adaptive, MinBatch: q.minBatch, ParallelBisect: q.parallel,
		IsolateFailures: q.isolate, BisectFanout: q.fanout, MaxBisectBuilds: q.maxBisect, IsolationSlots: q.isoSlots}
	if q.hiveURL != "" {
		cfg.Review = &review.HiveGate{BaseURL: q.hiveURL, Repo: q.repo, Token: os.Getenv(q.hiveTokenEnv), MinHeadroomPct: q.minHeadroom}
	}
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

// A liveness check allows the first reconcile the same time as later ones.
// Readiness requires an actual success even during that startup window.
type healthProbe func(liveness bool) (bool, string)

// serveMetrics exposes the queue's counters until ctx ends; write renders the
// exposition, for one queue or one endpoint shared by lanes. health, when
// non-nil, also serves GET /healthz so a supervisor has a probe target that
// checks the run's own health signal rather than mere process liveness; nil
// registers no probe, because a /healthz that answers 200 without checking
// anything would hide exactly the failures the endpoint exists to catch (the
// queue's probe is issue 298). A listener that fails to bind is retried with
// backoff rather than dropped, so the queue never runs on unobserved for the
// rest of the run.
func serveMetrics(ctx context.Context, addr string, write func(io.Writer), health healthProbe, stderr io.Writer) {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		procmetrics.Write(w)
		forgejo.WriteScratchMetrics(w)
		ghapp.WriteMetrics(w)
		write(w)
	})
	if health != nil {
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
			ok, detail := health(r.URL.Query().Get("probe") == "liveness")
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if !ok {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprintln(w, detail)
				return
			}
			// A healthy verdict normally says just ok; a probe that is healthy
			// for a stated reason (a loop that suspended applying because its
			// guard state cannot be saved) says the reason, so an operator
			// curling the endpoint sees why the probe is not ordering a
			// restart.
			fmt.Fprintln(w, detail)
		})
	}
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: metricsHeaderTimeout}
	// The retry bounds are read here, before the goroutine below starts, so a
	// test that restores them after its run cannot race the goroutine's reads.
	retryMin, retryMax := metricsRetryMin, metricsRetryMax
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		logger := newLogger(stderr)
		backoff := retryMin
		for {
			err := srv.ListenAndServe()
			if err == nil || errors.Is(err, http.ErrServerClosed) || ctx.Err() != nil {
				return
			}
			logger.Warn("metrics listener failed; retrying", "error", err, "backoff", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, retryMax)
		}
	}()
}

type tickStatus func() (age time.Duration, succeeded bool)

// tickHealthProbe checks the oldest tick across all queues. Even a recent
// success in one lane cannot make a lane that has never succeeded ready.
func tickHealthProbe(poll time.Duration, ticks ...tickStatus) healthProbe {
	bound := poll * healthSinceOKPolls
	return func(liveness bool) (bool, string) {
		var oldest time.Duration
		allSucceeded := true
		for _, tick := range ticks {
			age, succeeded := tick()
			oldest = max(oldest, age)
			allSucceeded = allSucceeded && succeeded
		}
		if oldest > bound {
			return false, fmt.Sprintf("no successful tick for %s (bound %s, %d polls)", oldest, bound, healthSinceOKPolls)
		}
		if !liveness && !allSucceeded {
			return false, "waiting for the first successful tick on every queue"
		}
		return true, "ok"
	}
}

func laneTicks(p *mergeq.Partitioned, g *mergeq.Integrator) []tickStatus {
	var ticks []tickStatus
	for i := range p.Lanes() {
		ticks = append(ticks, p.Queue(i).TickHealth)
	}
	if g != nil {
		ticks = append(ticks, g.TickHealth)
	}
	return ticks
}

func (q *queueFlags) openTrigger() (citrigger.Trigger, error) {
	// The forge token must never default into a Tekton trigger: Tekton sends
	// it as a bearer token to the EventListener URL, which is not the forge
	// and may not even be HTTPS. github-actions and gitlab are forge API
	// callers, so they keep the forge-token default; Tekton requires an
	// explicit -trigger-token-env.
	var tok string
	if q.trigger != citrigger.KindTekton {
		tok = q.forgeToken()
	}
	if q.triggerTokenEnv != "" {
		tok = os.Getenv(q.triggerTokenEnv)
	}
	var secret string
	if q.triggerSecretEnv != "" {
		secret = os.Getenv(q.triggerSecretEnv)
	}
	return citrigger.Open(citrigger.Options{Kind: q.trigger, Repo: q.repo, URL: q.triggerURL, Secret: secret,
		Token: tok, Workflow: q.triggerWorkflow, APIURL: forges.ResolveURL(q.apiURL)})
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

// wireRecorderLogs sends a recorder's rate-limited event write failure lines
// and its merge notice failures to stderr through the leveled logger, the
// same sink and severity tick errors use, so an unwritable event log (disk
// full, volume unmounted) or a PR merged without its notice is visible even
// without scraping metrics.
func wireRecorderLogs(rec *obs.Recorder, stderr io.Writer) {
	logger := newLogger(stderr)
	rec.ErrLog = func(format string, args ...any) { logger.Error(fmt.Sprintf(format, args...)) }
	rec.CommentErrLog = func(format string, args ...any) { logger.Error(fmt.Sprintf(format, args...)) }
}

// wireGateLog sends a queue's review gate read failures, which the queue
// rate-limits to the first of a run and then one per minute, to the same
// sinks tick errors use: one leveled stderr line naming the variant and the
// cause, and one gate event in the audit log, so a queue that fails open
// (bad dashboard token, hive down, timeout) is no longer visible only as a
// rising counter.
func wireGateLog(q *mergeq.Queue, rec *obs.Recorder, stderr io.Writer) {
	logger := newLogger(stderr)
	q.ReviewGateErrLog = func(err error) {
		logger.Warn("review gate unreadable, queue failed open", "variant", rec.Variant, "error", err)
		rec.Log(obs.Event{Ev: obs.EvGate, OK: false, Detail: err.Error()})
	}
}

// wireSkippedLaneLog names each lane the integration lane gives up on, so its
// merged PRs not reaching the trunk can be traced to a lane, tip and cause.
func wireSkippedLaneLog(g *mergeq.Integrator, stderr io.Writer) {
	logger := newLogger(stderr)
	g.SkippedLaneLog = func(lane, tip, cause string) {
		logger.Warn("integration skips lane until it moves", "lane", lane, "tip", tip, "cause", cause)
	}
}

// tickErrLimiter bounds how often a queue loop writes a failed tick to the
// durable -events log: the first failure of an outage is recorded at once,
// later ones at most once per tickErrEvery (the same bound the gate event
// uses), and a successful tick resets the window.
type tickErrLimiter struct {
	now  func() time.Time
	last time.Time
}

func (l *tickErrLimiter) record(rec *obs.Recorder, err error) {
	if err == nil {
		l.last = time.Time{}
		return
	}
	if rec == nil {
		return
	}
	now := time.Now()
	if l.now != nil {
		now = l.now()
	}
	if !l.last.IsZero() && now.Before(l.last.Add(tickErrEvery)) {
		return
	}
	l.last = now
	rec.Log(obs.Event{
		Ev:     obs.EvTick,
		OK:     false,
		Detail: strings.Join(strings.Fields(err.Error()), " "),
	})
}

// loop ticks q until ctx ends. Transient errors are logged with a timestamp,
// counted in the queue's tick_errors_total, and retried.
func loop(ctx context.Context, q *mergeq.Queue, rec *obs.Recorder, poll time.Duration, stderr io.Writer) {
	logger := newLogger(stderr)
	nextStats := time.Time{}
	var tickErrs tickErrLimiter
	for {
		err := tick(ctx, q, rec, logger)
		if ctx.Err() == nil {
			if err != nil {
				logger.Error("tick failed", "variant", rec.Variant, "error", err)
			}
			tickErrs.record(rec, err)
		}
		if now := time.Now(); !now.Before(nextStats) {
			s := q.Stats()
			rec.Log(obs.Event{Ev: obs.EvStats, Detail: fmt.Sprintf(
				"inflight=%d builds=%d landed=%d ejected=%d bisects=%d invalidations=%d moved=%d",
				q.InFlight(), s.BatchesBuilt, s.Landed, s.Ejected, s.Bisects, s.Invalidations, s.BaseMovedCount)})
			nextStats = now.Add(statsEvery)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(poll):
		}
	}
}

// tick runs one queue tick. A panic on this goroutine would kill the whole
// process, taking every other lane and the -metrics-addr endpoint with it,
// so it is recovered here, logged with its stack, counted in
// tick_panics_total and returned as an error the loop retries like any transient tick failure.
func tick(ctx context.Context, q *mergeq.Queue, rec *obs.Recorder, logger *slog.Logger) (err error) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("tick panicked", "variant", rec.Variant, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			q.RecordTickPanic()
			err = fmt.Errorf("tick panicked: %v", r)
		}
	}()
	return q.Tick(ctx)
}

// integrateLoop ticks the integration lane until ctx ends. Transient errors
// are logged with a timestamp, counted in integrate_tick_errors_total, and
// retried.
func integrateLoop(ctx context.Context, g *mergeq.Integrator, rec *obs.Recorder, poll time.Duration, stderr io.Writer) {
	logger := newLogger(stderr)
	var tickErrs tickErrLimiter
	for {
		err := integrateTick(ctx, g, logger)
		if ctx.Err() == nil {
			if err != nil {
				logger.Error("integrate tick failed", "error", err)
			}
			tickErrs.record(rec, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(poll):
		}
	}
}

// integrateTick runs one integration lane tick. A panic on this goroutine
// would kill the whole process, taking every lane and the -metrics-addr
// endpoint with it, so it is recovered here, logged with its stack, counted
// in integrate_tick_panics_total, and returned as an error the loop retries
// like any transient tick failure.
func integrateTick(ctx context.Context, g *mergeq.Integrator, logger *slog.Logger) (err error) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("integrate tick panicked", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			g.RecordTickPanic()
			err = fmt.Errorf("integrate tick panicked: %v", r)
		}
	}()
	return g.Tick(ctx)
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

// checkLaneBases fails fast when a lane's landing branch does not exist. The
// operator creates the lane branches at the trunk tip; buzzsaw never merges
// them into the trunk unless -integrate runs the integration lane.
func checkLaneBases(ctx context.Context, f forge.Forge, trunk string, defs []mergeq.Lane) error {
	for _, d := range defs {
		if _, err := f.BaseTip(ctx, d.Base); err != nil {
			return fmt.Errorf("cannot read lane branch %s (%v); if it does not exist, create it at the trunk tip first, for example: git push origin %s:refs/heads/%s; PRs merged by a lane land on its lane branch, and nothing merges lane branches into %s",
				d.Base, err, trunk, d.Base, trunk)
		}
	}
	return nil
}

// startLanes runs one queue per lane until ctx ends. Each lane's events carry
// the lane name as the variant, so one event log and one report cover every
// lane. The returned function waits for the lanes to stop.
func startLanes(ctx context.Context, f forge.Forge, defs []mergeq.Lane, cfg mergeq.Config, w io.Writer, poll time.Duration, stderr io.Writer) (*mergeq.Partitioned, func(), error) {
	recs := make(map[string]*obs.Recorder, len(defs))
	for _, d := range defs {
		recs[d.Name] = obs.NewRecorder(f, w, d.Name)
		wireRecorderLogs(recs[d.Name], stderr)
	}
	p, err := mergeq.NewPartitionedFunc(func(l mergeq.Lane) forge.Forge { return recs[l.Name] },
		mergeq.ByNumber(len(defs)), defs, cfg)
	if err != nil {
		return nil, nil, err
	}
	var wg sync.WaitGroup
	for i, d := range defs {
		wireGateLog(p.Queue(i), recs[d.Name], stderr)
		wg.Add(1)
		go func(i int, rec *obs.Recorder) {
			defer wg.Done()
			loop(ctx, p.Queue(i), rec, poll, stderr)
		}(i, recs[d.Name])
	}
	return p, wg.Wait, nil
}

// lanesExposition renders every lane and, when g is set, the integration
// lane's tick health on one endpoint.
func lanesExposition(p *mergeq.Partitioned, g *mergeq.Integrator) func(io.Writer) {
	return func(w io.Writer) {
		p.WritePrometheus(w)
		if g != nil {
			g.Snapshot().WritePrometheus(w)
		}
	}
}

// variantsExposition renders every shadow variant's snapshot on one endpoint,
// each family stated once with the variant name as the lane label, mirroring
// lanesExposition for queues that run side by side without a partition.
func variantsExposition(queues []*mergeq.Queue, vs []variant) func(io.Writer) {
	return func(w io.Writer) {
		snaps := make([]mergeq.NamedSnapshot, len(queues))
		for i, q := range queues {
			snaps[i] = mergeq.NamedSnapshot{Name: vs[i].name, Snap: q.Snapshot()}
		}
		mergeq.WriteSnapshots(w, snaps...)
	}
}

func runQueueLive(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("queue run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var qf queueFlags
	qf.register(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	qf.noteSetFlags(fs)
	if err := qf.resolveLabels(fs); err != nil {
		fmt.Fprintln(stderr, "queue run:", err)
		return 2
	}
	f, err := qf.adapter(false)
	if err != nil {
		fmt.Fprintln(stderr, "queue run:", err)
		return 2
	}
	defer forgejo.RemoveScratch()
	trig, err := qf.openTrigger()
	if err != nil {
		fmt.Fprintln(stderr, "queue run:", err)
		return 2
	}
	w, closeFn, rotateFailures, err := openEvents(qf.events, stdout, qf.eventsRotateBytes, qf.eventsRotateKeep, rotateErrLog(stderr))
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
	ctx, stop := signalContext()
	defer stop()
	ctx, cancel := withDuration(ctx, qf.duration)
	defer cancel()
	if lanes > 1 {
		defs := laneDefs(qf.base, lanes)
		if err := checkLaneBases(ctx, f, qf.base, defs); err != nil {
			fmt.Fprintln(stderr, "queue run:", err)
			return 2
		}
		p, wait, err := startLanes(ctx, f, defs, cfg, w, qf.poll, stderr)
		if err != nil {
			fmt.Fprintln(stderr, "queue run:", err)
			return 2
		}
		var g *mergeq.Integrator
		var intRec *obs.Recorder
		if qf.integrate {
			intRec = obs.NewRecorder(f, w, "integrate")
			wireRecorderLogs(intRec, stderr)
			g, err = mergeq.NewIntegrator(intRec, defs, mergeq.IntegratorConfig{Trunk: qf.base, Trigger: cfg.Trigger})
			if err != nil {
				fmt.Fprintln(stderr, "queue run:", err)
				return 2
			}
			wireSkippedLaneLog(g, stderr)
		}
		if qf.metricsAddr != "" {
			serveMetrics(ctx, qf.metricsAddr, withRotateFailures(lanesExposition(p, g), rotateFailures),
				tickHealthProbe(qf.poll, laneTicks(p, g)...), stderr)
		}
		if g != nil {
			go integrateLoop(ctx, g, intRec, qf.poll, stderr)
		}
		wait()
		return 0
	}
	rec := obs.NewRecorder(f, w, "live")
	wireRecorderLogs(rec, stderr)
	q := mergeq.New(rec, cfg)
	wireGateLog(q, rec, stderr)
	if qf.metricsAddr != "" {
		serveMetrics(ctx, qf.metricsAddr, withRotateFailures(func(w io.Writer) { q.Snapshot().WritePrometheus(w, "") }, rotateFailures),
			tickHealthProbe(qf.poll, q.TickHealth), stderr)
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
	qf.noteSetFlags(fs)
	vs, err := parseVariants(*variants)
	if err != nil {
		fmt.Fprintln(stderr, "queue shadow:", err)
		return 2
	}
	if err := qf.resolveLabels(fs); err != nil {
		fmt.Fprintln(stderr, "queue shadow:", err)
		return 2
	}
	f, err := qf.githubAdapter()
	if err != nil {
		fmt.Fprintln(stderr, "queue shadow:", err)
		return 2
	}
	w, closeFn, rotateFailures, err := openEvents(qf.events, stdout, qf.eventsRotateBytes, qf.eventsRotateKeep, rotateErrLog(stderr))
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
	queues := make([]*mergeq.Queue, len(vs))
	for i, v := range vs {
		sf := shadow.New(src, shadow.Config{CIWall: *ciWall, FailRate: v.failRate})
		rec := obs.NewRecorder(sf, w, v.name)
		wireRecorderLogs(rec, stderr)
		q := mergeq.New(rec, mergeq.Config{Base: qf.base, BatchSize: v.b, Depth: v.d, MaxWait: qf.maxWait,
			RefPrefix: qf.prefix, Now: time.Now})
		queues[i] = q
		wg.Add(1)
		go func() {
			defer wg.Done()
			loop(ctx, q, rec, qf.poll, stderr)
		}()
	}
	if qf.metricsAddr != "" {
		ticks := make([]tickStatus, len(queues))
		for i, q := range queues {
			ticks[i] = q.TickHealth
		}
		serveMetrics(ctx, qf.metricsAddr, withRotateFailures(variantsExposition(queues, vs), rotateFailures),
			tickHealthProbe(qf.poll, ticks...), stderr)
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
	tokenEnv := fs.String("token-env", "", "environment variable holding the API token (default GITHUB_TOKEN, then GH_TOKEN, then gh auth token)")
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
	evs, skipped, err := obs.Read(fh)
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
	if skipped > 0 {
		fmt.Fprintf(stdout, "\nUnreadable event lines skipped in %s: %d (torn write, joined rotation or non-event line). The counts above cover only the lines that parsed, so a crashed run is understated.\n", *events, skipped)
	}
	if *repo == "" || len(evs) == 0 {
		return 0
	}
	first, last := evs[0].T, evs[len(evs)-1].T
	tok, err := forges.ResolveToken(forges.GitHub, *tokenEnv, "")
	if err != nil {
		warnNoToken("queue report", err)
	}
	f := github.New(github.Config{Token: tok, Repo: *repo, DryRun: true})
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
