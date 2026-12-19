package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/hivecommons/buzzsaw/internal/size"
)

const defaultMergesPerYear = 250_000

// sizeFlags registers every size flag and returns a function that applies the
// flags the user actually set on top of a tier preset.
func sizeFlags(fs *flag.FlagSet) (tier *string, apply func(*size.Params)) {
	tier = fs.String("tier", "", "preset: 250k, 1m or 5m (default: nearest to --merges-per-year)")
	f := map[string]*float64{}
	def := func(name, usage string) { f[name] = fs.Float64(name, 0, usage+" (default from tier preset)") }
	f["merges-per-year"] = fs.Float64("merges-per-year", defaultMergesPerYear, "merges per year")
	def("peak-factor", "peak to average merge-rate ratio")
	def("heads-per-pr", "today: heads (CI runs of a new SHA) per merged PR")
	def("min-per-head", "today: runner minutes per head")
	def("runner-cpu", "CPU requested by one runner pod")
	def("runner-mem-gib", "memory GiB requested by one runner pod")
	def("node-cpu", "allocatable CPU per node")
	def("node-mem-gib", "allocatable memory GiB per node")
	def("queue-wait-min", "target wait W from PR ready to merged, minutes")
	def("h1", "heads per PR at stage 1 with a queue")
	def("m1", "runner minutes per stage-1 head")
	def("m2", "runner minutes of the full suite per batch")
	def("batch", "merge-queue batch size B")
	def("pass-rate", "per-PR pass probability p")
	def("utilization", "target runner utilization U")
	def("node-cost-hr", "node cost in USD per hour")
	def("ci-wall-min", "CI wall time in minutes")
	def("stale-prob", "probability one landing makes a PR stale")
	def("donor-share", "share of stage-1 work absorbed by donors, 0 to 1")
	runnersPerNode := fs.Int("runners-per-node", 0, "override runners per node (default: derived from CPU and memory)")
	jobCap := fs.Int("job-cap", 0, fmt.Sprintf("hosted plan's concurrent job-count cap, 0 disables (Team is commonly %d, Enterprise %d)", size.ReferenceJobCapTeam, size.ReferenceJobCapEnterprise))
	selfHostedCapacity := fs.Int("self-hosted-capacity", 0, "self-hosted runner slots available to absorb demand above --job-cap")
	observedPeakJobs := fs.Int("observed-peak-jobs", 0, "measured peak concurrent jobs, for comparison against the modeled estimate")
	return tier, func(p *size.Params) {
		set := map[string]bool{}
		fs.Visit(func(x *flag.Flag) { set[x.Name] = true })
		targets := map[string]*float64{
			"merges-per-year": &p.MergesPerYear, "peak-factor": &p.PeakFactor, "heads-per-pr": &p.HeadsPerPR, "min-per-head": &p.MinPerHead,
			"runner-cpu": &p.RunnerCPU, "runner-mem-gib": &p.RunnerMemGiB, "node-cpu": &p.NodeCPU, "node-mem-gib": &p.NodeMemGiB,
			"queue-wait-min": &p.QueueWaitMin, "h1": &p.H1, "m1": &p.M1, "m2": &p.M2, "batch": &p.Batch, "pass-rate": &p.PassRate,
			"utilization": &p.Utilization, "node-cost-hr": &p.NodeCostHr, "ci-wall-min": &p.CIWallMin, "stale-prob": &p.StaleProb, "donor-share": &p.DonorShare,
		}
		for name, dst := range targets {
			if set[name] {
				*dst = *f[name]
			}
		}
		if set["runners-per-node"] {
			p.RunnersPerNode = *runnersPerNode
		}
		if set["job-cap"] {
			p.JobCap = *jobCap
		}
		if set["self-hosted-capacity"] {
			p.SelfHostedCapacity = *selfHostedCapacity
		}
		if set["observed-peak-jobs"] {
			p.ObservedPeakJobs = *observedPeakJobs
		}
	}
}

func runSize(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("size", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tier, apply := sizeFlags(fs)
	asJSON := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	p, t, err := buildSizeParams(*tier, fs, apply)
	if err != nil {
		fmt.Fprintln(stderr, "size:", err)
		return 2
	}
	res, err := size.Compute(p)
	if err != nil {
		fmt.Fprintln(stderr, "size:", err)
		return 2
	}
	res.Tier = t
	if *asJSON {
		if err := writeJSON(stdout, res); err != nil {
			fmt.Fprintln(stderr, "size:", err)
			return 1
		}
		return 0
	}
	res.WriteTable(stdout)
	return 0
}

func buildSizeParams(tier string, fs *flag.FlagSet, apply func(*size.Params)) (size.Params, string, error) {
	merges := float64(defaultMergesPerYear)
	if v := fs.Lookup("merges-per-year"); v != nil {
		fmt.Sscanf(v.Value.String(), "%g", &merges)
	}
	if tier == "" {
		tier = size.TierFor(merges)
	}
	p, err := size.Preset(tier)
	if err != nil {
		return p, tier, err
	}
	apply(&p)
	return p, tier, nil
}
