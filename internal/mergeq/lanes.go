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

// ListRefs forwards to the wrapped forge when it can list branches, so the
// queue's orphan cleanup keeps working behind the lane wrapper.
func (l laneForge) ListRefs(ctx context.Context, prefix string) ([]string, error) {
	return forge.ListRefsOn(ctx, l.Forge, prefix)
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
