package mergeq

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

// Stats are cumulative counters.
type Stats struct {
	BatchesBuilt   int // temporary commits whose CI dispatch started a build
	Landed         int // PRs merged
	Ejected        int // PRs removed (red alone, or conflict)
	Bisects        int
	Invalidations  int // batches discarded because inputs changed
	BaseMovedCount int
	RedBatches     int // builds that finished red
	GreenBatches   int // builds that finished green and landed
	OrphansRemoved int // temporary branches from an earlier run deleted at start

	IsolationBuilds    int // builds that only classify suspects and never land
	KnownBadEjected    int // PRs ejected without a build: same head already failed alone
	InteractionBatches int // isolation splits whose every group built green alone: the members only fail together
	TriggerErrors      int // CI dispatches that failed; the batch is rebuilt on a later tick
	CleanupErrors      int // temp branch deletes that failed while rolling back a build start

	ReviewWaits       int           // PRs whose review wait ended (head became review ready)
	ReviewWaitTotal   time.Duration // sum of those waits
	ReviewGateErrors  int           // ticks where the review gate could not be read
	TickErrors        int           // ticks that returned an error (forge, auth, network or CI dispatch failure)
	TickPanics        int           // ticks that panicked and were recovered by the lane loop (a bug, not a forge error)
	LandCommentErrors int           // landed PRs whose merge notice comment failed to post (the merge stands)
}

// maxBadMemory bounds the remembered failing heads; the map resets past it.
const maxBadMemory = 10000

type picked struct {
	list  []forge.PR
	fixed bool
}

func (m picked) len() int { return len(m.list) }

// suspectGroup is a set of PRs from a red batch still to be classified.
type suspectGroup struct {
	members []forge.PR
	tree    *bisectTree
	split   *splitTrack
}

// splitTrack follows the child groups one red batch was split into. When every
// child builds green alone, the members only fail together: an interaction
// failure, settled by stacking the groups like a legacy bisect instead of
// returning them to a pool that would batch them together again.
type splitTrack struct {
	pending  int          // child groups not yet settled
	green    bool         // true while every settled child built green
	groups   [][]forge.PR // child groups in stack order
	deferred []forge.PR   // members of green children, held suspect until the split settles
}

// Stats returns the counters.
func (q *Queue) Stats() Stats { return q.Snapshot().Stats }

// InFlight returns the number of batches currently building.
func (q *Queue) InFlight() int { return q.Snapshot().InFlight }

// observe records the pool shape for Snapshot.
func (q *Queue) observe(byNum map[int]forge.PR, now time.Time) {
	q.queued, q.held, q.oldest = 0, 0, time.Time{}
	for _, p := range byNum {
		if p.Hold {
			q.held++
			continue
		}
		q.queued++
		if q.oldest.IsZero() || p.EnqueuedAt.Before(q.oldest) {
			q.oldest = p.EnqueuedAt
		}
	}
	if !q.oldest.IsZero() && q.oldest.After(now) {
		q.oldest = now
	}
}

// ejectKnownBad removes queued PRs whose current head already failed CI alone.
func (q *Queue) ejectKnownBad(ctx context.Context, byNum map[int]forge.PR) error {
	for n, p := range byNum {
		if h, ok := q.badHead[n]; ok && h == p.HeadSHA && !p.Hold {
			delete(byNum, n)
			q.stats.KnownBadEjected++
			if err := q.eject(ctx, n, "this head already failed CI alone; push a new commit and re-queue"); err != nil {
				return err
			}
		}
	}
	return nil
}

// ejectBad ejects a PR that failed CI alone and remembers its head.
func (q *Queue) ejectBad(ctx context.Context, p forge.PR, reason string) error {
	if q.cfg.IsolateFailures {
		if len(q.badHead) >= maxBadMemory {
			q.badHead = map[int]string{}
		}
		q.badHead[p.Number] = p.HeadSHA
		delete(q.suspect, p.Number)
	}
	return q.eject(ctx, p.Number, reason)
}

// splitSuspects marks members suspect and queues them for isolation builds in
// BisectFanout groups, or one per group once the tree's build cap is spent.
func (q *Queue) splitSuspects(members []forge.PR, tree *bisectTree) {
	k := min(q.cfg.BisectFanout, len(members))
	if q.cfg.MaxBisectBuilds > 0 && tree.builds >= q.cfg.MaxBisectBuilds {
		k = len(members)
	}
	sp := &splitTrack{pending: k, green: true}
	var groups []suspectGroup
	for i := 0; i < k; i++ {
		lo, hi := i*len(members)/k, (i+1)*len(members)/k
		sp.groups = append(sp.groups, members[lo:hi])
		groups = append(groups, suspectGroup{members: members[lo:hi], tree: tree, split: sp})
	}
	for _, m := range members {
		q.suspect[m.Number] = true
	}
	q.diagQ = append(groups, q.diagQ...)
}

