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
		func(p *Params) { p.MergesPerYear = math.Inf(1) },
		func(p *Params) { p.PassRate = math.NaN() },
		func(p *Params) { p.QueueWaitMin = 0 },
		func(p *Params) { p.H1 = -3 },
		func(p *Params) { p.M1 = 0 },
		func(p *Params) { p.M2 = -1 },
		func(p *Params) { p.CIWallMin = 0 },
		func(p *Params) { p.StaleProb = 99 },
		func(p *Params) { p.StaleProb = 1 },
		func(p *Params) { p.NodeCostHr = -0.01 },
		func(p *Params) { p.HeadsPerPR = 0.5 },
		func(p *Params) { p.MinPerHead = -5 },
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

// TestJobCapacityNil checks that a zero JobCap leaves the job cap unmodeled.
func TestJobCapacityNil(t *testing.T) {
	p, _ := Preset(Tier250k)
	r, _ := Compute(p)
	if r.JobCapacity != nil {
		t.Fatalf("job capacity %+v, want nil when job-cap is unset", r.JobCapacity)
	}
}

// TestJobCapSaturationVsHeadroom is the issue's fixture: the same demand
// against a Team-sized cap (saturated, no self-hosted offload) must recommend
// differently from the same demand against an Enterprise-sized cap (headroom).
func TestJobCapSaturationVsHeadroom(t *testing.T) {
	p, _ := Preset(Tier250k) // peak runners is 138 at this tier's defaults

	team, err := Compute(withJobCap(p, ReferenceJobCapTeam, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	ent, err := Compute(withJobCap(p, ReferenceJobCapEnterprise, 0, 0))
	if err != nil {
		t.Fatal(err)
	}

	if !team.JobCapacity.Saturated {
		t.Errorf("team cap %d vs %.0f peak runners: want saturated", ReferenceJobCapTeam, team.PeakRunners)
	}
	if ent.JobCapacity.Saturated {
		t.Errorf("enterprise cap %d vs %.0f peak runners: want headroom, not saturated", ReferenceJobCapEnterprise, ent.PeakRunners)
	}
	if team.JobCapacity.Recommendation == ent.JobCapacity.Recommendation {
		t.Error("saturated and headroom recommendations must differ")
	}
	if !strings.Contains(team.JobCapacity.Recommendation, "internal parallelism") {
		t.Errorf("saturated recommendation %q: want internal-parallelism-first guidance", team.JobCapacity.Recommendation)
	}
	if !strings.Contains(ent.JobCapacity.Recommendation, "fan-out is fine") {
		t.Errorf("headroom recommendation %q: want fan-out-is-fine guidance", ent.JobCapacity.Recommendation)
	}
	if ent.JobCapacity.HeadroomJobs <= 0 {
		t.Errorf("enterprise headroom %.0f, want positive", ent.JobCapacity.HeadroomJobs)
	}
	if team.JobCapacity.HeadroomJobs >= 0 {
		t.Errorf("team headroom %.0f, want negative (over cap)", team.JobCapacity.HeadroomJobs)
	}
}

// TestJobCapSelfHostedOffload checks that self-hosted capacity absorbs
// overflow above the job cap up to its own limit, that insufficient
// self-hosted capacity still leaves the plan short, and that self-hosted
// minutes are split out of the hosted figure rather than folded into it.
func TestJobCapSelfHostedOffload(t *testing.T) {
	p, _ := Preset(Tier250k) // peak runners is about 138 at this tier's defaults
	overflow := 138.0 - ReferenceJobCapTeam

	short, err := Compute(withJobCap(p, ReferenceJobCapTeam, 50, 0)) // less than the overflow
	if err != nil {
		t.Fatal(err)
	}
	if short.JobCapacity.HeadroomJobs >= 0 {
		t.Errorf("headroom %.1f with insufficient self-hosted capacity, want negative (plan still short)", short.JobCapacity.HeadroomJobs)
	}

	covered, err := Compute(withJobCap(p, ReferenceJobCapTeam, 200, 0)) // more than the overflow
	if err != nil {
		t.Fatal(err)
	}
	jc := covered.JobCapacity
	if !within(jc.PeakRunnersSelfHosted, overflow, 0.02) {
		t.Errorf("self-hosted runners %.1f, want the full overflow %.1f (self-hosted capacity covers it)", jc.PeakRunnersSelfHosted, overflow)
	}
	if !within(jc.PeakRunnersHosted, ReferenceJobCapTeam, 0.01) {
		t.Errorf("hosted runners %.1f, want the cap %d once self-hosted absorbs the overflow", jc.PeakRunnersHosted, ReferenceJobCapTeam)
	}
	if jc.HeadroomJobs != 0 {
		t.Errorf("headroom %.1f with the overflow fully covered, want exactly 0", jc.HeadroomJobs)
	}
	if jc.SelfHostedMinPerMergedPR <= 0 {
		t.Errorf("self-hosted min per merged PR %.1f, want positive", jc.SelfHostedMinPerMergedPR)
	}
	if got, want := jc.HostedMinPerMergedPR+jc.SelfHostedMinPerMergedPR, covered.RPerMergedPR; !within(got, want, 0.01) {
		t.Errorf("hosted+self-hosted min per merged PR %.2f, want R %.2f", got, want)
	}
}

// TestJobCapObservedPeakNote checks that an observed (measured) peak job
// count surfaces as a note alongside the modeled (estimate) figure.
func TestJobCapObservedPeakNote(t *testing.T) {
	p, _ := Preset(Tier250k)
	p.ObservedPeakJobs = 136
	r, err := Compute(p)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range r.Notes {
		if strings.Contains(n, "measured") && strings.Contains(n, "136") {
			found = true
		}
	}
	if !found {
		t.Errorf("notes %v: want a measured-peak-jobs note", r.Notes)
	}
}

func withJobCap(p Params, jobCap, selfHostedCapacity, observedPeakJobs int) Params {
	p.JobCap, p.SelfHostedCapacity, p.ObservedPeakJobs = jobCap, selfHostedCapacity, observedPeakJobs
	return p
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

func TestGoldenJobCap(t *testing.T) {
	p, _ := Preset(Tier250k)
	p = withJobCap(p, ReferenceJobCapTeam, 100, 0)
	r, _ := Compute(p)
	r.Tier = Tier250k
	var buf bytes.Buffer
	r.WriteTable(&buf)
	testutil.Golden(t, "size250k-jobcap.golden", buf.String())
	js, _ := json.MarshalIndent(r, "", "  ")
	testutil.Golden(t, "size250k-jobcap.golden.json", string(js))
}
