package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/measure"
)

func runMeasure(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("measure", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var src app.Source
	sourceFlags(fs, &src)
	fs.IntVar(&src.MinSamples, "min-samples", measure.DefaultMinSamples, "minimum merged changes with full job timestamps before the per change CI wait/run split is reported")
	asJSON := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if src.Repo == "" {
		fmt.Fprintln(stderr, "measure: --repo is required")
		return 2
	}
	ctx, stop := signalContext()
	defer stop()
	rep, err := app.Measure(ctx, src, now())
	if err != nil {
		fmt.Fprintln(stderr, "measure:", err)
		return 1
	}
	if *asJSON {
		if err := writeJSON(stdout, rep); err != nil {
			fmt.Fprintln(stderr, "measure:", err)
			return 1
		}
		return 0
	}
	rep.WriteTable(stdout)
	return 0
}
