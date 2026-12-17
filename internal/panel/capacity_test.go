package panel

import (
	"testing"

	"github.com/hivecommons/buzzsaw/internal/capacity"
)

func TestWithCapacityCardAndQueueCard(t *testing.T) {
	n := 42
	p90 := 780.0
	cases := []struct {
		name      string
		st        capacity.Status
		o         capacity.Observation
		wantCard  bool
		wantQueue bool
	}{
		{"shortfall", capacity.Status{State: capacity.StateShortfall, Summary: "Runner capacity: shortfall detected, issue #42", IssueNumber: &n, RecentP90Seconds: &p90}, capacity.Observation{Overall: &capacity.Dist{P50: 600, P90: 780, N: 9}, Recent: &capacity.Dist{P50: 600, P90: 780, N: 9}}, true, true},
		{"ok with no samples stays null", capacity.Status{State: capacity.StateOK, Summary: "Runner capacity: ok"}, capacity.Observation{}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Panel{Recommendations: []Card{}}
			p.WithCapacity(c.st, c.o)
			if got := len(p.Recommendations) == 1 && p.Recommendations[0].ID == RuleRunnerCapacity; got != c.wantCard {
				t.Fatalf("card present %v, want %v", got, c.wantCard)
			}
			if (p.QueueSeconds != nil) != c.wantQueue {
				t.Fatalf("queue card %+v", p.QueueSeconds)
			}
			if c.wantCard && p.Recommendations[0].Title != c.st.Summary {
				t.Fatalf("title %q", p.Recommendations[0].Title)
			}
		})
	}
}
