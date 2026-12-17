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
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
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
	// RunID makes temporary branch names unique per process so a restart never
	// collides with branches left by a crashed run. Defaults to the start time.
	RunID string
	// Review, when set, gates batch formation on review readiness: only PRs
	// whose current head has its required reviews are batched. A PR waiting for
	// review (pending or throttled) stays admitted; it is never ejected, and no
	// batch is built or restacked for it. A gate error fails open so a broken
	// review source never stalls the queue (counted in Stats.ReviewGateErrors).
	Review review.Gate
}

// Stats are cumulative counters.
type Stats struct {
	BatchesBuilt   int // temporary commits created (one CI build each)
	Landed         int // PRs merged
	Ejected        int // PRs removed (red alone, or conflict)
	Bisects        int
	Invalidations  int // batches discarded because inputs changed
	BaseMovedCount int
	RedBatches     int // builds that finished red
	GreenBatches   int // builds that finished green and landed
	OrphansRemoved int // temporary branches from an earlier run deleted at start

	ReviewWaits      int           // PRs whose review wait ended (head became review ready)
	ReviewWaitTotal  time.Duration // sum of those waits
	ReviewGateErrors int           // ticks where the review gate could not be read
}

// reviewWait tracks how long one head has waited for its reviews.
type reviewWait struct {
	sha   string
	since time.Time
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
}

// Queue is not safe for concurrent Tick calls.
type Queue struct {
	mu       sync.Mutex
	cfg      Config
	curB     int // current batch target (AdaptiveBatch)
	cleaned  bool
	queued   int
	held     int
	oldest   time.Time
	f        forge.Forge
	pipeline []*batch
	fixed    [][]forge.PR
	seen     map[int]time.Time
	seq      int
	stats    Stats
	waits    map[int]reviewWait
	rv       reviewView
}

// New applies defaults.
func New(f forge.Forge, cfg Config) *Queue {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultBatchSize
	}
	if cfg.Depth <= 0 {
		cfg.Depth = defaultDepth
	}
	if cfg.RefPrefix == "" {
		cfg.RefPrefix = defaultRefPrefix
	}
	if cfg.Trigger == nil {
		cfg.Trigger = citrigger.Noop{}
	}
	if cfg.MinBatch <= 0 {
		cfg.MinBatch = 1
	}
	if cfg.MinBatch > cfg.BatchSize {
		cfg.MinBatch = cfg.BatchSize
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.RunID == "" {
		cfg.RunID = strconv.FormatInt(cfg.Now().Unix(), 36)
	}
	return &Queue{cfg: cfg, f: f, seen: map[int]time.Time{}, waits: map[int]reviewWait{}, curB: cfg.BatchSize}
}

// Stats returns the counters.
func (q *Queue) Stats() Stats { return q.Snapshot().Stats }

// InFlight returns the number of batches currently building.
func (q *Queue) InFlight() int { return q.Snapshot().InFlight }

// Tick runs one reconcile pass. Call it on every wake-up and on a timer.
func (q *Queue) Tick(ctx context.Context) error {
	q.mu.Lock()
	defer q.mu.Unlock()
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

	q.observe(byNum, now)
	q.gateReviews(ctx, byNum, now)
	if err := q.validate(ctx, byNum); err != nil {
		return err
	}
	if err := q.advance(ctx, byNum); err != nil {
		return err
	}
	return q.fill(ctx, byNum)
}

// validate drops every batch from the first one whose inputs changed. An
// isolated batch stands alone: only it is dropped.
func (q *Queue) validate(ctx context.Context, byNum map[int]forge.PR) error {
	tip, err := q.f.BaseTip(ctx, q.cfg.Base)
	if err != nil {
		return err
	}
	for i := 0; i < len(q.pipeline); {
		b := q.pipeline[i]
		bad := b.parent != tip && (b.isolated || i == 0)
		if bad {
			q.stats.BaseMovedCount++
		}
		for _, m := range b.members {
			cur, ok := byNum[m.Number]
			if !ok || cur.Hold || cur.HeadSHA != m.HeadSHA {
				bad = true
			}
		}
		switch {
		case !bad:
			i++
		case b.isolated:
			if err := q.dropIsolated(ctx, i); err != nil {
				return err
			}
		default:
			return q.invalidateFrom(ctx, i)
		}
	}
	return nil
}

// dropIsolated deletes the isolated batch at i and returns its group to the front.
func (q *Queue) dropIsolated(ctx context.Context, i int) error {
	b := q.pipeline[i]
	if err := q.f.DeleteRef(ctx, b.name); err != nil {
		return err
	}
	q.stats.Invalidations++
	q.fixed = append([][]forge.PR{b.members}, q.fixed...)
	q.pipeline = append(q.pipeline[:i], q.pipeline[i+1:]...)
	return nil
}

