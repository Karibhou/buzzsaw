package diagnose

import (
	"fmt"
	"io"

	"github.com/hivecommons/buzzsaw/internal/recommend"
)

// WriteTable renders a human-readable diagnosis.
func (d Diagnosis) WriteTable(w io.Writer) {
	fmt.Fprintf(w, "Buzzsaw diagnose: %s (%s), %d heads, %.1f runner min per head\n\nTop minute sinks:\n", d.Repo, d.Backend, d.Heads, d.MinutesPerHead)
	for _, s := range d.Sinks {
		fmt.Fprintf(w, "  %5.1f min/head  %5.1f%%  [%s] %s\n", s.MinutesPerHead, s.Share*100, s.Kind, s.Name)
	}
	if h := d.HeadsByCause; h != nil {
		fmt.Fprintf(w, "\nHeads per merged PR (%s): %.2f over %d merged PRs, %d extra heads, %d extra runs\n", h.Label, h.HeadsPerPR, h.MergedPRs, h.ExtraHeads, h.ExtraRuns)
		for _, c := range h.Causes {
			if c.Heads > 0 {
				fmt.Fprintf(w, "  %-16s %3d heads  %7.1f min  %5.1f%% of extra minutes\n", c.Cause, c.Heads, c.Minutes, c.Share*100)
			} else {
				fmt.Fprintf(w, "  %-16s %3d runs   %7.1f min  %5.1f%% of extra minutes\n", c.Cause, c.Runs, c.Minutes, c.Share*100)
			}
		}
		b, q := h.Batching, h.Queue
		fmt.Fprintf(w, "  batching window %.0f min (%s): skips %d heads, saves %.1f min per PR, adds %.1f min latency per PR (p90 %.1f)\n", b.WindowMinutes, b.Label, b.HeadsSkipped, b.MinutesSavedPerPR, b.LatencyAddedPerPR, b.LatencyAddedP90)
		fmt.Fprintf(w, "  queue (%s): %.1f merges/day, %.2f landings per CI wall; min per PR today %.1f, native queue %.1f, buzzsaw queue %.1f\n  verdict: %s. %s\n", q.Label, q.MergesPerDay, q.LandingsPerCIWall, q.TodayMinutesPerPR, q.NativeQueuePerPR, q.BuzzsawQueuePerPR, q.Verdict, q.Reason)
	}
	d.Concurrency.writeTable(w)
	d.Waste.WriteTable(w)
	if d.MinutesBasis != nil {
		fmt.Fprintf(w, "\n%s\n", d.MinutesBasis.Note)
	}
	if len(d.Recommendations) == 0 {
		fmt.Fprintln(w, "\nNo recommendations: no rule fired on this window.")
		return
	}
	fmt.Fprintf(w, "\nRecommendations (%d), by estimated minutes saved per head:\n", len(d.Recommendations))
	for i, r := range d.Recommendations {
		fmt.Fprintf(w, "\n%d. %s  [%s, size %s]\n   id %s | saves %.2f min/head (%s)", i+1, r.Title, r.Rule, r.Size, r.ID, r.EstMinutesSaved.Value, r.EstMinutesSaved.Label)
		if r.EstWallSaved != nil {
			fmt.Fprintf(w, " | wall %.2f min/head (%s)", r.EstWallSaved.Value, r.EstWallSaved.Label)
		}
		fmt.Fprintf(w, "\n   %s\n   safety replay: %s (%d PRs checked, %d affected)\n", r.Evidence.Summary, r.SafetyCheck.Replay.Status, r.SafetyCheck.Replay.PRsChecked, r.SafetyCheck.Replay.PRsAffected)
	}
}

// writeTable renders the hosted/self-hosted split and the job-cap verdict.
func (c Concurrency) writeTable(w io.Writer) {
	fmt.Fprintf(w, "\nJob concurrency (%s), self-hosted labels %v:\n", c.Label, c.SelfHostedLabels)
	for _, p := range []struct {
		name string
		l    PoolLoad
	}{{"hosted", c.Hosted}, {"self-hosted", c.SelfHosted}} {
		fmt.Fprintf(w, "  %-11s %4d jobs  %8.1f min  %5.1f min/head  peak %3d concurrent  queue p50 %.0f s p90 %.0f s (n %d)\n", p.name, p.l.Jobs, p.l.Minutes, p.l.MinutesPerHead, p.l.PeakConcurrentJobs, p.l.QueueSecondsP50, p.l.QueueSecondsP90, p.l.QueueN)
	}
	if c.JobCap > 0 {
		fmt.Fprintf(w, "  job cap %d: %s\n", c.JobCap, c.Verdict)
	} else {
		fmt.Fprintln(w, "  job cap not given (--job-cap); no saturation verdict.")
	}
}

// Issues renders each recommendation as an issue. Nothing is created.
func (d Diagnosis) Issues() []recommend.Issue {
	out := make([]recommend.Issue, 0, len(d.Recommendations))
	for _, r := range d.Recommendations {
		out = append(out, recommend.ToIssue(r))
	}
	return out
}

// WriteIssues prints issues as markdown separated by rules.
func WriteIssues(w io.Writer, issues []recommend.Issue) {
	for i, is := range issues {
		if i > 0 {
			fmt.Fprint(w, "\n=====\n\n")
		}
		fmt.Fprintf(w, "Title: %s\nLabels: %v\n\n%s", is.Title, is.Labels, is.Body)
	}
	if len(issues) == 0 {
		fmt.Fprintln(w, "No recommendations to render.")
	}
}
