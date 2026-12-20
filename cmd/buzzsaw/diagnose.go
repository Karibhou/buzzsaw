package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
)

// artifactAllowEnv overrides the default artifact allowlist.
const artifactAllowEnv = "BUZZSAW_ARTIFACT_ALLOW"

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func runDiagnose(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("diagnose", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var src app.Source
	sourceFlags(fs, &src)
	format := fs.String("format", "table", "output format: table, json or issues (issues renders markdown and creates nothing)")
	asJSON := fs.Bool("json", false, "shorthand for --format json")
	var opts diagnose.Options
	fs.IntVar(&opts.ReplayPRs, "replay-prs", diagnose.DefaultReplayPRs, "last N merged PRs used for docs-only analysis and the replay safety check")
	fs.IntVar(&opts.MinSamples, "min-samples", diagnose.DefaultMinSamples, "minimum observations before a rule fires")
	fs.IntVar(&opts.JobCap, "job-cap", 0, "hosted plan concurrent job-count limit (for example 60 on Team, 180 on Enterprise); 0 skips the job-cap verdict")
	selfHosted := fs.String("self-hosted-labels", diagnose.DefaultSelfHostedLabel, "comma-separated runs-on labels that mark a job as self-hosted; its minutes are reported apart from hosted minutes")
	fs.IntVar(&opts.RetentionDays, "retention-days", diagnose.DefaultRetentionDays, "artifact retention in days above which the artifact-retention rule fires")
	allow := fs.String("artifact-allow", envOr(artifactAllowEnv, diagnose.DefaultArtifactAllow), "comma separated glob patterns of workflow or artifact names kept on purpose (release artifacts); empty disables the allowlist (env "+artifactAllowEnv+")")
	fs.Float64Var(&opts.CacheCapGB, "cache-cap-gb", diagnose.DefaultCacheCapGB, "included Actions cache per repository in GB")
	fs.Float64Var(&opts.CacheOverageUSD, "cache-overage-usd", diagnose.DefaultCacheOverageUSD, "paid cache price in USD per GB-month above the included cap")
	fs.IntVar(&opts.CacheEntries, "cache-entries", diagnose.DefaultCacheEntries, "largest N caches read for key and duplication analysis")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if opts.JobCap < 0 {
		fmt.Fprintf(stderr, "diagnose: invalid --job-cap %d\n", opts.JobCap)
		return 2
	}
	opts.SelfHostedLabels = strings.Split(*selfHosted, ",")
	if *asJSON {
		*format = "json"
	}
	opts.ArtifactAllow = diagnose.ParseAllow(*allow)
	if src.Repo == "" {
		fmt.Fprintln(stderr, "diagnose: --repo is required")
		return 2
	}
	if *format != "table" && *format != "json" && *format != "issues" {
		fmt.Fprintf(stderr, "diagnose: unknown --format %q\n", *format)
		return 2
	}
	ctx, stop := signalContext()
	defer stop()
	d, err := app.Diagnose(ctx, src, now(), opts)
	if err != nil {
		fmt.Fprintln(stderr, "diagnose:", err)
		return 1
	}
	switch *format {
	case "json":
		err = writeJSON(stdout, d)
	case "issues":
		diagnose.WriteIssues(stdout, d.Issues())
	default:
		d.WriteTable(stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, "diagnose:", err)
		return 1
	}
	return 0
}