// invalidateFrom deletes batches i.. and returns frozen groups to the front.
func (q *Queue) invalidateFrom(ctx context.Context, i int) error {
	var back [][]forge.PR
	for _, b := range q.pipeline[i:] {
		if err := q.f.DeleteRef(ctx, b.name); err != nil {
			return err
		}
		q.stats.Invalidations++
		if b.fixed {
			back = append(back, b.members)
		}
	}
	q.fixed = append(back, q.fixed...)
	q.pipeline = q.pipeline[:i]
	return nil
}

// land fast-forwards a green batch, tells its PRs and removes its branch.
func (q *Queue) land(ctx context.Context, b *batch, byNum map[int]forge.PR) error {
	if err := q.f.FastForward(ctx, q.cfg.Base, b.sha); err != nil {
		return err
	}
	for _, m := range b.members {
		_ = q.f.Comment(ctx, m.Number, fmt.Sprintf("Merged by buzzsaw queue in %s.", short(b.sha)))
		delete(byNum, m.Number)
	}
	q.stats.Landed += len(b.members)
	q.stats.GreenBatches++
	q.growBatch()
	return q.f.DeleteRef(ctx, b.name)
}

func (q *Queue) advance(ctx context.Context, byNum map[int]forge.PR) error {
	if len(q.pipeline) > 0 && q.pipeline[0].isolated {
		return q.advanceIsolated(ctx, byNum)
	}
	for len(q.pipeline) > 0 {
		b := q.pipeline[0]
		st, err := q.f.RefStatus(ctx, b.name, b.sha)
		if err != nil {
			return err
		}
		switch st.State {
		case forge.Pending:
			return nil
		case forge.Success:
			if err := q.land(ctx, b, byNum); err != nil {
				if errors.Is(err, forge.ErrBaseMoved) {
					q.stats.BaseMovedCount++
					return q.invalidateFrom(ctx, 0)
				}
				return err
			}
			q.pipeline = q.pipeline[1:]
		case forge.Failure:
			// Everything behind a red batch contains it.
			if err := q.invalidateFrom(ctx, 1); err != nil {
				return err
			}
			if err := q.f.DeleteRef(ctx, b.name); err != nil {
				return err
			}
			q.pipeline = nil
			return q.bisect(ctx, b, st.Detail, byNum)
		}
	}
	return nil
}

// advanceIsolated settles every finished isolated batch, in any order: each is
// built on the base tip, so a green one lands while a red sibling is isolated.
func (q *Queue) advanceIsolated(ctx context.Context, byNum map[int]forge.PR) error {
	for i := 0; i < len(q.pipeline); {
		b := q.pipeline[i]
		st, err := q.f.RefStatus(ctx, b.name, b.sha)
		if err != nil {
			return err
		}
		switch st.State {
		case forge.Pending:
			i++
		case forge.Failure:
			if err := q.f.DeleteRef(ctx, b.name); err != nil {
				return err
			}
			q.pipeline = append(q.pipeline[:i], q.pipeline[i+1:]...)
			if err := q.bisect(ctx, b, st.Detail, byNum); err != nil {
				return err
			}
		case forge.Success:
			tip, err := q.f.BaseTip(ctx, q.cfg.Base)
			if err != nil {
				return err
			}
			if b.parent != tip {
				if err := q.dropIsolated(ctx, i); err != nil {
					return err
				}
				continue
			}
			if err := q.land(ctx, b, byNum); err != nil {
				if errors.Is(err, forge.ErrBaseMoved) {
					q.stats.BaseMovedCount++
					if err := q.dropIsolated(ctx, i); err != nil {
						return err
					}
					continue
				}
				return err
			}
			q.pipeline = append(q.pipeline[:i], q.pipeline[i+1:]...)
		}
	}
	return nil
}

func (q *Queue) bisect(ctx context.Context, b *batch, detail string, byNum map[int]forge.PR) error {
	q.stats.RedBatches++
	if len(b.members) > 1 {
		q.shrinkBatch()
	}
	if len(b.members) == 1 {
		delete(byNum, b.members[0].Number)
		return q.eject(ctx, b.members[0].Number, "CI failed on this PR alone: "+detail)
	}
	q.stats.Bisects++
	half := (len(b.members) + bisectFanout - 1) / bisectFanout
	groups := [][]forge.PR{b.members[:half], b.members[half:]}
	q.fixed = append(groups, q.fixed...)
	return nil
}

func (q *Queue) eject(ctx context.Context, n int, reason string) error {
	q.stats.Ejected++
	return q.f.Dequeue(ctx, n, reason)
}

