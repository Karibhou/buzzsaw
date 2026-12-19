package unstick

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// Output formats the CLI renders a Report in.
const (
	FormatJSON     = "json"
	FormatMarkdown = "markdown"
)

// Formats lists the report formats.
func Formats() []string { return []string{FormatJSON, FormatMarkdown} }

// WriteMarkdown renders rep as the weekly dry-run report a maintainer reads:
// what is merge-ready, who owns landing it, and what one cheap action would
// unlock. Counts are measured; the unlocked-merges figure is an estimate.
func WriteMarkdown(w io.Writer, rep Report) {
	fmt.Fprintf(w, "# buzzsaw unstick report: %s\n\n", rep.Repo)
	fmt.Fprintf(w, "- base: %s @ %s\n", rep.Base.Branch, rep.Base.SHA)
	fmt.Fprintf(w, "- profile: %s, mode: %s, forge: %s\n", rep.Profile, rep.Mode, rep.Forge)
	fmt.Fprintf(w, "- generated: %s\n", rep.GeneratedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(w, "- ownership: %s\n", ownershipLine(rep.Ownership))
	fmt.Fprintf(w, "- API calls: %d of %d, cache hits %d (measured)\n", rep.Budget.Used, rep.Budget.Max, rep.Budget.CacheHits)
	if rep.Budget.Stopped != "" {
		fmt.Fprintf(w, "- stopped early: %s\n", rep.Budget.Stopped)
	}

	s := rep.Summary
	fmt.Fprintf(w, "\n## Summary\n\n")
	fmt.Fprintf(w, "- open PRs: %d (measured)\n", s.Total)
	fmt.Fprintf(w, "- merge-ready: %d (measured)\n", s.MergeReady)
	fmt.Fprintf(w, "- governor-owned actions: %d (measured)\n", s.GovernorOwned)
	fmt.Fprintf(w, "- unlockable with one action: %d (measured)\n", s.Unlockable)
	fmt.Fprintf(w, "- merges unlocked if every action is taken: %.1f (%s)\n\n", s.EstimatedMergesUnlocked, s.EstimateLabel)
	fmt.Fprintf(w, "| class | PRs (measured) |\n|---|---|\n")
	classes := make([]string, 0, len(s.Classes))
	for c := range s.Classes {
		classes = append(classes, c)
	}
	sort.Strings(classes)
	for _, c := range classes {
		fmt.Fprintf(w, "| %s | %d |\n", c, s.Classes[c])
	}

	section(w, "Merge-ready", "| PR | title | owner | mergeable_state |\n|---|---|---|---|\n", rep.Recommendations,
		func(r Recommendation) bool { return r.Class == ClassMergeReady },
		func(r Recommendation) string {
			return fmt.Sprintf("| #%d | %s | %s | %s |\n", r.PR, cell(r.Title), owner(r), r.Evidence.MergeableState)
		})
	acts := append([]Recommendation(nil), rep.Recommendations...)
	sort.SliceStable(acts, func(i, j int) bool { return actionRank(acts[i]) < actionRank(acts[j]) })
	section(w, "Next actions", "| PR | action | class | owner | confidence | reason |\n|---|---|---|---|---|---|\n", acts,
		func(r Recommendation) bool { return executable(r.RecommendedAction) && r.Class != ClassMergeReady },
		func(r Recommendation) string {
			return fmt.Sprintf("| #%d | %s | %s | %s | %.2f | %s |\n", r.PR, r.RecommendedAction, r.Class, owner(r), r.Confidence, cell(r.Reason))
		})
	section(w, "Not actionable by buzzsaw", "| PR | class | action | reason |\n|---|---|---|---|\n", rep.Recommendations,
		func(r Recommendation) bool { return !executable(r.RecommendedAction) },
		func(r Recommendation) string {
			return fmt.Sprintf("| #%d | %s | %s | %s |\n", r.PR, r.Class, r.RecommendedAction, cell(r.Reason))
		})
}

// section writes one titled table of the recommendations keep selects, or
// "None." when it selects nothing.
func section(w io.Writer, title, header string, recs []Recommendation, keep func(Recommendation) bool, row func(Recommendation) string) {
	fmt.Fprintf(w, "\n## %s\n\n", title)
	var rows []string
	for _, r := range recs {
		if keep(r) {
			rows = append(rows, row(r))
		}
	}
	if len(rows) == 0 {
		fmt.Fprintln(w, "None.")
		return
	}
	io.WriteString(w, header)
	for _, r := range rows {
		io.WriteString(w, r)
	}
}

func ownershipLine(o Ownership) string {
	switch {
	case o.Governor == "":
		return "buzzsaw owns the recommended actions; --apply runs them"
	case o.ReportOnly:
		return fmt.Sprintf("%s owns red and merge management; this report is read-only and --apply refuses without --ack-owner %s", o.Governor, o.Governor)
	default:
		return fmt.Sprintf("%s owns red and merge management; acknowledged, --apply may run", o.Governor)
	}
}

func owner(r Recommendation) string {
	if r.Owner == "" {
		return "buzzsaw"
	}
	return r.Owner
}

func actionRank(r Recommendation) int {
	for i, a := range actionOrder {
		if a == r.RecommendedAction {
			return i
		}
	}
	return len(actionOrder)
}

// cell makes a string safe inside a Markdown table cell.
func cell(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "|", "\\|"), "\n", " ")
}
