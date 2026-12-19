// Package policy turns a change request's labels into queue admission state.
// Every adapter shares it so label semantics are identical on every forge.
package policy

import (
	"fmt"
	"strings"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

const (
	DefaultQueueLabel  = "queue"
	DefaultFailedLabel = "queue/failed"
	DefaultHoldLabel   = "hold"
)

// Label profiles map another governor's labels onto queue admission so a
// repository need not adopt buzzsaw's own labels before the queue (or its
// shadow) says anything about it.
const (
	// ProfileHive reads Hive's stage labels: a PR is admitted once Hive marks
	// it actionable or claimed, and held while a person or a decision owns it.
	ProfileHive = "hive"
)

// Hive stage labels the hive profile maps.
const (
	HiveActionableLabel    = "stage/010-actionable"
	HiveClaimedLabel       = "stage/020-claimed"
	HiveNeedsDecisionLabel = "stage/045-needs-decision"
	HiveNeedsHumanLabel    = "needs-human"
	HiveHoldLabel          = "do-not-merge/hold"
)

// Profile returns the label mapping for a known governor, or an error naming
// the known ones.
func Profile(name string) (Labels, error) {
	switch name {
	case ProfileHive:
		return Labels{
			AdmitAny: []string{HiveActionableLabel, HiveClaimedLabel},
			Hold:     []string{DefaultHoldLabel, HiveHoldLabel, HiveNeedsHumanLabel, HiveNeedsDecisionLabel},
		}, nil
	}
	return Labels{}, fmt.Errorf("unknown label profile %q (want one of %s)", name, strings.Join(ProfileNames(), ", "))
}

// ProfileNames lists the label profiles Profile knows.
func ProfileNames() []string { return []string{ProfileHive} }

// Labels configures which labels carry queue policy.
type Labels struct {
	Queue          string
	Failed         string
	Hold           []string
	Priority       map[string]int
	AdmitAny       []string // when set, replaces Queue: any one of these admits
	AdmitAll       []string // when set, replaces Queue and AdmitAny: all of these must be present
	RequiredChecks []string
}

// WithDefaults fills empty fields.
func (l Labels) WithDefaults() Labels {
	if l.Queue == "" {
		l.Queue = DefaultQueueLabel
	}
	if l.Failed == "" {
		l.Failed = DefaultFailedLabel
	}
	if len(l.Hold) == 0 {
		l.Hold = []string{DefaultHoldLabel}
	}
	return l
}

// Verdict is the admission state derived from a label set.
type Verdict struct {
	Admitted bool
	Hold     bool
	Priority int
}

// Evaluate applies the policy. draft marks a draft or WIP change request,
// which is always held.
func (l Labels) Evaluate(names []string, draft bool) Verdict {
	have := map[string]bool{}
	v := Verdict{Hold: draft}
	for _, n := range names {
		have[n] = true
		for _, h := range l.Hold {
			v.Hold = v.Hold || n == h
		}
		if p, ok := l.Priority[n]; ok && p > v.Priority {
			v.Priority = p
		}
	}
	queued := have[l.Queue]
	if len(l.AdmitAny) > 0 {
		queued = false
		for _, a := range l.AdmitAny {
			queued = queued || have[a]
		}
	}
	if len(l.AdmitAll) > 0 {
		queued = true
		for _, a := range l.AdmitAll {
			queued = queued && have[a]
		}
	}
	v.Admitted = queued && !have[l.Failed]
	return v
}

// PR builds the queue entry for an admitted change request.
func (v Verdict) PR(number int, headSHA string) forge.PR {
	return forge.PR{Number: number, HeadSHA: headSHA, Hold: v.Hold, Priority: v.Priority}
}
