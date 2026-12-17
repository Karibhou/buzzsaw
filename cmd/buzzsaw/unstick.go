package main

import (
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/unstick"
	"github.com/hivecommons/buzzsaw/internal/unstick/ghforge"
)

// maxLoopRounds bounds --loop so a persistently failing action cannot spin forever.
const maxLoopRounds = 100

func runUnstick(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unstick", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", "", "repository as OWNER/REPO (required)")
	base := fs.String("base", "main", "base branch whose open PRs are examined")
	profile := fs.String("profile", "default", "embedded rules profile: "+fmt.Sprint(unstick.ProfileNames()))
	rulesFile := fs.String("rules", "", "rules YAML file (replaces --profile)")
	apiURL := fs.String("api-url", "", "API base URL (GitHub Enterprise: https://host/api/v3)")
	batch := fs.Int("batch", 0, "max PR actions per interval (default "+unstick.BatchEnv+" or 6)")
	interval := fs.Duration("interval", 0, "pause between batches (default "+unstick.IntervalEnv+" or 9m)")
	budget := fs.Int("budget", 0, "max API calls per run (default "+unstick.BudgetEnv+" or 600)")
	cacheDir := fs.String("cache-dir", "", "cache directory (default: user cache dir)")
	noCache := fs.Bool("no-cache", false, "disable the local cache")
	apply := fs.Bool("apply", false, "execute the first planned batch (allowlisted actions only); default is a read-only dry run")
	loop := fs.Bool("loop", false, "with --apply: repeat every interval until nothing is actionable or the kill switch engages")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *repo == "" {
		fmt.Fprintln(stderr, "unstick: --repo is required")
		return 2
	}
	if *loop && !*apply {
		fmt.Fprintln(stderr, "unstick: --loop requires --apply")
		return 2
	}
	rules, err := unstick.Resolve(*profile, *rulesFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if *apply && unstick.Killed() {
		fmt.Fprintln(stderr, unstick.ErrKilled)
		return 1
	}
	f, err := ghforge.Open(*repo, *apiURL, !*apply)
	if err != nil {
		fmt.Fprintln(stderr, "unstick:", err)
		return 1
	}
	cfg := unstick.Config{Repo: *repo, Base: *base, Rules: rules, MaxPerInterval: *batch, Interval: *interval,
		Budget: *budget, RateFloor: ghactions.RateFloor(), Cache: unstick.NopCache{}}
	if !*noCache {
		dir := *cacheDir
		if dir == "" {
			dir = app.DefaultCacheDir()
		}
		cfg.Cache = ghactions.DirCache{Dir: dir}
	}
	ctx, stop := signalContext()
	defer stop()
	for round := 1; ; round++ {
		rep, err := unstick.Collect(ctx, f, cfg)
		if err != nil {
			fmt.Fprintln(stderr, "unstick:", err)
			return 1
		}
		more := len(rep.Plan.Steps) > 1
		var aerr error
		if *apply {
			aerr = unstick.Apply(ctx, f, cfg, &rep)
		}
		if err := writeJSON(stdout, rep); err != nil {
			fmt.Fprintln(stderr, "unstick:", err)
			return 1
		}
		if aerr != nil {
			fmt.Fprintln(stderr, "unstick:", aerr)
			return 1
		}
		if !*loop || !more || round >= maxLoopRounds {
			return 0
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(time.Duration(rep.Plan.IntervalSeconds) * time.Second):
		}
	}
}
