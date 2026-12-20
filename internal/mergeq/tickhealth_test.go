package mergeq_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

var errDown = errors.New("401 Bad credentials")

// downForge fails the first reads of every tick while down is set, the way a
// revoked App token or a forge outage does.
type downForge struct {
	*fake.Forge
	down bool
}

func (d *downForge) ListQueued(ctx context.Context, base string) ([]forge.PR, error) {
	if d.down {
		return nil, errDown
	}
	return d.Forge.ListQueued(ctx, base)
}

func (d *downForge) BaseTip(ctx context.Context, base string) (string, error) {
	if d.down {
		return "", errDown
	}
	return d.Forge.BaseTip(ctx, base)
}

// downQueue is a queue on a downForge.
func downQueue(down bool) (*downForge, *mergeq.Queue, *clock) {
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	df := &downForge{Forge: fake.New(base, c.now, ciDelay), down: down}
	return df, mergeq.New(df, mergeq.Config{Base: base, BatchSize: 2, Depth: 2, MaxWait: time.Minute, Now: c.now}), c
}

// tickHealthCase is a sequence of ticks, one tick interval apart; true means
// the forge is down for that tick.
type tickHealthCase struct {
	name      string
	down      []bool
	wantErrs  int
	wantSince time.Duration
}

var tickHealthCases = []tickHealthCase{
	{"healthy", []bool{false, false, false}, 0, 0},
	{"never succeeded ages from start", []bool{true, true, true}, 3, 2 * tick},
	{"stuck after success", []bool{false, true, true, true}, 3, 3 * tick},
	{"recovered", []bool{true, true, false}, 2, 0},
}

// runTicks ticks once per entry of down, advancing the clock between ticks.
func runTicks(t *testing.T, df *downForge, c *clock, down []bool, tickFn func(context.Context) error) {
	t.Helper()
	for i, d := range down {
		if i > 0 {
			c.t = c.t.Add(tick)
		}
		df.down = d
		err := tickFn(context.Background())
		if d != (err != nil) {
			t.Fatalf("tick %d: down=%v err=%v", i, d, err)
		}
	}
}

func TestQueueTickHealth(t *testing.T) {
	for _, tc := range tickHealthCases {
		t.Run(tc.name, func(t *testing.T) {
			df, q, c := downQueue(false)
			runTicks(t, df, c, tc.down, q.Tick)
			s := q.Snapshot()
			if s.Stats.TickErrors != tc.wantErrs || s.SinceLastTickSuccess != tc.wantSince {
				t.Fatalf("tick errors %d since success %v, want %d %v", s.Stats.TickErrors, s.SinceLastTickSuccess, tc.wantErrs, tc.wantSince)
			}
			var sb strings.Builder
			s.WritePrometheus(&sb, "lane-1")
			for _, want := range []string{
				"# TYPE buzzsaw_queue_tick_errors_total counter\n",
				"# TYPE buzzsaw_queue_last_tick_success_seconds gauge\n",
				`buzzsaw_queue_tick_errors_total{lane="lane-1"} ` + strconv.Itoa(tc.wantErrs) + "\n",
				`buzzsaw_queue_last_tick_success_seconds{lane="lane-1"} ` + strconv.Itoa(int(tc.wantSince.Seconds())) + "\n",
			} {
				if !strings.Contains(sb.String(), want) {
					t.Errorf("exposition missing %q:\n%s", want, sb.String())
				}
			}
		})
	}
}

func TestIntegratorTickHealth(t *testing.T) {
	for _, tc := range tickHealthCases {
		t.Run(tc.name, func(t *testing.T) {
			f, c, defs := laneSetup(2)
			df := &downForge{Forge: f}
			g, err := mergeq.NewIntegrator(df, defs, mergeq.IntegratorConfig{Trunk: base, Now: c.now})
			if err != nil {
				t.Fatal(err)
			}
			runTicks(t, df, c, tc.down, g.Tick)
			s := g.Snapshot()
			if s.TickErrors != tc.wantErrs || s.SinceLastTickSuccess != tc.wantSince {
				t.Fatalf("tick errors %d since success %v, want %d %v", s.TickErrors, s.SinceLastTickSuccess, tc.wantErrs, tc.wantSince)
			}
			var sb strings.Builder
			s.WritePrometheus(&sb)
			for _, want := range []string{
				"buzzsaw_queue_integrate_tick_errors_total " + strconv.Itoa(tc.wantErrs) + "\n",
				"buzzsaw_queue_integrate_last_tick_success_seconds " + strconv.Itoa(int(tc.wantSince.Seconds())) + "\n",
			} {
				if !strings.Contains(sb.String(), want) {
					t.Errorf("exposition missing %q:\n%s", want, sb.String())
				}
			}
		})
	}
}

// A tick cut short by shutdown is not a failure.
func TestTickErrorsIgnoreCancellation(t *testing.T) {
	_, q, _ := downQueue(true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := q.Tick(ctx); err == nil {
		t.Fatal("want the forge error")
	}
	if n := q.Stats().TickErrors; n != 0 {
		t.Fatalf("tick errors %d after a cancelled tick, want 0", n)
	}
}
