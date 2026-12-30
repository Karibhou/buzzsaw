package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/ghactions"
	bzloop "github.com/hivecommons/buzzsaw/internal/loop"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

// loopMetricsPrefix names the loop's metric families, the way the queue's
// exposition is prefixed buzzsaw_queue_.
const loopMetricsPrefix = "buzzsaw_loop_"

func runLoop(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("loop", flag.ContinueOnError)
	fs.SetOutput(stderr)
	forgeName := fs.String("forge", forges.GitHub, "git host: "+strings.Join(forges.Supporting(forges.CapLoop), ", "))
	repo := fs.String("repo", "", "repository as OWNER/REPO (required)")
	base := fs.String("base", "main", "base branch whose open PRs are examined")
	profile := fs.String("profile", "default", "embedded rules profile: "+fmt.Sprint(unstick.ProfileNames()))
	rulesFile := fs.String("rules", "", "rules YAML file (replaces --profile)")
	apiURL := fs.String("api-url", "", "API base URL (GitHub Enterprise: https://host/api/v3)")
	batch := fs.Int("batch", 0, "max actions per interval (default "+unstick.BatchEnv+" or 6)")
	interval := fs.Duration("interval", 0, "pause between batches (default "+unstick.IntervalEnv+" or 9m)")
	budget := fs.Int("budget", 0, "max API calls per run (default "+unstick.BudgetEnv+" or 600)")
	maxReadmits := fs.Int("max-readmits", 0, "max re-admissions per PR before it is parked (default "+bzloop.MaxReadmitsEnv+" or 2)")
	cooldown := fs.Duration("cooldown", 0, "minimum time before a PR is re-admitted or an action repeated (default "+bzloop.CooldownEnv+" or 30m)")
	allow := fs.String("allow", "", "comma list of actions --apply may run (default "+strings.Join(bzloop.DefaultAllow, ",")+")")
	queueLabel := fs.String("queue-label", policy.DefaultQueueLabel, "admission label the queue reads")
	failedLabel := fs.String("failed-label", policy.DefaultFailedLabel, "label the queue puts on ejected PRs")
	hiveURL := fs.String("hive-url", os.Getenv(app.HiveURLEnv), "hive dashboard URL (read-only); the loop then holds branch updates that would supersede a review (env "+app.HiveURLEnv+")")
	statePath := fs.String("state", "", "guard state file (default "+bzloop.StateEnv+" or a per-repo file in the cache dir)")
	cacheDir := fs.String("cache-dir", "", "cache directory (default: user cache dir)")
	noCache := fs.Bool("no-cache", false, "disable the local cache")
	apply := fs.Bool("apply", false, "execute the first planned batch (allowlisted actions only); default is a read-only dry run")
	watch := fs.Bool("watch", false, "with --apply: repeat every interval until nothing more is planned or the kill switch engages; with --metrics-addr, keep watching when nothing is planned or a round fails to collect")
	metricsAddr := fs.String("metrics-addr", "", "serve Prometheus metrics at /metrics and a /healthz probe on this address while the loop runs (for example :9103); pass it on any supervised --watch --apply run so the probe target exists")
	eventsFile := fs.String("events", "", "event log file, JSON lines ('-' for stdout): one event per round and applied action")
	ackOwner := fs.String("ack-owner", "", "with --apply: acknowledge by name the governor the profile says owns red and merge management (hive profile: hive); without it a governed profile is report-only (default "+unstick.OwnerAckEnv+")")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := forges.CheckFlag(*forgeName, forges.CapLoop); err != nil {
		fmt.Fprintln(stderr, "loop:", err)
		return 2
	}
	if *repo == "" {
		fmt.Fprintln(stderr, "loop: --repo is required")
		return 2
	}
	if *watch && !*apply {
		fmt.Fprintln(stderr, "loop: --watch requires --apply")
		return 2
	}
	rules, err := unstick.Resolve(*profile, *rulesFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if *apply && bzloop.Killed() {
		fmt.Fprintln(stderr, bzloop.ErrKilled)
		return 1
	}
	host, err := openLoopHost(*forgeName, *repo, *apiURL, !*apply)
	if err != nil {
		fmt.Fprintln(stderr, "loop:", err)
		return 1
	}
	dir := *cacheDir
	if dir == "" {
		dir = app.DefaultCacheDir()
	}
	ucfg := unstick.Config{MaxPerInterval: *batch, Interval: *interval, Budget: *budget,
		RateFloor: ghactions.RateFloor(), Cache: unstick.NopCache{}, OwnerAck: *ackOwner}
	if !*noCache {
		ucfg.Cache = diskcache.DirCache{Dir: dir}
	}
	cfg := bzloop.Config{Repo: *repo, Base: *base, Rules: rules, Unstick: ucfg, MaxReadmits: *maxReadmits, Cooldown: *cooldown,
		Allow: split(*allow), Labels: policy.Labels{Queue: *queueLabel, Failed: *failedLabel}}
	if *hiveURL != "" {
		cfg.Review = &review.HiveGate{BaseURL: *hiveURL, Repo: *repo, Token: os.Getenv(app.HiveTokenEnv)}
	}
	path := *statePath
	if path == "" {
		path = bzloop.DefaultStatePath(dir, *repo)
	}
	st, fresh, err := bzloop.LoadStateFresh(path)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, stop := signalContext()
	defer stop()
	// The watch log serves the loop's health while it runs: metrics and a
	// /healthz probe on -metrics-addr and, with -events, a JSON-lines history
	// that survives the process. A run with the default interval can last
	// hours, so the per-round stdout report alone cannot answer whether it is
	// making progress.
	evlog, closeEvents, rotateFailures, err := openWatchEvents(*eventsFile, "loop", stdout, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "loop:", err)
		return 1
	}
	defer closeEvents()
	watchlog := newWatchLog(newWatchMetrics(loopMetricsPrefix, bzloop.DefaultAllow, true), evlog, bzloop.Killed)
	if *apply && fresh {
		// A missing state file on a mutating run is the one way the loop's
		// guards silently reset: every re-admit budget, comment and action
		// dedupe key, and the ledger start empty. One warning and one gauge
		// make the reset visible, so an operator can tell a restart that lost
		// the file from a genuine first run.
		watchlog.metrics.recordStateFresh()
		newLogger(stderr).Warn("guard state file is missing, starting from an empty state; if this is a restart rather than a first run, re-admit budgets, comment and action dedupe, and the ledger have reset", "path", path)
	}
	if *metricsAddr != "" {
		serveWatch(ctx, *metricsAddr, watchlog, *interval, rotateFailures, stderr)
	}
	for round := 1; ; round++ {
		// A dry run observes into a copy and never persists anything.
		run := st
		if !*apply {
			run = st.Clone()
		}
		rep, err := bzloop.Collect(ctx, host, cfg, run)
		if err != nil {
			watchlog.round(rep.Applied, false, err)
			fmt.Fprintln(stderr, "loop:", err)
			// Exiting a supervised run here would restart the last-success
			// gauge before BuzzsawLoopStale's threshold, so it retries and
			// lets /healthz and the alert see the failure persist.
			if !*watch || *metricsAddr == "" || bzloop.Killed() {
				return 1
			}
			if !waitInterval(ctx, int(watchHealthInterval(*interval).Seconds())) {
				return 0
			}
			continue
		}
		if rep.ReviewGate == bzloop.ReviewGateError {
			watchlog.metrics.reviewGateError()
		}
		if *apply && rep.ReviewGate == bzloop.ReviewGateError {
			newLogger(stderr).Warn("review gate unreadable, branch updates are not held", "error", rep.ReviewGateError)
		}
		watchlog.unread(rep.Unread, rep.UnreadCause, stderr)
		more := len(rep.Plan.Steps) > 1
		var aerr error
		if *apply {
			if aerr = bzloop.Apply(ctx, host, cfg, &rep, st); aerr == nil {
				if err := st.Save(path); err != nil {
					watchlog.round(rep.Applied, false, fmt.Errorf("saving state: %w", err))
					fmt.Fprintln(stderr, "loop: saving state:", err)
					return 1
				}
			}
		}
		var size int64
		if fi, err := os.Stat(path); err == nil {
			size = fi.Size()
		}
		watchlog.metrics.recordState(len(st.PRs), len(st.Ledger), size)
		if err := writeJSON(stdout, rep); err != nil {
			watchlog.round(rep.Applied, false, err)
			fmt.Fprintln(stderr, "loop:", err)
			return 1
		}
		if aerr != nil {
			watchlog.round(rep.Applied, false, aerr)
			fmt.Fprintln(stderr, "loop:", aerr)
			return 1
		}
		watchlog.round(rep.Applied, true, nil)
		// A run with --metrics-addr is supervised: exiting when idle would take
		// /healthz and /metrics down, so the supervisor would restart it, the
		// counters would reset and no alert on them could see the loop.
		if !*watch || (*metricsAddr == "" && (!more || round >= maxLoopRounds)) {
			return 0
		}
		if !waitInterval(ctx, rep.Plan.IntervalSeconds) {
			return 0
		}
	}
}

// openLoopHost picks the loop adapter. Only GitHub has one so far, as for unstick.
func openLoopHost(name, repo, apiURL string, readOnly bool) (bzloop.Host, error) {
	f, err := openUnstickForge(name, repo, apiURL, readOnly)
	if err != nil {
		return nil, err
	}
	h, ok := f.(bzloop.Host)
	if !ok {
		return nil, fmt.Errorf("--forge %s cannot label PRs, which the loop needs", name)
	}
	return h, nil
}
