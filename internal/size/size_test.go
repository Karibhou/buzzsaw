package size

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/testutil"
)

func within(got, want, tol float64) bool { return math.Abs(got-want) <= tol*want }

// TestPlanKnownCases checks the plan's section 4 table. The plan's figures are
// rounded, so runners match within 1% and nodes within 1.
func TestPlanKnownCases(t *testing.T) {
	tests := []struct {
		tier        string
		peakRate, r float64
		runners     float64
		nodes       int
		cost        float64
		queue       string
		landings    float64
		converges   bool
		inFlight    float64
	}{
		{Tier250k, 85.6, 68, 138, 70, 11_000, QueueBatched, 17, true, 11},
		{Tier1M, 342.5, 52, 422, 211, 33_000, QueueSpeculative, 68, false, 46},
		{Tier5M, 1712.3, 39, 1589, 795, 125_000, QueuePartitioned, 342, false, 228},
	}
	for _, tc := range tests {
		t.Run(tc.tier, func(t *testing.T) {
			p, err := Preset(tc.tier)
			if err != nil {
				t.Fatal(err)
			}
			r, err := Compute(p)
			if err != nil {
				t.Fatal(err)
			}
			if !within(r.MergesPerHrPk, tc.peakRate, 0.005) {
				t.Errorf("peak rate %.1f want %.1f", r.MergesPerHrPk, tc.peakRate)
			}
			if !within(r.RPerMergedPR, tc.r, 0.01) {
				t.Errorf("R %.2f want %.0f", r.RPerMergedPR, tc.r)
			}
			if !within(r.PeakRunners, tc.runners, 0.01) {
				t.Errorf("runners %.1f want %.0f", r.PeakRunners, tc.runners)
			}
			if d := r.PeakNodes - tc.nodes; d < -1 || d > 1 {
				t.Errorf("nodes %d want %d", r.PeakNodes, tc.nodes)
			}
			if !within(r.ComputePerYr, tc.cost, 0.02) {
				t.Errorf("cost %.0f want %.0f", r.ComputePerYr, tc.cost)
			}
			if r.MergeQueue != tc.queue {
				t.Errorf("queue %s want %s", r.MergeQueue, tc.queue)
			}
			if !within(r.LandingsPerWall, tc.landings, 0.02) {
				t.Errorf("landings %.1f want %.0f", r.LandingsPerWall, tc.landings)
			}
			if r.NoQueueConverge != tc.converges {
				t.Errorf("converges %v want %v (heads %.1f)", r.NoQueueConverge, tc.converges, r.HeadsNoQueue)
			}
			if !within(r.InFlightPRs, tc.inFlight, 0.05) {
				t.Errorf("in flight %.1f want %.0f", r.InFlightPRs, tc.inFlight)
			}
		})
	}
}

func TestNoQueueHeadsAt250k(t *testing.T) {
	p, _ := Preset(Tier250k)
	r, _ := Compute(p)
	if !within(r.HeadsNoQueue, 2.5, 0.03) {
		t.Errorf("heads without queue %.2f, plan says about 2.5", r.HeadsNoQueue)
	}
}

func TestPartitionedLanes(t *testing.T) {
	p, _ := Preset(Tier5M)
	r, _ := Compute(p)
	if r.Lanes != 20 {
		t.Errorf("lanes %d want 20", r.Lanes)
	}
}

func TestRunnersPerNodeAndOverrides(t *testing.T) {
	tests := []struct {
		name   string
		mut    func(*Params)
		want   int
		errSub string
	}{
		{"hive defaults", func(*Params) {}, 2, ""},
		{"cpu bound", func(p *Params) { p.NodeCPU = 8; p.NodeMemGiB = 64 }, 4, ""},
		{"memory bound", func(p *Params) { p.NodeCPU = 32; p.NodeMemGiB = 7 }, 2, ""},
		{"override", func(p *Params) { p.RunnersPerNode = 5 }, 5, ""},
		{"does not fit", func(p *Params) { p.NodeCPU = 1 }, 0, "does not fit"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := Preset(Tier250k)
			tc.mut(&p)
			got, err := p.RunnersPerNodeCount()
			if tc.errSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errSub) {
					t.Fatalf("err %v", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %d err %v want %d", got, err, tc.want)
			}
		})
	}
}

func TestDonorShareKeepsStage2Floor(t *testing.T) {
	p, _ := Preset(Tier250k)
	p.DonorShare = 1
	r, _ := Compute(p)
	wantOwned := r.MergesPerHrPk * r.Stage2Min / minPerHour / p.Utilization
	if !within(r.OwnedRunners, wantOwned, 0.001) {
		t.Errorf("owned %.1f want stage-2 floor %.1f", r.OwnedRunners, wantOwned)
	}
}

func TestValidate(t *testing.T) {
	bad := []func(*Params){
		func(p *Params) { p.MergesPerYear = 0 },
		func(p *Params) { p.Batch = 0 },
		func(p *Params) { p.PassRate = 1.5 },
		func(p *Params) { p.Utilization = 0 },
		func(p *Params) { p.PeakFactor = 0.5 },
	}
	for i, mut := range bad {
		p, _ := Preset(Tier250k)
		mut(&p)
		if _, err := Compute(p); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
	if _, err := Preset("2m"); err == nil {
		t.Error("unknown tier must fail")
	}
}

func TestTierFor(t *testing.T) {
	for n, want := range map[float64]string{250_000: Tier250k, 500_000: Tier250k, 1_000_000: Tier1M, 5_000_000: Tier5M, 9e6: Tier5M} {
		if got := TierFor(n); got != want {
			t.Errorf("TierFor(%.0f)=%s want %s", n, got, want)
		}
	}
}

func TestGolden(t *testing.T) {
	p, _ := Preset(Tier250k)
	r, _ := Compute(p)
	r.Tier = Tier250k
	var buf bytes.Buffer
	r.WriteTable(&buf)
	testutil.Golden(t, "size250k.golden", buf.String())
	js, _ := json.MarshalIndent(r, "", "  ")
	testutil.Golden(t, "size250k.golden.json", string(js))
}
