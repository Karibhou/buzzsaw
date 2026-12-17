// Package policy turns a change request's labels into queue admission state.
// Every adapter shares it so label semantics are identical on every forge.
package policy

import "github.com/hivecommons/buzzsaw/internal/mergeq/forge"

const (
	DefaultQueueLabel  = "queue"
	DefaultFailedLabel = "queue/failed"
	DefaultHoldLabel   = "hold"
)

// Labels configures which labels carry queue policy.
type Labels struct {
	Queue          string
	Failed         string
	Hold           []string
	Priority       map[string]int
	AdmitAll       []string // when set, replaces Queue: all of these must be present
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
