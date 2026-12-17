package mergeq

import (
	"context"
	"errors"
	"fmt"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

// integrationSuffix extends a config's ref prefix so the integration queue's
// temporary branches never collide with a lane's.
const integrationSuffix = "/integration"

// Integrator merges lane branches into the trunk. It is a Queue whose members
// are the lanes: a lane branch whose tip has moved past what the trunk already
// integrated is one queued change, batched, built and landed like a PR. A lane
// tip that fails integration alone, or conflicts with the trunk, is parked
// until its lane lands newer content and the branch moves. Lane members carry
// negative numbers in lane order, so they cannot collide with real
// PR numbers.
//
// After a restart a lane whose tip equals the trunk tip is known integrated; a
// lane whose tip the trunk already contains but does not equal is rebuilt once
// and lands as a no-op.
type Integrator struct {
	q *Queue
	w *integratorForge
}

// NewIntegrator builds the integration queue over the lane branches, landing
// on trunk. cfg.RefPrefix gains "/integration", so a lane named integration is
// rejected: its temporary branches would share a prefix with the integration
// queue's.
func NewIntegrator(f forge.Forge, trunk string, lanes []Lane, cfg Config) (*Integrator, error) {
	if f == nil || trunk == "" || len(lanes) == 0 {
		return nil, errors.New("mergeq: integration needs a forge, a trunk and lanes")
	}
	seen := map[string]bool{}
	for _, l := range lanes {
		if l.Name == "" || l.Base == "" || seen[l.Name] {
			return nil, fmt.Errorf("mergeq: lane %q needs a unique name and a base", l.Name)
		}
		if l.Name == "integration" {
			return nil, errors.New("mergeq: a lane must not be named integration, its temp branches would collide with the integration queue's")
		}
		seen[l.Name] = true
	}
	w := &integratorForge{Forge: f, trunk: trunk, lanes: lanes,
		integrated: map[string]string{}, parked: map[string]string{}, heads: map[int]string{}}
	qcfg := cfg
	qcfg.Base = trunk
	if qcfg.RefPrefix == "" {
		qcfg.RefPrefix = defaultRefPrefix
	}
	qcfg.RefPrefix += integrationSuffix
	return &Integrator{q: New(w, qcfg), w: w}, nil
}

// Tick runs one reconcile pass of the integration queue.
func (i *Integrator) Tick(ctx context.Context) error { return i.q.Tick(ctx) }

// Stats returns the integration queue's counters.
func (i *Integrator) Stats() Stats { return i.q.Stats() }

// InFlight returns the number of integration batches currently building.
func (i *Integrator) InFlight() int { return i.q.InFlight() }

// Snapshot returns the integration queue's metrics.
func (i *Integrator) Snapshot() Snapshot { return i.q.Snapshot() }

// integratorForge shows a trunk queue the lane branches as queued changes.
type integratorForge struct {
	forge.Forge
	trunk string
	lanes []Lane
	// integrated holds, per lane base branch, the tip the trunk already
	// merged; parked the tip that failed integration and waits for a new one.
	integrated map[string]string
	parked     map[string]string
	heads      map[int]string // member number to the lane tip it was listed at
}

func (w *integratorForge) ListQueued(ctx context.Context, _ string) ([]forge.PR, error) {
	trunkTip, err := w.Forge.BaseTip(ctx, w.trunk)
	if err != nil {
		return nil, err
	}
	var out []forge.PR
	for i, l := range w.lanes {
		tip, err := w.Forge.BaseTip(ctx, l.Base)
		if err != nil {
			return nil, fmt.Errorf("lane %s: %w", l.Name, err)
		}
		if tip == trunkTip || tip == w.integrated[l.Base] || tip == w.parked[l.Base] {
			continue
		}
		// The queue breaks ties by ascending number. Keep the configured lane order.
		n := i - len(w.lanes)
		w.heads[n] = tip
		out = append(out, forge.PR{Number: n, HeadSHA: tip})
	}
	return out, nil
}

// ListRefs forwards to the wrapped forge when it can list branches, so the
// queue's orphan cleanup keeps working behind the wrapper.
func (w *integratorForge) ListRefs(ctx context.Context, prefix string) ([]string, error) {
	return forge.ListRefsOn(ctx, w.Forge, prefix)
}

// settle records the tip the lane member numbered n landed or parked at.
func (w *integratorForge) settle(n int, table map[string]string) {
	tip, ok := w.heads[n]
	if !ok {
		return
	}
	table[w.lanes[n+len(w.lanes)].Base] = tip
}

// laneCall settles a lane member (negative number) into table; a real PR
// number goes to call.
func (w *integratorForge) laneCall(number int, table map[string]string, call func() error) error {
	if number < 0 {
		w.settle(number, table)
		return nil
	}
	return call()
}

// Comment on a real PR passes through; the landing of a lane member (the
// trunk queue comments on every member it lands) is recorded as integrated.
func (w *integratorForge) Comment(ctx context.Context, number int, body string) error {
	return w.laneCall(number, w.integrated, func() error { return w.Forge.Comment(ctx, number, body) })
}

// Dequeue of a real PR passes through; a lane member the queue gave up on is
// parked at the tip it was listed at, until its branch moves.
func (w *integratorForge) Dequeue(ctx context.Context, number int, reason string) error {
	if number >= 0 {
		return w.Forge.Dequeue(ctx, number, reason)
	}
	w.settle(number, w.parked)
	return nil
}
