package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
)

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
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *asJSON {
		*format = "json"
	}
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
