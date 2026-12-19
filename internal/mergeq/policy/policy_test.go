package policy

import "testing"

func TestWithDefaults(t *testing.T) {
	got := Labels{}.WithDefaults()
	if got.Queue != DefaultQueueLabel || got.Failed != DefaultFailedLabel {
		t.Fatalf("defaults not applied: %+v", got)
	}
	if len(got.Hold) != 1 || got.Hold[0] != DefaultHoldLabel {
		t.Fatalf("hold default: %v", got.Hold)
	}
	set := Labels{Queue: "q", Failed: "f", Hold: []string{"h1", "h2"}}.WithDefaults()
	if set.Queue != "q" || set.Failed != "f" || len(set.Hold) != 2 {
		t.Fatalf("explicit values overwritten: %+v", set)
	}
}

func TestEvaluate(t *testing.T) {
	prio := map[string]int{"p/low": 1, "p/high": 5}
	tests := []struct {
		name   string
		labels Labels
		names  []string
		draft  bool
		want   Verdict
	}{
		{"no labels", Labels{}, nil, false, Verdict{}},
		{"queue label admits", Labels{}, []string{"queue"}, false, Verdict{Admitted: true}},
		{"failed label blocks", Labels{}, []string{"queue", "queue/failed"}, false, Verdict{}},
		{"hold label holds but admits", Labels{}, []string{"queue", "hold"}, false, Verdict{Admitted: true, Hold: true}},
		{"custom hold label", Labels{Hold: []string{"wip", "blocked"}}, []string{"queue", "blocked"}, false, Verdict{Admitted: true, Hold: true}},
		{"default hold ignored when custom set", Labels{Hold: []string{"wip"}}, []string{"queue", "hold"}, false, Verdict{Admitted: true}},
		{"draft always held", Labels{}, []string{"queue"}, true, Verdict{Admitted: true, Hold: true}},
		{"highest priority wins", Labels{Priority: prio}, []string{"queue", "p/low", "p/high"}, false, Verdict{Admitted: true, Priority: 5}},
		{"unknown priority label ignored", Labels{Priority: prio}, []string{"queue", "other"}, false, Verdict{Admitted: true}},
		{"admit-all needs every label", Labels{AdmitAll: []string{"a", "b"}}, []string{"a", "b"}, false, Verdict{Admitted: true}},
		{"admit-all missing one", Labels{AdmitAll: []string{"a", "b"}}, []string{"a"}, false, Verdict{}},
		{"admit-all replaces queue label", Labels{AdmitAll: []string{"a"}}, []string{"queue"}, false, Verdict{}},
		{"admit-all still blocked by failed", Labels{AdmitAll: []string{"a"}}, []string{"a", "queue/failed"}, false, Verdict{}},
		{"admit-any needs one label", Labels{AdmitAny: []string{"a", "b"}}, []string{"b"}, false, Verdict{Admitted: true}},
		{"admit-any none present", Labels{AdmitAny: []string{"a", "b"}}, []string{"c"}, false, Verdict{}},
		{"admit-any replaces queue label", Labels{AdmitAny: []string{"a"}}, []string{"queue"}, false, Verdict{}},
		{"admit-any still blocked by failed", Labels{AdmitAny: []string{"a"}}, []string{"a", "queue/failed"}, false, Verdict{}},
		{"admit-all overrides admit-any", Labels{AdmitAny: []string{"a"}, AdmitAll: []string{"a", "b"}}, []string{"a"}, false, Verdict{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.labels.WithDefaults().Evaluate(tc.names, tc.draft)
			if got != tc.want {
				t.Fatalf("Evaluate(%v, draft=%v) = %+v, want %+v", tc.names, tc.draft, got, tc.want)
			}
		})
	}
}

func TestVerdictPR(t *testing.T) {
	pr := Verdict{Hold: true, Priority: 3}.PR(42, "abc123")
	if pr.Number != 42 || pr.HeadSHA != "abc123" || !pr.Hold || pr.Priority != 3 {
		t.Fatalf("PR() = %+v", pr)
	}
}

func TestProfileHive(t *testing.T) {
	l, err := Profile(ProfileHive)
	if err != nil {
		t.Fatal(err)
	}
	l = l.WithDefaults()
	tests := []struct {
		name  string
		names []string
		want  Verdict
	}{
		{"actionable admits", []string{HiveActionableLabel}, Verdict{Admitted: true}},
		{"claimed admits", []string{HiveClaimedLabel}, Verdict{Admitted: true}},
		{"no stage label", []string{"kind/bug"}, Verdict{}},
		{"buzzsaw queue label alone does not admit", []string{DefaultQueueLabel}, Verdict{}},
		{"needs-human holds", []string{HiveClaimedLabel, HiveNeedsHumanLabel}, Verdict{Admitted: true, Hold: true}},
		{"needs-decision holds", []string{HiveActionableLabel, HiveNeedsDecisionLabel}, Verdict{Admitted: true, Hold: true}},
		{"do-not-merge/hold holds", []string{HiveActionableLabel, HiveHoldLabel}, Verdict{Admitted: true, Hold: true}},
		{"plain hold still holds", []string{HiveActionableLabel, DefaultHoldLabel}, Verdict{Admitted: true, Hold: true}},
		{"failed still blocks", []string{HiveActionableLabel, DefaultFailedLabel}, Verdict{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := l.Evaluate(tc.names, false); got != tc.want {
				t.Fatalf("Evaluate(%v) = %+v, want %+v", tc.names, got, tc.want)
			}
		})
	}
	if _, err := Profile("nope"); err == nil {
		t.Fatal("unknown profile accepted")
	}
}
