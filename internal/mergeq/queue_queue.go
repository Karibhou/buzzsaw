package mergeq

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

// Queue is not safe for concurrent Tick calls.
type Queue struct {
	// ReviewGateErrLog, when set, receives the review gate read failures
	// that made the queue fail open: the first failure of a run at once,
	// then at most one per gateErrEvery window, each naming the cause (a
	// rejected dashboard token, a refused connection, a timeout), so an
	// operator watching a queue merge unreviewed PRs does not need to
	// attach a debugger to tell them apart. Set it before the first Tick;
	// it is called under the queue lock and must not call back into the
	// queue. Nil keeps only the ReviewGateErrors counter.
	ReviewGateErrLog func(err error)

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
	diag     []*batch // isolation builds in flight (IsolateFailures)
	diagQ    []suspectGroup
	suspect  map[int]bool
	badHead  map[int]string // PR number -> head that failed CI alone
	seen     map[int]time.Time
	seq      int
	stats    Stats
	health   tickHealth // tick outcomes for metrics
	waits    map[int]reviewWait
	rv       reviewView

	// last is the metrics as of the last finished tick, served by Snapshot
	// while a tick holds mu. New seeds it, so it is never nil.
	last atomic.Pointer[Snapshot]

	lastGateErr time.Time // last gate failure handed to ReviewGateErrLog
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
		moved := b.parent != tip && (b.isolated || i == 0)
		if moved {
			q.stats.BaseMovedCount++
		}
		stale := false
		for _, m := range b.members {
			cur, ok := byNum[m.Number]
			if !ok || cur.Hold || cur.HeadSHA != m.HeadSHA {
				stale = true
			}
		}
		var causes []string
		if moved {
			causes = append(causes, "base moved")
		}
		if stale {
			causes = append(causes, "members changed")
		}
		switch {
		case len(causes) == 0:
			i++
		case b.isolated:
			if err := q.dropIsolated(ctx, i, strings.Join(causes, "; ")); err != nil {
				return err
			}
		default:
			return q.invalidateFrom(ctx, i, strings.Join(causes, "; "))
		}
	}
	return nil
}

// dropIsolated deletes the isolated batch at i and returns its group to the front.
func (q *Queue) dropIsolated(ctx context.Context, i int, cause string) error {
	b := q.pipeline[i]
	if err := forge.DeleteCause(ctx, q.f, b.name, cause); err != nil {
		return err
	}
	q.stats.Invalidations++
	q.fixed = append([][]forge.PR{b.members}, q.fixed...)
	q.pipeline = append(q.pipeline[:i], q.pipeline[i+1:]...)
	return nil
}

// invalidateFrom deletes batches i.. and returns frozen groups to the front.
// cause names why on each batch's cancel event.
func (q *Queue) invalidateFrom(ctx context.Context, i int, cause string) error {
	var back [][]forge.PR
	for _, b := range q.pipeline[i:] {
		if err := forge.DeleteCause(ctx, q.f, b.name, cause); err != nil {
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
// A notice that fails to post does not roll the landing back: the base branch
// already moved, so the failure is only counted in Stats.LandCommentErrors
// and recorded by the forge decorator's event log.
func (q *Queue) land(ctx context.Context, b *batch, byNum map[int]forge.PR) error {
	if err := q.f.FastForward(ctx, q.cfg.Base, b.sha); err != nil {
		return err
	}
	for _, m := range b.members {
		if err := q.f.Comment(ctx, m.Number, fmt.Sprintf("Merged by buzzsaw queue in %s.", short(b.sha))); err != nil {
			q.stats.LandCommentErrors++
		}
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
					return q.invalidateFrom(ctx, 0, "base moved")
				}
				return err
			}
			q.pipeline = q.pipeline[1:]
		case forge.Failure:
			// Everything behind a red batch contains it.
			if err := q.invalidateFrom(ctx, 1, "bisect teardown: a batch ahead went red"); err != nil {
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
				if err := q.dropIsolated(ctx, i, "base moved"); err != nil {
					return err
				}
				continue
			}
			if err := q.land(ctx, b, byNum); err != nil {
				if errors.Is(err, forge.ErrBaseMoved) {
					q.stats.BaseMovedCount++
					if err := q.dropIsolated(ctx, i, "base moved"); err != nil {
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
		return q.ejectBad(ctx, b.members[0], "CI failed on this PR alone: "+detail)
	}
	q.stats.Bisects++
	if q.cfg.IsolateFailures {
		tree := b.tree
		if tree == nil {
			tree = &bisectTree{builds: 1}
		}
		q.splitSuspects(b.members, tree)
		return nil
	}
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
		// A failed start puts a bisect group back, so its PRs cannot
		// rebatch together as the same red batch.
		requeue := func() {
			if members.fixed {
				q.fixed = append([][]forge.PR{members.list}, q.fixed...)
			}
		}
		parent, err := q.parent(ctx, isolate)
		if err != nil {
			requeue()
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
			requeue()
			return err
		}
		if err := q.trigger(ctx, name, sha, members.list); err != nil {
			requeue()
			return err
		}
		// Counted only once the dispatch started a build: a batch whose CI was
		// never triggered is torn down and rebuilt, so counting it here would
		// read as progress exactly when the trigger is broken.
		q.stats.BatchesBuilt++
		q.pipeline = append(q.pipeline, &batch{name: name, sha: sha, parent: parent, members: members.list, fixed: members.fixed, isolated: isolate})
	}
	return nil
}

// trigger tells CI to build a temporary commit and deletes its ref on failure.
func (q *Queue) trigger(ctx context.Context, name, sha string, members []forge.PR) error {
	nums := make([]int, len(members))
	for i, m := range members {
		nums[i] = m.Number
	}
	if err := q.cfg.Trigger.Trigger(ctx, citrigger.Target{Ref: name, SHA: sha, Base: q.cfg.Base, PRs: nums}); err != nil {
		q.stats.TriggerErrors++
		return cleanupAfterTrigger(ctx, q.f, name, err, &q.stats.CleanupErrors)
	}
	// The build event is reported here rather than at ref creation so it
	// means what builds_total means: a dispatch that failed leaves no build
	// line, and the report's Builds column cannot read retries as progress.
	forge.BuildStarted(q.f, name, sha)
	return nil
}

// cleanupAfterTrigger deletes a temporary branch whose build could not even be
// triggered. The trigger error still propagates and the caller keeps running;
// a delete that also fails is counted through count and joined to that error,
// so the branch that would otherwise leak silently is visible in metrics and
// on the tick's log line instead of being discarded.
func cleanupAfterTrigger(ctx context.Context, f forge.Forge, name string, err error, count *int) error {
	// The teardown names the dispatch failure, so the cancel event says why
	// the ref died without joining the stderr tick error, which does not
	// survive the pod.
	if delErr := forge.DeleteCause(ctx, f, name, "dispatch failed: "+err.Error()); delErr != nil {
		*count++
		return errors.Join(err, fmt.Errorf("delete %s: %w", name, delErr))
	}
	return err
}

func short(sha string) string {
	const n = 8
	if len(sha) > n {
		return sha[:n]
	}
	return sha
}
