package mergeq

import (
	"context"
	"errors"
	"fmt"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

// Router assigns an admitted PR to a lane name.
type Router func(forge.PR) string

// ByNumber spreads PRs over n lanes named lane-0..lane-(n-1) by PR number. It
// is deterministic but ignores what a PR touches, so it only suits lanes whose
// changes cannot conflict. ByPath and ByOwners route by what a PR touches.
func ByNumber(n int) Router {
	return func(p forge.PR) string { return LaneName(p.Number % n) }
}

// LaneName is the conventional name of lane i.
func LaneName(i int) string { return fmt.Sprintf("lane-%d", i) }

// Lane is one queue of a Partitioned set and the branch it lands on.
type Lane struct {
	Name string
	Base string
}

// laneForge shows one lane's PRs and its own base to a Queue.
type laneForge struct {
	forge.Forge
	lane  string
	base  string
	route Router
}

// EventLogErrors, EventLogWrites and EventLogBytes forward the wrapped forge's
// event-log counters, so a lane's Snapshot still reports them: embedding the
// forge.Forge interface alone would hide the optional reporter interfaces.
// A wrapped forge without an event log reports zero.
func (l laneForge) EventLogErrors() uint64 {
	if r, ok := l.Forge.(forge.EventErrorReporter); ok {
		return r.EventLogErrors()
	}
	return 0
}

func (l laneForge) EventLogWrites() uint64 {
	w, _ := l.eventLogStats()
	return w
}

func (l laneForge) EventLogBytes() uint64 {
	_, b := l.eventLogStats()
	return b
}

// eventLogStats returns the wrapped forge's event-log writes and bytes, or
// zeros when it has no event log.
func (l laneForge) eventLogStats() (writes, bytes uint64) {
	if r, ok := l.Forge.(forge.EventStatsReporter); ok {
		return r.EventLogWrites(), r.EventLogBytes()
	}
	return 0, 0
}

// ListRefs forwards the wrapped forge's branch listing, so each lane queue's
// cleanOrphans still deletes the temporary branches a crashed run left under
// its lane prefix. A wrapped forge that cannot list branches reports none,
// the same answer an undecorated forge without the interface gives.
func (l laneForge) ListRefs(ctx context.Context, prefix string) ([]string, error) {
	rl, ok := l.Forge.(forge.RefLister)
	if !ok {
		return nil, nil
	}
	return rl.ListRefs(ctx, prefix)
}

// RetryStats forwards the wrapped forge's retry counters. Every production
// wiring hands each lane a recorder over the shared adapter, and the recorder
// forwards the adapter's counters, so without this forwarding a lane snapshot
// reported none of them. A wrapped forge without the counters reports zero.
func (l laneForge) RetryStats() forge.RetryStats {
	rr, ok := l.Forge.(forge.RetryReporter)
	if !ok {
		return forge.RetryStats{}
	}
	return rr.RetryStats()
}

// RateBudget forwards the wrapped forge's request budget, so the lane
// snapshots still carry the forge_rate_* series and the rate budget alert can
// fire for lanes. A wrapped forge that reports no budget answers unknown,
// keeping the series omitted rather than reading zero.
func (l laneForge) RateBudget() (forge.RateBudget, bool) {
	rr, ok := l.Forge.(forge.RateReporter)
	if !ok {
		return forge.RateBudget{}, false
	}
	return rr.RateBudget()
}

// ListFiles forwards the wrapped forge's file listing, so a caller that reads
// a PR's files through the lane wrapper gets the same answer the recorder
// gives. A wrapped forge that cannot list files reports the paths unknown
// rather than reading as a PR that changes nothing.
func (l laneForge) ListFiles(ctx context.Context, number int) ([]string, error) {
	fl, ok := l.Forge.(forge.FileLister)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	return fl.ListFiles(ctx, number)
}

// BuildDispatched forwards the dispatch notice, so a lane queue's build
// events keep the meaning of builds_total: one line per build whose CI
// dispatch started, never one per created ref.
func (l laneForge) BuildDispatched(name, sha string) {
	if r, ok := l.Forge.(forge.BuildDispatchReporter); ok {
		r.BuildDispatched(name, sha)
	}
}

// DeleteRefCause forwards the cause-carrying delete, so a lane queue's
// cancel events name their teardown cause like an undivided queue's. A
// wrapped forge without the optional interface deletes through DeleteRef.
func (l laneForge) DeleteRefCause(ctx context.Context, name, cause string) error {
	if d, ok := l.Forge.(forge.CauseDeleter); ok {
		return d.DeleteRefCause(ctx, name, cause)
	}
	return l.DeleteRef(ctx, name)
}

func (l laneForge) ListQueued(ctx context.Context, _ string) ([]forge.PR, error) {
	all, err := l.Forge.ListQueued(ctx, l.base)
	if err != nil {
		return nil, err
	}
	fl, canList := l.Forge.(forge.FileLister)
	out := all[:0:0]
	for _, p := range all {
		if canList && p.Files == nil {
			// A failed lookup leaves Files nil: routers treat that as unknown.
			if files, err := fl.ListFiles(ctx, p.Number); err == nil {
				p.Files = files
			}
		}
		if l.route(p) == l.lane {
			out = append(out, p)
		}
	}
	return out, nil
}

// Partitioned runs one Queue per lane over a shared forge. Each lane lands on
// its own base branch with its own temporary-branch prefix, so lanes never
// touch each other's builds. Merging lane branches into the trunk is the
// Integrator's job.
type Partitioned struct {
	lanes  []Lane
	queues []*Queue
}

// NewPartitioned builds a queue per lane from cfg over one shared forge;
// cfg.Base is replaced by the lane base and cfg.RefPrefix gains the lane name.
func NewPartitioned(f forge.Forge, route Router, lanes []Lane, cfg Config) (*Partitioned, error) {
	return NewPartitionedFunc(func(Lane) forge.Forge { return f }, route, lanes, cfg)
}

// NewPartitionedFunc is NewPartitioned with a forge per lane, so a caller can
// wrap each lane differently, for example an event recorder naming the lane.
// The factory is called once per lane, in lane order.
func NewPartitionedFunc(forgeFor func(Lane) forge.Forge, route Router, lanes []Lane, cfg Config) (*Partitioned, error) {
	if len(lanes) == 0 || route == nil {
		return nil, errors.New("mergeq: partitioned queue needs lanes and a router")
	}
	if forgeFor == nil {
		return nil, errors.New("mergeq: partitioned queue needs a forge per lane")
	}
	seen := map[string]bool{}
	p := &Partitioned{lanes: lanes}
	prefix := cfg.RefPrefix
	if prefix == "" {
		prefix = defaultRefPrefix
	}
	for _, l := range lanes {
		if l.Name == "" || l.Base == "" || seen[l.Name] {
			return nil, fmt.Errorf("mergeq: lane %q needs a unique name and a base", l.Name)
		}
		seen[l.Name] = true
		lc := cfg
		lc.Base = l.Base
		lc.RefPrefix = prefix + "/" + l.Name
		p.queues = append(p.queues, New(laneForge{Forge: forgeFor(l), lane: l.Name, base: l.Base, route: route}, lc))
	}
	return p, nil
}

// Tick runs every lane once and returns the joined errors; a failing lane does
// not stop the others.
func (p *Partitioned) Tick(ctx context.Context) error {
	var errs []error
	for i, q := range p.queues {
		if err := q.Tick(ctx); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.lanes[i].Name, err))
		}
	}
	return errors.Join(errs...)
}

// Lanes returns the lane definitions.
func (p *Partitioned) Lanes() []Lane { return p.lanes }

// Queue returns lane i's queue.
func (p *Partitioned) Queue(i int) *Queue { return p.queues[i] }
