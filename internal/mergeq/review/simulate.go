package review

import (
	"fmt"
	"io"
	"math"
	"math/rand"
	"sort"
)

// Simulation constants. Every one is an assumption, not a measurement.
const (
	simHours          = 60
	simWarmupHours    = 6
	simMinutesPerHour = 60
	simSeed           = 20261217
	// simCIMinutes is how long CI on a fresh head takes to go green.
	simCIMinutes = 12
	// simReviewMinutes is how long one full review (all 5 perspectives) takes
	// once a slot is granted; it holds the slot meanwhile.
	simReviewMinutes = 10
	// simMergeCapPerHr is the landing capacity of one 250k lane (docs/sizing-model.md:
	// 80/hr at the 86/hr peak with 1% post-CI failures).
	simMergeCapPerHr = 80.0
	// SimPerspectives is fixed: review keeps five perspectives per head.
	SimPerspectives = 5
	// simBaselineWaste and simGatedWaste are the shares of finished reviews that
	// land on a head that a restack then supersedes, so the review is repeated.
	// Baseline reviews on arrival, before the batch base is stable; the gated
	// policy reviews once, after the base is stable.
	simBaselineWaste = 0.25
	simGatedWaste    = 0.05
	simMaxSize       = 400
)

// Policy is a review ordering policy.
type Policy string

const (
	// PolicyFIFO reviews in arrival order and reviews heads that a restack will supersede.
	PolicyFIFO Policy = "fifo"
	// PolicyReadiness uses Prioritize and holds restack-bound heads until the base is stable.
	PolicyReadiness Policy = "readiness"
)

// SimResult is one SIMULATED run.
type SimResult struct {
	Policy        Policy
	DemandPerHr   float64
	ReviewsPerHr  float64
	MergesPerHr   float64
	ReviewWaitP90 float64 // minutes from arrival to review start, of reviews that started
	LeadMinP50    float64 // minutes from arrival to merge
	Backlog       int     // PRs still waiting at the end
}

type simPR struct {
	arrive, ciAt int
	size         int
	reviewed     bool
	reviewDoneAt int
	reviewStart  int
	started      bool
}

// Simulate runs a minute-stepped model: Poisson arrivals at demand per hour,
// a reviewer pool that can complete reviewsPerHr full reviews (5 perspectives
// each) per hour, and a merge stage capped at simMergeCapPerHr. It is
// SIMULATED: it shows sensitivity, not a forecast.
func Simulate(p Policy, demand, reviewsPerHr float64) SimResult {
	rng := rand.New(rand.NewSource(simSeed))
	waste := simBaselineWaste
	if p == PolicyReadiness {
		waste = simGatedWaste
	}
	var pool []*simPR // waiting for a review slot
	var inReview []*simPR
	var done []*simPR // reviewed, waiting to merge
	var waits, leads []float64
	merged := 0
	reviewTok, mergeTok := 0.0, 0.0
	total := simHours * simMinutesPerHour
	warm := simWarmupHours * simMinutesPerHour
	for m := 0; m < total; m++ {
		for n := poisson(rng, demand/simMinutesPerHour); n > 0; n-- {
			pool = append(pool, &simPR{arrive: m, ciAt: m + simCIMinutes, size: 1 + rng.Intn(simMaxSize)})
		}
		reviewTok = math.Min(reviewTok+reviewsPerHr/simMinutesPerHour, reviewsPerHr)
		for reviewTok >= 1 {
			pick := nextReview(p, pool, m)
			if pick < 0 {
				break
			}
			pr := pool[pick]
			pool = append(pool[:pick], pool[pick+1:]...)
			reviewTok--
			pr.started, pr.reviewStart, pr.reviewDoneAt = true, m, m+simReviewMinutes
			if m >= warm {
				waits = append(waits, float64(m-pr.arrive))
			}
			inReview = append(inReview, pr)
		}
		for i := 0; i < len(inReview); {
			pr := inReview[i]
			if pr.reviewDoneAt > m {
				i++
				continue
			}
			inReview = append(inReview[:i], inReview[i+1:]...)
			if rng.Float64() < waste {
				pr.ciAt = m + simCIMinutes
				pool = append(pool, pr)
				continue
			}
			done = append(done, pr)
		}
		mergeTok = math.Min(mergeTok+simMergeCapPerHr/simMinutesPerHour, simMergeCapPerHr)
		sort.SliceStable(done, func(a, b int) bool { return done[a].arrive < done[b].arrive })
		for len(done) > 0 && mergeTok >= 1 && done[0].ciAt <= m {
			if m >= warm {
				merged++
				leads = append(leads, float64(m-done[0].arrive))
			}
			done = done[1:]
			mergeTok--
		}
	}
	return SimResult{Policy: p, DemandPerHr: demand, ReviewsPerHr: reviewsPerHr,
		MergesPerHr:   round1(float64(merged) / float64(simHours-simWarmupHours)),
		ReviewWaitP90: round1(pct(waits, 0.9)), LeadMinP50: round1(pct(leads, 0.5)),
		Backlog: len(pool) + len(inReview) + len(done)}
}

// nextReview picks the pool index to review now, or -1. A head needs green CI
// first; the readiness policy then orders by Prioritize and never spends a
// slot on a head a restack will supersede, so that review waste is avoided.
func nextReview(p Policy, pool []*simPR, now int) int {
	if p == PolicyFIFO {
		if len(pool) == 0 {
			return -1
		}
		return 0
	}
	// One O(n) pass applying Prioritize's ordering for these candidates
	// (all queued, none restacked, all sized, no wait times): CI green
	// first, then smaller size, then the lower index, which the strict
	// comparison keeps by retaining the first-encountered candidate.
	best := -1
	for i, pr := range pool {
		if pr.ciAt > now {
			continue
		}
		if best < 0 || pr.size < pool[best].size {
			best = i
		}
	}
	return best
}

// WriteSimTable writes the sensitivity table as markdown.
func WriteSimTable(w io.Writer, demands, rates []float64) {
	for _, d := range demands {
		fmt.Fprintf(w, "SIMULATED, demand %.1f PRs/hr, merge cap %.0f/hr, %d perspectives per review\n\n", d, simMergeCapPerHr, SimPerspectives)
		fmt.Fprintln(w, "| reviews/hr | policy | merges/hr | review wait p90 (min) | lead p50 (min) | backlog |")
		fmt.Fprintln(w, "|---:|---|---:|---:|---:|---:|")
		for _, r := range rates {
			for _, p := range []Policy{PolicyFIFO, PolicyReadiness} {
				s := Simulate(p, d, r)
				fmt.Fprintf(w, "| %.0f | %s | %.1f | %.1f | %.1f | %d |\n", r, p, s.MergesPerHr, s.ReviewWaitP90, s.LeadMinP50, s.Backlog)
			}
		}
		fmt.Fprintln(w)
	}
}

func poisson(rng *rand.Rand, lambda float64) int {
	l, k, p := math.Exp(-lambda), 0, 1.0
	for {
		p *= rng.Float64()
		if p <= l {
			return k
		}
		k++
	}
}

func pct(v []float64, q float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	return s[int(q*float64(len(s)-1))]
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }
