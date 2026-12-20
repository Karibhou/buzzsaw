package panel

import (
	"fmt"

	"github.com/hivecommons/buzzsaw/internal/capacity"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

// RuleRunnerCapacity is the recommendation id of the runner capacity card.
const RuleRunnerCapacity = "runner-capacity"

// Capacity state values of the capacity_state metric, one per panel state.
const (
	capacityStateOK        = 0
	capacityStateWatching  = 1
	capacityStateShortfall = 2
	capacityStateUnknown   = 3
)

// capacityStateValue maps a panel capacity state to its capacity_state metric
// value. An unrecognized state reports unknown.
func capacityStateValue(state string) float64 {
	switch state {
	case capacity.StateOK:
		return capacityStateOK
	case capacity.StateWatching:
		return capacityStateWatching
	case capacity.StateShortfall:
		return capacityStateShortfall
	default:
		return capacityStateUnknown
	}
}

// WithCapacity attaches the capacity status. When the observation has queue
// samples they replace the queue card, so jobs still waiting for a runner are
// counted (a starved queue would otherwise show only the jobs that got one).
// A detected shortfall also adds a recommendation card; it is never filed from
// here, the capacity manager owns the issue.
func (p *Panel) WithCapacity(s capacity.Status, o capacity.Observation) {
	p.Capacity = &s
	if d := o.Overall; d != nil {
		p.QueueSecondsN, p.QueueSeconds = d.N, &Dist{P50: d.P50, P90: d.P90}
		p.QueueSecondsDefine = capacity.QueueDefinedAs
	}
	if s.State != capacity.StateShortfall {
		return
	}
	evidence := s.Summary + "."
	if s.RecentP90Seconds != nil {
		evidence = fmt.Sprintf("%s Recent queue wait p90 is %.1f min (measured).", s.Summary, capacity.Minutes(*s.RecentP90Seconds))
	}
	if s.QueuedChecks != nil && s.RunningChecks != nil {
		evidence += fmt.Sprintf(" %d checks queued, %d running (measured).", *s.QueuedChecks, *s.RunningChecks)
	}
	card := Card{
		ID: RuleRunnerCapacity, Rule: RuleRunnerCapacity, Size: "L", Title: s.Summary,
		EvidenceSummary: evidence + " Buzzsaw only reports; runner capacity is fixed by hive.",
		ReplayStatus:    "not_applicable", IssueURL: s.IssueURL,
	}
	if o.Recent != nil {
		card.MinutesSaved = Saving{Value: stats.Round(capacity.Minutes(o.Recent.P50), decimals), Label: "estimate"}
	}
	p.Recommendations = append([]Card{card}, p.Recommendations...)
}
