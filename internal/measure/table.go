package measure

import (
	"fmt"
	"io"
	"text/tabwriter"
)

const topSinks = 15

// WriteTable renders a human-readable report.
func (r Report) WriteTable(w io.Writer) {
	fmt.Fprintf(w, "Buzzsaw measure: %s (%s, all numbers %s)\n", r.Repo, r.Backend, r.Label)
	if !r.Since.IsZero() {
		fmt.Fprintf(w, "Window: %s to %s", r.Since.Format("2006-01-02 15:04"), r.Until.Format("2006-01-02 15:04"))
		if r.Branch != "" {
			fmt.Fprintf(w, ", base branch %s", r.Branch)
		}
		fmt.Fprintln(w)
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	row := func(k, f string, a ...any) { fmt.Fprintf(tw, "%s\t"+f+"\n", append([]any{k}, a...)...) }
	row("heads / runs / jobs", "%d / %d / %d", r.Heads, r.Runs, r.Jobs)
	row("runs per head, jobs per head", "%.1f, %.1f", r.RunsPerHead, r.JobsPerHead)
	row("runner minutes per head (mean, p50)", "%.1f, %.1f", r.MinutesPerHead, r.MinutesPerHeadP50)
	row("wall minutes (p50, p90)", "%.1f, %.1f", r.WallMinutesP50, r.WallMinutesP90)
	row("queue seconds (p50, p90, max)", "%.0f, %.0f, %.0f (n=%d)", r.QueueSeconds.P50, r.QueueSeconds.P90, r.QueueSeconds.Max, r.QueueSeconds.N)
	row("job failure rate, cancel rate", "%.2f%%, %.2f%%", r.JobFailureRate*100, r.JobCancelRate*100)
	row("run failure rate, cancel rate", "%.2f%%, %.2f%%", r.RunFailureRate*100, r.RunCancelRate*100)
	row("cancelled share of minutes", "%.1f%%", r.CancelledShare*100)
	if r.Merged.Count > 0 {
		row("merged PRs", "%d", r.Merged.Count)
		row("heads per merged PR (mean)", "%.2f", r.Merged.HeadsPerPRMean)
		row("runner minutes per MERGED PR (mean, p50, p90)", "%.0f, %.0f, %.0f", r.Merged.MinutesPerPR, r.Merged.MinutesPerPRP50, r.Merged.MinutesPerPRP90)
	}
	if c := r.ChangeCI; c != nil {
		row("change CI wall minutes (p50, p90)", "%.1f, %.1f", c.WallMinutesP50, c.WallMinutesP90)
		row("change CI blocked waiting minutes (p50, p90)", "%.1f, %.1f", c.BlockedMinutesP50, c.BlockedMinutesP90)
		row("change CI running minutes (p50, p90)", "%.1f, %.1f", c.RunningMinutesP50, c.RunningMinutesP90)
		row("change CI waiting share (median)", "%.1f%% (n=%d)", c.WaitingShare*100, c.N)
	}
	tw.Flush()
	fmt.Fprintln(w, "\nTop workflows by minutes per head:")
	writeSinks(w, r.Workflows, false)
	fmt.Fprintln(w, "\nTop jobs by minutes per head:")
	writeSinks(w, r.JobSinks, true)
	fmt.Fprintln(w, "\nPercentiles (p50, p90) use index int(n*p) on sorted samples, so p50 of 4 samples is the 3rd value.")
	if r.MinutesBasis != nil {
		fmt.Fprintf(w, "\n%s\n", r.MinutesBasis.Note)
	}
}

func writeSinks(w io.Writer, s []Sink, withWorkflow bool) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	for i, x := range s {
		if i >= topSinks {
			break
		}
		name := x.Name
		if withWorkflow {
			name = x.Workflow + " / " + x.Name
		}
		fmt.Fprintf(tw, "  %.1f\t%s\t(n=%d, p50 %.1f m, p90 %.1f m, fail %.1f%%)\n", x.MinutesPerHead, name, x.Jobs, x.P50Minutes, x.P90Minutes, x.FailureRate*100)
	}
	tw.Flush()
}
