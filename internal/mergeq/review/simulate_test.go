package review

import (
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/testutil"
)

func TestSimulateSensitivity(t *testing.T) {
	const demand = 28.5
	starved := Simulate(PolicyReadiness, demand, 10)
	ample := Simulate(PolicyReadiness, demand, 60)
	if starved.MergesPerHr >= ample.MergesPerHr || ample.MergesPerHr < demand*0.9 {
		t.Fatalf("merges must rise with review throughput: %+v vs %+v", starved, ample)
	}
	if Simulate(PolicyReadiness, demand, 30).Backlog > Simulate(PolicyFIFO, demand, 30).Backlog {
		t.Fatal("readiness policy must not build a larger backlog than fifo")
	}
	if Simulate(PolicyFIFO, 86, 30) != Simulate(PolicyFIFO, 86, 30) {
		t.Fatal("simulation must be deterministic")
	}
	var b strings.Builder
	WriteSimTable(&b, []float64{28.5}, []float64{30})
	if !strings.Contains(b.String(), "SIMULATED") {
		t.Fatal("table must be labelled SIMULATED")
	}
}

// TestSimulateTable pins every cell of the rendered table. Regenerate the
// golden file with UPDATE_GOLDEN=1 after a deliberate simulation change.
func TestSimulateTable(t *testing.T) {
	var b strings.Builder
	WriteSimTable(&b, []float64{28.5, 86}, []float64{15, 20, 25, 30, 40, 60, 90, 120})
	testutil.Golden(t, "simulate_table.golden.md", b.String())
}
