package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/ghactions"
	bzloop "github.com/hivecommons/buzzsaw/internal/loop"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

func runLoop(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("loop", flag.ContinueOnError)
	fs.SetOutput(stderr)
	forgeName := fs.String("forge", forges.GitHub, "git host: "+strings.Join(forges.Names(), ", "))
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
	watch := fs.Bool("watch", false, "with --apply: repeat every interval until nothing more is planned or the kill switch engages")
	ackOwner := fs.String("ack-owner", "", "with --apply: acknowledge by name the governor the profile says owns red and merge management (hive profile: hive); without it a governed profile is report-only (default "+unstick.OwnerAckEnv+")")
	if err := fs.Parse(args); err != nil {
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
		ucfg.Cache = ghactions.DirCache{Dir: dir}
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
	st, err := bzloop.LoadState(path)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, stop := signalContext()
	defer stop()
	for round := 1; ; round++ {
		// A dry run observes into a copy and never persists anything.
		run := st
		if !*apply {
			run = st.Clone()
		}
		rep, err := bzloop.Collect(ctx, host, cfg, run)
		if err != nil {
			fmt.Fprintln(stderr, "loop:", err)
			return 1
		}
		if *apply && rep.ReviewGate == bzloop.ReviewGateError {
			newLogger(stderr).Printf("loop: review gate unreadable, branch updates are not held: %s", rep.ReviewGateError)
		}
		more := len(rep.Plan.Steps) > 1
		var aerr error
		if *apply {
			if aerr = bzloop.Apply(ctx, host, cfg, &rep, st); aerr == nil {
				if err := st.Save(path); err != nil {
					fmt.Fprintln(stderr, "loop: saving state:", err)
					return 1
				}
			}
		}
		if err := writeJSON(stdout, rep); err != nil {
			fmt.Fprintln(stderr, "loop:", err)
			return 1
		}
		if aerr != nil {
			fmt.Fprintln(stderr, "loop:", aerr)
			return 1
		}
		if !*watch || !more || round >= maxLoopRounds {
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
