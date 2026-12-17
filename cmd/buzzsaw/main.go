// Command buzzsaw measures, diagnoses and sizes CI.
package main

import (
	"fmt"
	"os"

	"github.com/hivecommons/buzzsaw/internal/version"
)

const usage = `buzzsaw cuts CI minutes.

Usage:
  buzzsaw <command> [flags]

Commands:
  diagnose  rank minute sinks, find waste, recommend fixes
  measure   measure CI cost and latency for a repository
  loop      close the loop between unstick and the merge queue (dry run by default)
  queue     run, shadow or report on the forge-neutral merge queue
  serve     serve measure, diagnose and size over HTTP
  unstick   classify stuck PRs and plan paced, allowlisted unsticking
  size      size runners, nodes, cost and merge queue for a merge rate
  version   print the version

Run "buzzsaw <command> -h" for command flags.
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "diagnose":
		return runDiagnose(args[1:], os.Stdout, os.Stderr)
	case "loop":
		return runLoop(args[1:], os.Stdout, os.Stderr)
	case "queue":
		return runQueue(args[1:], os.Stdout, os.Stderr)
	case "serve":
		return runServe(args[1:], os.Stdout, os.Stderr)
	case "unstick":
		return runUnstick(args[1:], os.Stdout, os.Stderr)
	case "size":
		return runSize(args[1:], os.Stdout, os.Stderr)
	case "measure":
		return runMeasure(args[1:], os.Stdout, os.Stderr)
	case "version", "--version":
		fmt.Println("buzzsaw", version.Version)
		return 0
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}
