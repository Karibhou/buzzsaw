package mergeq

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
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
	Integrations int // lane tips landed on the trunk
	Builds       int // integration builds started
	Conflicts    int // lane tips that could not merge onto the trunk
	Failures     int // integration builds that went red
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
	f     forge.Forge
	cfg   IntegratorConfig
	lanes []Lane

	mu     sync.Mutex
	seq    int
	cur    *integration
	single bool
	bad    map[string]string // lane name to the tip that failed alone
	stats  IntegratorStats
	health tickHealth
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
	return &Integrator{f: f, cfg: cfg, lanes: lanes, bad: map[string]string{}, health: tickHealth{start: cfg.Now()}}, nil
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
	err := g.tick(ctx)
	g.health.record(ctx, err, g.cfg.Now())
	return err
}

func (g *Integrator) tick(ctx context.Context) error {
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
		return false, g.f.DeleteRef(ctx, name)
	}
	g.stats.Builds++
	if err := g.cfg.Trigger.Trigger(ctx, citrigger.Target{Ref: name, SHA: sha, Base: g.cfg.Trunk}); err != nil {
		_ = g.f.DeleteRef(ctx, name)
		return false, err
	}
	g.cur = &integration{name: name, sha: sha, lanes: idx, tips: tips}
	return true, nil
}

// blame handles a conflict on lane laneIdx: alone it is skipped until the lane
// moves, in a combined build the next attempt goes one lane at a time.
func (g *Integrator) blame(laneIdx int, idx []int, tips []string) {
	if len(idx) == 1 {
		g.bad[g.lanes[laneIdx].Name] = tips[0]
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
			g.bad[g.lanes[c.lanes[0]].Name] = c.tips[0]
			g.single = false
		} else {
			g.single = true
		}
		return g.f.DeleteRef(ctx, c.name)
	}
	err = g.f.FastForward(ctx, g.cfg.Trunk, c.sha)
	g.cur = nil
	if errors.Is(err, forge.ErrBaseMoved) {
		// Someone pushed to the trunk; rebuild on the next tick.
		return g.f.DeleteRef(ctx, c.name)
	}
	if err != nil {
		return err
	}
	g.stats.Integrations += len(c.lanes)
	g.single = false
	return g.f.DeleteRef(ctx, c.name)
}
