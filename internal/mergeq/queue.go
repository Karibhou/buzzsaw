// Package mergeq is the forge-neutral merge queue core. It is deterministic
// code: no agents, no randomness, no wall clock (time comes from Config.Now).
// Given the same forge observations it makes the same decisions.
//
// Model. Admitted PRs are grouped into batches of up to BatchSize. A batch is a
// temporary branch holding the base tip (or the previous batch, when
// speculating) plus the members' heads, merged in priority order. Up to Depth
// batches build at once, each stacked on the one before. The head batch lands
// by fast-forward when CI is green. A red batch of n members is bisected into
// two halves that are retried at the front of the line; a red single member is
// ejected. Every landing is a fast-forward of a commit CI already tested, so
// the base never holds an untested tree.
package mergeq

import (
	"context"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
)

const (
	defaultBatchSize = 4
	defaultDepth     = 3
	defaultRefPrefix = "buzzsaw/queue"
	bisectFanout     = 2
)

// Config tunes one queue (one base branch).
type Config struct {
	Base      string
	BatchSize int           // max PRs per batch (B); 1 disables batching
	Depth     int           // max concurrent speculative batches (D)
	MaxWait   time.Duration // flush a short batch once its oldest PR waited this long
	RefPrefix string
	Now       func() time.Time
	Trigger   citrigger.Trigger

	// AdaptiveBatch shrinks the batch target by half when a multi-member batch
	// goes red and grows it by one for each batch that lands, between MinBatch
	// and BatchSize. It spends fewer builds on isolation while the base is flaky.
	AdaptiveBatch bool
	MinBatch      int // floor for AdaptiveBatch (default 1)
	// ParallelBisect builds both halves of a red batch at once on the base tip,
	// so a green half can land while the red half is still being isolated. A
	// green half that is not first costs one rebuild once the other lands.
	ParallelBisect bool
	// IsolateFailures takes the members of a red batch out of the pool and finds
	// the culprit with isolation builds on the base tip, off the critical path:
	// the PRs behind them keep batching and landing meanwhile. A group that
	// builds green returns its members to the pool; a group that builds red is
	// split again; a single PR that is red alone is ejected, and its head is
	// remembered so the same head is never batched again. When every group of a
	// split builds green the members only fail together: they are stacked like
	// a legacy bisect instead of being freed to batch together again. Isolation
	// builds never land, so every landing is still a fast-forward of a commit
	// CI tested.
	IsolateFailures bool
	// BisectFanout is how many groups a red batch splits into under
	// IsolateFailures (default 2). More groups finish in fewer rounds.
	BisectFanout int
	// MaxBisectBuilds caps the isolation builds spent on one red batch; past
	// the cap the remaining members are built one per group. 0 means no cap.
	MaxBisectBuilds int
	// IsolationSlots caps concurrent isolation builds (default Depth).
	IsolationSlots int
	// RunID makes temporary branch names unique per process so a restart never
	// collides with branches left by a crashed run. Defaults to the start time.
	RunID string
	// Review, when set, gates batch formation on review readiness: only PRs
	// whose current head has its required reviews are batched. A PR waiting for
	// review (pending or throttled) stays admitted; it is never ejected, and no
	// batch is built or restacked for it. A gate error fails open so a broken
	// review source never stalls the queue (counted in Stats.ReviewGateErrors,
	// and named through Queue.ReviewGateErrLog).
	Review review.Gate
}

// reviewView is the review picture of the last tick.
type reviewView struct {
	notReady  map[int]bool
	pending   int
	throttled int
	oldest    time.Time
	headroom  float64
	order     []int // every waiting PR, closest to merge first
	next      []int // the PRs to spend scarce review slots on now
}

type batch struct {
	name    string
	sha     string
	parent  string
	members []forge.PR
	fixed   bool // membership frozen by a bisect
	// isolated batches are built on the base tip, not on the batch before them.
	isolated bool
	// tree counts the builds spent isolating one red batch (IsolateFailures).
	tree *bisectTree
	// split tracks the child groups of the red batch this isolation build is
	// one of, so an interaction failure is detected (IsolateFailures).
	split *splitTrack
}

func without(list []forge.PR, n int) []forge.PR {
	var out []forge.PR
	for _, p := range list {
		if p.Number != n {
			out = append(out, p)
		}
	}
	return out
}

// Tick runs one reconcile pass. Call it on every wake-up and on a timer.
// Its outcome feeds Stats.TickErrors and Snapshot.SinceLastTickSuccess.
func (q *Queue) Tick(ctx context.Context) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	// Defers run last in first out, so this stores the post-tick metrics
	// before mu unlocks: a scrape that arrives while the next tick holds the
	// lock serves this snapshot instead of waiting for that tick.
	defer func() { s := q.snapshotLocked(); q.last.Store(&s) }()
	err := q.tick(ctx)
	q.health.record(ctx, err, q.cfg.Now())
	q.stats.TickErrors = q.health.errors
	return err
}

// RecordTickPanic counts a tick that panicked and was recovered by the loop
// that owns this queue. The panic unwound past Tick before its health record
// ran, so the loop reports it here. It is not a tick error: tick_errors_total
// keeps meaning forge, auth, network or dispatch failures. The post-tick
// snapshot Tick stored is refreshed so a scrape sees the count at once.
func (q *Queue) RecordTickPanic() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.health.panics++
	q.stats.TickPanics = q.health.panics
	s := q.snapshotLocked()
	q.last.Store(&s)
}

func (q *Queue) tick(ctx context.Context) error {
	if err := q.cleanOrphans(ctx); err != nil {
		return err
	}
	queued, err := q.f.ListQueued(ctx, q.cfg.Base)
	if err != nil {
		return err
	}
	now := q.cfg.Now()
	byNum := map[int]forge.PR{}
	for i := range queued {
		p := &queued[i]
		if t, ok := q.seen[p.Number]; ok {
			p.EnqueuedAt = t
		} else {
			if p.EnqueuedAt.IsZero() {
				p.EnqueuedAt = now
			}
			q.seen[p.Number] = p.EnqueuedAt
		}
		byNum[p.Number] = *p
	}
	for n := range q.seen {
		if _, ok := byNum[n]; !ok {
			delete(q.seen, n)
		}
	}

	if err := q.ejectKnownBad(ctx, byNum); err != nil {
		return err
	}
	for n := range q.suspect {
		if _, ok := byNum[n]; !ok {
			delete(q.suspect, n)
		}
	}

	q.observe(byNum, now)
	q.gateReviews(ctx, byNum, now)
	if err := q.validate(ctx, byNum); err != nil {
		return err
	}
	if err := q.advance(ctx, byNum); err != nil {
		return err
	}
	if err := q.advanceDiag(ctx, byNum); err != nil {
		return err
	}
	if err := q.fillDiag(ctx, byNum); err != nil {
		return err
	}
	return q.fill(ctx, byNum)
}