func (q *Queue) fill(ctx context.Context, byNum map[int]forge.PR) error {
	for len(q.pipeline) < q.cfg.Depth {
		isolate := q.cfg.ParallelBisect && len(q.fixed) > 0
		if len(q.pipeline) > 0 && q.pipeline[0].isolated != isolate {
			return nil // never mix stacked and isolated batches
		}
		members := q.nextMembers(byNum)
		if members.len() == 0 {
			return nil
		}
		isolate = isolate && members.fixed
		parent, err := q.parent(ctx, isolate)
		if err != nil {
			return err
		}
		q.seq++
		name := fmt.Sprintf("%s/%s-%d", q.cfg.RefPrefix, q.cfg.RunID, q.seq)
		sha, err := q.f.CreateTempRef(ctx, name, parent, members.list)
		var ce *forge.ConflictError
		if errors.As(err, &ce) {
			// Put the others back before dropping the conflicting PR.
			if members.fixed {
				q.fixed = append([][]forge.PR{without(members.list, ce.PR)}, q.fixed...)
			}
			delete(byNum, ce.PR)
			if e := q.eject(ctx, ce.PR, "merge conflict with the queue ahead of it; rebase and re-queue"); e != nil {
				return e
			}
			continue
		}
		if err != nil {
			if members.fixed {
				q.fixed = append([][]forge.PR{members.list}, q.fixed...)
			}
			return err
		}
		q.stats.BatchesBuilt++
		nums := make([]int, len(members.list))
		for i, m := range members.list {
			nums[i] = m.Number
		}
		if err := q.cfg.Trigger.Trigger(ctx, citrigger.Target{Ref: name, SHA: sha, Base: q.cfg.Base, PRs: nums}); err != nil {
			_ = q.f.DeleteRef(ctx, name)
			return err
		}
		q.pipeline = append(q.pipeline, &batch{name: name, sha: sha, parent: parent, members: members.list, fixed: members.fixed, isolated: isolate})
	}
	return nil
}

func (q *Queue) parent(ctx context.Context, isolated bool) (string, error) {
	if n := len(q.pipeline); n > 0 && !isolated {
		return q.pipeline[n-1].sha, nil
	}
	return q.f.BaseTip(ctx, q.cfg.Base)
}

type picked struct {
	list  []forge.PR
	fixed bool
}

func (m picked) len() int { return len(m.list) }

// nextMembers picks frozen bisect groups first, then the pool.
func (q *Queue) nextMembers(byNum map[int]forge.PR) picked {
	for len(q.fixed) > 0 {
		g := q.fixed[0]
		q.fixed = q.fixed[1:]
		var live []forge.PR
		for _, m := range g {
			if cur, ok := byNum[m.Number]; ok && !cur.Hold && !q.rv.notReady[m.Number] {
				live = append(live, cur)
			}
		}
		if len(live) > 0 {
			return picked{list: live, fixed: true}
		}
	}
	inFlight := map[int]bool{}
	for _, b := range q.pipeline {
		for _, m := range b.members {
			inFlight[m.Number] = true
		}
	}
	for _, g := range q.fixed {
		for _, m := range g {
			inFlight[m.Number] = true
		}
	}
	var pool []forge.PR
	for _, p := range byNum {
		if !p.Hold && !inFlight[p.Number] && !q.rv.notReady[p.Number] {
			pool = append(pool, p)
		}
	}
	if len(pool) == 0 {
		return picked{}
	}
	sort.Slice(pool, func(i, j int) bool {
		a, b := pool[i], pool[j]
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		if !a.EnqueuedAt.Equal(b.EnqueuedAt) {
			return a.EnqueuedAt.Before(b.EnqueuedAt)
		}
		return a.Number < b.Number
	})
	target := q.batchTarget()
	if len(pool) > target {
		pool = pool[:target]
	}
	oldest := pool[0].EnqueuedAt
	for _, p := range pool {
		if p.EnqueuedAt.Before(oldest) {
			oldest = p.EnqueuedAt
		}
	}
	hotfix := pool[0].Priority > 0
	if len(pool) < target && !hotfix && q.cfg.Now().Sub(oldest) < q.cfg.MaxWait {
		return picked{}
	}
	return picked{list: pool}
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

func short(sha string) string {
	const n = 8
	if len(sha) > n {
		return sha[:n]
	}
	return sha
}

// batchTarget is the batch size to build now.
func (q *Queue) batchTarget() int {
	if q.cfg.AdaptiveBatch {
		return q.curB
	}
	return q.cfg.BatchSize
}

func (q *Queue) shrinkBatch() { q.adjustBatch(max(q.cfg.MinBatch, q.curB/2)) }

func (q *Queue) growBatch() { q.adjustBatch(min(q.cfg.BatchSize, q.curB+1)) }

func (q *Queue) adjustBatch(to int) {
	if q.cfg.AdaptiveBatch {
		q.curB = to
	}
}

// cleanOrphans deletes temporary branches a crashed earlier run left under this
// queue's prefix. Only forges that can list branches support it; others leave
// them for an operator.
func (q *Queue) cleanOrphans(ctx context.Context) error {
	if q.cleaned {
		return nil
	}
	l, ok := q.f.(forge.RefLister)
	if !ok {
		q.cleaned = true
		return nil
	}
	names, err := l.ListRefs(ctx, q.cfg.RefPrefix+"/")
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := q.f.DeleteRef(ctx, n); err != nil {
			return err
		}
		q.stats.OrphansRemoved++
	}
	q.cleaned = true
	return nil
}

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