// advanceDiag settles finished isolation builds.
func (q *Queue) advanceDiag(ctx context.Context, byNum map[int]forge.PR) error {
	for i := 0; i < len(q.diag); {
		b := q.diag[i]
		stale := false
		for _, m := range b.members {
			if cur, ok := byNum[m.Number]; !ok || cur.Hold || cur.HeadSHA != m.HeadSHA {
				stale = true
			}
		}
		st := forge.Status{State: forge.Pending}
		if !stale {
			var err error
			if st, err = q.f.RefStatus(ctx, b.name, b.sha); err != nil {
				return err
			}
		}
		if st.State == forge.Pending && !stale {
			i++
			continue
		}
		// A stale isolation build is the only teardown here whose cancel
		// event fires (a finished one already reported), so it names why.
		cause := "isolation settled"
		if stale {
			cause = "members changed"
		}
		if err := forge.DeleteCause(ctx, q.f, b.name, cause); err != nil {
			return err
		}
		q.diag = append(q.diag[:i], q.diag[i+1:]...)
		switch {
		case stale:
			for _, m := range b.members {
				delete(q.suspect, m.Number)
			}
			q.settleSplit(b.split, nil)
		case st.State == forge.Success:
			q.settleSplit(b.split, b.members)
		default:
			q.stats.RedBatches++
			q.settleSplit(b.split, nil)
			if len(b.members) == 1 {
				delete(byNum, b.members[0].Number)
				if err := q.ejectBad(ctx, b.members[0], "CI failed on this PR alone: "+st.Detail); err != nil {
					return err
				}
				continue
			}
			q.splitSuspects(b.members, b.tree)
		}
	}
	return nil
}

// settleSplit records one settled child group of a split. green is nil when
// the child settled without a green verdict (red, or stale inputs), which
// rules out an interaction conclusion. The last child to settle finishes the
// split: still green means the members only fail together, so the groups are
// stacked at the front of the line like a legacy bisect; either way the green
// children's members are released from suspicion only now, so they cannot be
// batched with their siblings while the split is still being decided.
func (q *Queue) settleSplit(sp *splitTrack, green []forge.PR) {
	sp.pending--
	if green == nil {
		sp.green = false
	} else {
		sp.deferred = append(sp.deferred, green...)
	}
	if sp.pending > 0 {
		return
	}
	if sp.green {
		q.stats.InteractionBatches++
		q.fixed = append(sp.groups, q.fixed...)
	}
	for _, m := range sp.deferred {
		delete(q.suspect, m.Number)
	}
}

// fillDiag starts isolation builds on the base tip while slots are free.
func (q *Queue) fillDiag(ctx context.Context, byNum map[int]forge.PR) error {
	for len(q.diag) < q.cfg.IsolationSlots && len(q.diagQ) > 0 {
		g := q.diagQ[0]
		q.diagQ = q.diagQ[1:]
		var live []forge.PR
		for _, m := range g.members {
			if cur, ok := byNum[m.Number]; ok && !cur.Hold {
				live = append(live, cur)
			} else {
				delete(q.suspect, m.Number)
			}
		}
		if len(live) == 0 {
			// Nothing left to test, so the slot is settled without a verdict.
			q.settleSplit(g.split, nil)
			continue
		}
		parent, err := q.f.BaseTip(ctx, q.cfg.Base)
		if err != nil {
			return err
		}
		q.seq++
		name := fmt.Sprintf("%s/%s-%d", q.cfg.RefPrefix, q.cfg.RunID, q.seq)
		sha, err := q.f.CreateTempRef(ctx, name, parent, live)
		var ce *forge.ConflictError
		if errors.As(err, &ce) {
			delete(byNum, ce.PR)
			delete(q.suspect, ce.PR)
			q.diagQ = append([]suspectGroup{{members: without(live, ce.PR), tree: g.tree, split: g.split}}, q.diagQ...)
			if e := q.eject(ctx, ce.PR, "merge conflict with the queue ahead of it; rebase and re-queue"); e != nil {
				return e
			}
			continue
		}
		if err != nil {
			q.diagQ = append([]suspectGroup{g}, q.diagQ...)
			return err
		}
		if err := q.trigger(ctx, name, sha, live); err != nil {
			q.diagQ = append([]suspectGroup{g}, q.diagQ...)
			return err
		}
		// Counted only once the dispatch started a build, like fill does, so a
		// failing trigger spends no bisect budget it never used.
		q.stats.BatchesBuilt++
		q.stats.IsolationBuilds++
		g.tree.builds++
		q.diag = append(q.diag, &batch{name: name, sha: sha, parent: parent, members: live, isolated: true, tree: g.tree, split: g.split})
	}
	return nil
}
