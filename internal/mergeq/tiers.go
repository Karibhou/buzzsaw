package mergeq

import (
	"fmt"
	"sort"
	"strings"
)

// Tier is a named preset sized for a yearly merge volume. Offered load numbers
// come from docs/sizing-model.md. Status says how far each tier is verified;
// nothing here claims a tier works in production.
type Tier struct {
	Name        string
	Lanes       int // independent queues; 1 is a single lane
	BatchSize   int
	Depth       int
	AvgPerHour  float64 // offered load, whole system
	PeakPerHour float64
	Status      string
}

// Tier names.
const (
	Tier250k    = "250k"
	Tier1M      = "1m"
	Tier1MLanes = "1m-lanes"
	Tier5M      = "5m"
)

var tiers = map[string]Tier{
	Tier250k: {Name: Tier250k, Lanes: 1, BatchSize: 6, Depth: 5, AvgPerHour: 28.5, PeakPerHour: 86,
		Status: "one lane; simulated at the 86/hr peak with 1% post-CI failures (80/hr, p90 wait 73 min); run in shadow on real repos; testbed (Forgejo, emulated CI, docs/results.md): with -isolate-failures 61 to 73/hr landed at 3% to 5% bad, 3 seeds, 0 bad merges"},
	Tier1M: {Name: Tier1M, Lanes: 1, BatchSize: 8, Depth: 11, AvgPerHour: 114, PeakPerHour: 342,
		Status: "one lane; the throughput numbers are simulated: holds 342/hr only at about 0% post-CI failures; about 213/hr at 0.2% and 118 to 124/hr at 0.5%. Run once on a Forgejo testbed with emulated CI (docs/results.md): 342/hr offered, not drained with a 12 min build"},
	Tier1MLanes: {Name: Tier1MLanes, Lanes: 4, BatchSize: 6, Depth: 5, AvgPerHour: 114, PeakPerHour: 342,
		Status: "4 lanes of the 250k preset routed by PR number onto lane branches; simulated: keeps up at 342/hr with 1% post-CI failures (p90 wait about 2 h), falls behind at 3%. Testbed (Forgejo, emulated CI, docs/results.md): did not keep up with a 12 min build; 3 seeds landed 205/hr at 1%, 194/hr at 3% and 141/hr at 6% bad with -isolate-failures (74 to 191/hr without). The integration lane (queue run -integrate) is simulated only in unit tests and not included in any of these numbers"},
	Tier5M: {Name: Tier5M, Lanes: 20, BatchSize: 6, Depth: 5, AvgPerHour: 571, PeakPerHour: 1712,
		Status: "20 lanes of the 250k preset routed by PR number onto lane branches; simulated: keeps up at 1,712/hr with 1% post-CI failures (p90 wait about 2 h), falls behind at 3%. Testbed (Forgejo, emulated CI, docs/results.md): offered about 1,800/hr, landed at most about 1,200 to 1,400/hr with a 1 min build and about 360 to 500/hr with a 12 min build. The integration lane (queue run -integrate) is simulated only in unit tests and not included in any of these numbers"},
}

// TierByName returns a preset.
func TierByName(name string) (Tier, error) {
	t, ok := tiers[strings.ToLower(name)]
	if !ok {
		return Tier{}, fmt.Errorf("unknown tier %q (want one of %s)", name, strings.Join(TierNames(), ", "))
	}
	return t, nil
}

// TierNames lists the presets in size order.
func TierNames() []string {
	names := make([]string, 0, len(tiers))
	for n := range tiers {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool { return tiers[names[i]].PeakPerHour < tiers[names[j]].PeakPerHour })
	return names
}

// Apply returns cfg with the tier's batch size and depth. AdaptiveBatch and
// ParallelBisect stay opt-in: in simulation they help only in some regimes. Base, RefPrefix, Now and
// Trigger are left alone.
func (t Tier) Apply(cfg Config) Config {
	cfg.BatchSize, cfg.Depth = t.BatchSize, t.Depth
	return cfg
}
