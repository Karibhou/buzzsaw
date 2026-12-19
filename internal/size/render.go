package size

import (
	"fmt"
	"io"
	"text/tabwriter"
)

// WriteTable renders a human-readable result.
func (r Result) WriteTable(w io.Writer) {
	fmt.Fprintf(w, "Buzzsaw size: %s tier, %.0f merges/yr (all numbers %s)\n", r.Tier, r.Params.MergesPerYear, r.Label)
	fmt.Fprintf(w, "NOTE: %s\n\n", UnverifiedNote)
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	row := func(k, f string, a ...any) { fmt.Fprintf(tw, "%s\t"+f+"\n", append([]any{k}, a...)...) }
	row("merges/hr avg, peak", "%.1f, %.1f", r.MergesPerHrAvg, r.MergesPerHrPk)
	row("merge interval avg, peak", "%.1f s, %.1f s", r.MergeIntervalS.Avg, r.MergeIntervalS.Peak)
	row("PRs in flight at peak (Little's law)", "%.1f (W = %.0f min)", r.InFlightPRs, r.Params.QueueWaitMin)
	row("merge queue", "%s, batch B=%.0f, depth %.1f batches, one batch every %.1f min, %d concurrent", r.MergeQueue, r.Params.Batch, r.QueueDepth, r.BatchIntervalMin, r.ConcurrentBatch)
	if r.Lanes > 0 {
		row("lanes", "%d", r.Lanes)
	}
	row("stage 1 (per-PR) min per merged PR", "%.1f (%.0f%% of R)", r.Stage1Min, r.Stage1Share*100)
	row("stage 2 (per-batch) min per merged PR", "%.1f (K = %.2f)", r.Stage2Min, r.BisectK)
	row("R, runner min per merged PR", "%.1f", r.RPerMergedPR)
	row("peak concurrent runners", "%.0f", r.PeakRunners)
	row("average concurrent runners", "%.0f", r.AvgRunners)
	row("nodes at peak", "%d (%d runners per node)", r.PeakNodes, r.RunnersPerNd)
	row("compute cost per year", "$%.0f", r.ComputePerYr)
	row("merges landing per CI wall at peak", "%.1f", r.LandingsPerWall)
	conv := "yes"
	if !r.NoQueueConverge {
		conv = "NO (livelock)"
	}
	row("without a queue: heads per PR, converges", "%.1f, %s", r.HeadsNoQueue, conv)
	row("today's pipeline at this load", "R %.0f, %.0f runners, %d nodes, $%.0f per year", r.Today.RPerMergedPR, r.Today.PeakRunners, r.Today.PeakNodes, r.Today.ComputePerYr)
	if jc := r.JobCapacity; jc != nil {
		row("job cap, self-hosted capacity", "%d jobs, %d self-hosted", jc.JobCap, jc.SelfHostedCapacity)
		row("peak runners hosted, self-hosted", "%.0f, %.0f", jc.PeakRunnersHosted, jc.PeakRunnersSelfHosted)
		row("headroom under job cap", "%.0f jobs", jc.HeadroomJobs)
		row("min per merged PR hosted, self-hosted", "%.1f, %.1f (self-hosted not priced as hosted)", jc.HostedMinPerMergedPR, jc.SelfHostedMinPerMergedPR)
	}
	tw.Flush()
	if jc := r.JobCapacity; jc != nil {
		fmt.Fprintf(w, "\nJob cap recommendation: %s\n", jc.Recommendation)
	}
}
