package mergeq

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

// IntegratorConfig tunes the integration lane.
type IntegratorConfig struct {
	Trunk     string // branch the lane branches are merged into
	RefPrefix string // temporary branch prefix; default "buzzsaw/integrate"
	Now       func() time.Time
	Trigger   citrigger.Trigger
	RunID     string
}

// IntegratorStats are cumulative counters.
type IntegratorStats struct {
	Integrations   int // lane tips landed on the trunk
	Builds         int // integration builds whose CI dispatch started
	Conflicts      int // lane tips that could not merge onto the trunk
	Failures       int // integration builds that went red
	OrphansRemoved int // integration branches from an earlier run deleted at start
	TriggerErrors  int // CI dispatches that failed; the build is retried on a later tick
	CleanupErrors  int // branch deletes that failed while rolling back a build start
}

type integration struct {
	name  string
	sha   string
	lanes []int
	tips  []string
}

// Integrator is the integration lane. It merges the tips of the lane branches
// into the trunk through the same temporary branch, CI and fast-forward path
// the Queue uses, so the trunk only ever receives a tree that passed CI.
//
// It tries every lane tip in one build. If that build conflicts or goes red it
// falls back to one lane at a time, and a lane tip that fails alone is skipped
// until the lane moves, so one bad lane cannot stall the others.
type Integrator struct {
	// SkippedLaneLog, when set, is told each time a lane tip fails alone and
	// is skipped, with the cause. Ticks still succeed, so nothing else names
	// the lane. Set it before the first Tick; it is called under the lane's
	// lock and must not call back into the integrator.
	SkippedLaneLog func(lane, tip, cause string)

	f     forge.Forge
	cfg   IntegratorConfig
	lanes []Lane

	mu      sync.Mutex
	seq     int
	cur     *integration
	single  bool
	bad     map[string]string // lane name to the tip that failed alone
	cleaned bool
	stats   IntegratorStats
	health  tickHealth

	// last is the metrics as of the last finished tick, served by Snapshot
	// while a tick holds mu. NewIntegrator seeds it, so it is never nil.
	last atomic.Pointer[IntegratorSnapshot]
}

