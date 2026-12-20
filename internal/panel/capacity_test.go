package panel

import (
	"bytes"
	"strings"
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

func TestWriteMetricsCapacityState(t *testing.T) {
	cases := []struct {
		name  string
		state string
		want  string
	}{
		{"ok", capacity.StateOK, `buzzsaw_capacity_state{repo="o/r"} 0`},
		{"watching", capacity.StateWatching, `buzzsaw_capacity_state{repo="o/r"} 1`},
		{"shortfall", capacity.StateShortfall, `buzzsaw_capacity_state{repo="o/r"} 2`},
		{"unknown", capacity.StateUnknown, `buzzsaw_capacity_state{repo="o/r"} 3`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Panel{Repo: "o/r", Capacity: &capacity.Status{State: c.state}}
			var b bytes.Buffer
			p.WriteMetrics(&b)
			if !strings.Contains(b.String(), c.want) {
				t.Fatalf("missing %q in\n%s", c.want, b.String())
			}
		})
	}
	p := Panel{Repo: "o/r"}
	var b bytes.Buffer
	p.WriteMetrics(&b)
	if strings.Contains(b.String(), "capacity_state") {
		t.Fatalf("capacity series written with the detector disabled:\n%s", b.String())
	}
}
