package review

import (
	"strings"
	"testing"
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

func TestSimulateTable(t *testing.T) {
	if testing.Verbose() {
		var b strings.Builder
		WriteSimTable(&b, []float64{28.5, 86}, []float64{15, 20, 25, 30, 40, 60, 90, 120})
		t.Log("\n" + b.String())
	}
}