// NewIntegrator returns an integration lane for the given lanes.
func NewIntegrator(f forge.Forge, lanes []Lane, cfg IntegratorConfig) (*Integrator, error) {
	if cfg.Trunk == "" || len(lanes) == 0 {
		return nil, errors.New("mergeq: integrator needs a trunk and lanes")
	}
	if cfg.RefPrefix == "" {
		cfg.RefPrefix = "buzzsaw/integrate"
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Trigger == nil {
		cfg.Trigger = citrigger.Noop{}
	}
	if cfg.RunID == "" {
		cfg.RunID = strconv.FormatInt(cfg.Now().Unix(), 36)
	}
	g := &Integrator{f: f, cfg: cfg, lanes: lanes, bad: map[string]string{}, health: tickHealth{start: cfg.Now()}}
	// Seed the cached snapshot for the same reason Queue.New does: a scrape
	// that finds even the first tick still running serves the starting zeroes.
	s := g.snapshotLocked()
	g.last.Store(&s)
	return g, nil
}

// Stats returns the counters.
func (g *Integrator) Stats() IntegratorStats {
	g.mu.Lock()
	snapshot := g.stats
	g.mu.Unlock()
	return snapshot
}

// Tick advances the integration lane one step: it checks the build in flight,
// or starts one when a lane tip is not yet on the trunk.
func (g *Integrator) Tick(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	// Defers run last in first out, so this stores the post-tick metrics
	// before mu unlocks, mirroring Queue.Tick.
	defer func() { s := g.snapshotLocked(); g.last.Store(&s) }()
	err := g.tick(ctx)
	g.health.record(ctx, err, g.cfg.Now())
	return err
}

func (g *Integrator) tick(ctx context.Context) error {
	if err := g.cleanOrphans(ctx); err != nil {
		return err
	}
	if g.cur != nil {
		return g.check(ctx)
	}
	return g.start(ctx)
}

func (g *Integrator) start(ctx context.Context) error {
	trunkTip, err := g.f.BaseTip(ctx, g.cfg.Trunk)
	if err != nil {
		return err
	}
	var members []forge.PR
	var idx []int
	var tips []string
	for i, l := range g.lanes {
		tip, err := g.f.BaseTip(ctx, l.Base)
		if err != nil {
			return fmt.Errorf("%s: %w", l.Name, err)
		}
		if g.bad[l.Name] == tip {
			continue
		}
		// Lane tips are passed as heads; the PR number is the lane index so a
		// conflict names the lane.
		members = append(members, forge.PR{Number: i, HeadSHA: tip})
		idx = append(idx, i)
		tips = append(tips, tip)
	}
	if len(members) == 0 {
		return nil
	}
	if !g.single {
		_, err := g.build(ctx, trunkTip, members, idx, tips)
		return err
	}
	// One lane at a time; a tip already on the trunk is a no-op, so move on.
	for i := range members {
		started, err := g.build(ctx, trunkTip, members[i:i+1], idx[i:i+1], tips[i:i+1])
		if err != nil || started {
			return err
		}
	}
	g.single = false
	return nil
}

// build creates and triggers one integration branch. It reports whether a build
// is now in flight.
func (g *Integrator) build(ctx context.Context, trunkTip string, members []forge.PR, idx []int, tips []string) (bool, error) {
	g.seq++
	name := fmt.Sprintf("%s/%s-%d", g.cfg.RefPrefix, g.cfg.RunID, g.seq)
	sha, err := g.f.CreateTempRef(ctx, name, trunkTip, members)
	var ce *forge.ConflictError
	if errors.As(err, &ce) {
		g.stats.Conflicts++
		g.blame(ce.PR, idx, tips)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if sha == trunkTip {
		// These lanes hold nothing the trunk lacks, so none is stranded.
		g.unskip(idx)
		return false, forge.DeleteCause(ctx, g.f, name, "lane tips already on the trunk")
	}
	if err := g.cfg.Trigger.Trigger(ctx, citrigger.Target{Ref: name, SHA: sha, Base: g.cfg.Trunk}); err != nil {
		g.stats.TriggerErrors++
		return false, cleanupAfterTrigger(ctx, g.f, name, err, &g.stats.CleanupErrors)
	}
	// Counted only once the dispatch started a build, like the queue's fill
	// does, so a failing trigger cannot read as build progress. The build
	// event is reported here for the same reason.
	forge.BuildStarted(g.f, name, sha)
	g.stats.Builds++
	g.cur = &integration{name: name, sha: sha, lanes: idx, tips: tips}
	return true, nil
}

// skip leaves a lane tip that failed alone out of builds until the lane moves.
func (g *Integrator) skip(laneIdx int, tip, cause string) {
	name := g.lanes[laneIdx].Name
	g.bad[name] = tip
	if g.SkippedLaneLog != nil {
		g.SkippedLaneLog(name, tip, cause)
	}
}

// unskip forgets the failed tips of lanes that are back on the trunk. A lane
// that only moved stays counted until its new tip gets there, so a busy lane
// that keeps failing cannot reset the gauge with every push.
func (g *Integrator) unskip(idx []int) {
	for _, i := range idx {
		delete(g.bad, g.lanes[i].Name)
	}
}

// blame handles a conflict on lane laneIdx: alone it is skipped until the lane
// moves, in a combined build the next attempt goes one lane at a time.
func (g *Integrator) blame(laneIdx int, idx []int, tips []string) {
	if len(idx) == 1 {
		g.skip(laneIdx, tips[0], "merge conflict with the trunk")
		return
	}
	g.single = true
}

func (g *Integrator) check(ctx context.Context) error {
	c := g.cur
	st, err := g.f.RefStatus(ctx, c.name, c.sha)
	if err != nil {
		return err
	}
	switch st.State {
	case forge.Pending:
		return nil
	case forge.Failure:
		g.stats.Failures++
		g.cur = nil
		if len(c.lanes) == 1 {
			g.skip(c.lanes[0], c.tips[0], "CI failed: "+st.Detail)
			g.single = false
		} else {
			g.single = true
		}
		return g.f.DeleteRef(ctx, c.name)
	}
	err = g.f.FastForward(ctx, g.cfg.Trunk, c.sha)
	if errors.Is(err, forge.ErrBaseMoved) {
		// Someone pushed to the trunk; rebuild on the next tick.
		g.cur = nil
		return g.f.DeleteRef(ctx, c.name)
	}
	if err != nil {
		// The build is still green: keep it and retry the landing on the
		// next tick, as the queue does.
		return err
	}
	g.cur = nil
	g.stats.Integrations += len(c.lanes)
	g.unskip(c.lanes)
	g.single = false
	return g.f.DeleteRef(ctx, c.name)
}

// cleanOrphans deletes integration branches a crashed earlier run left under
// this lane's prefix, so a restart mid-build does not leak them (and, on forges
// that merge through scratch pull requests, the pull requests behind them)
// until an operator deletes them by hand. It runs before the first build of
// this run, so every ref it sees belongs to an earlier run; the current run's
// branches are still skipped by name. Only forges that can list branches
// support it; others leave them for an operator.
func (g *Integrator) cleanOrphans(ctx context.Context) error {
	if g.cleaned {
		return nil
	}
	l, ok := g.f.(forge.RefLister)
	if !ok {
		g.cleaned = true
		return nil
	}
	names, err := l.ListRefs(ctx, g.cfg.RefPrefix+"/")
	if err != nil {
		return err
	}
	mine := g.cfg.RefPrefix + "/" + g.cfg.RunID + "-"
	for _, n := range names {
		if strings.HasPrefix(n, mine) {
			continue
		}
		if err := g.f.DeleteRef(ctx, n); err != nil {
			return err
		}
		g.stats.OrphansRemoved++
	}
	g.cleaned = true
	return nil
}
