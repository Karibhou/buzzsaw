package obs

import (
	"strings"
	"testing"
	"time"
)

// Read must count every line it drops, so a torn or hand-joined event log
// cannot shorten a report with no signal.
func TestReadCountsSkippedLines(t *testing.T) {
	event := `{"t":"2026-12-16T00:00:00Z","variant":"a","ev":"admit","pr":1}`
	tests := []struct {
		name string
		in   string
		evs  int
		skip int
	}{
		{"clean log", event + "\n", 1, 0},
		{"torn trailing write", event + "\n" + `{"t":"2026-12-16T00:01:0`, 1, 1},
		{"line that is not JSON", event + "\n2026-12-16 queue: panic\n", 1, 1},
		{"object without an event name", event + "\n" + `{"t":"2026-12-16T00:01:00Z"}` + "\n", 1, 1},
		{"joined rotations with a stray blank line", event + "\n\n", 1, 1},
		{"only damage", "not an event\n", 0, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			evs, skipped, err := Read(strings.NewReader(tc.in))
			if err != nil {
				t.Fatal(err)
			}
			if len(evs) != tc.evs {
				t.Fatalf("parsed %d events, want %d", len(evs), tc.evs)
			}
			if skipped != tc.skip {
				t.Fatalf("skipped = %d, want %d", skipped, tc.skip)
			}
		})
	}
}

func TestSummarizeCountsFailuresAndIgnoresOtherVariants(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	evs := []Event{
		{T: at(0), Variant: "a", Ev: EvAdmit, PR: 1},
		{T: at(0), Variant: "a", Ev: EvAdmit, PR: 2},
		{T: at(1), Variant: "a", Ev: EvBuild, PRs: []int{1, 2}},
		{T: at(2), Variant: "a", Ev: EvResult, PRs: []int{1, 2}, OK: false}, // bisect
		{T: at(3), Variant: "a", Ev: EvBuild, PRs: []int{1}},
		{T: at(4), Variant: "a", Ev: EvResult, PRs: []int{1}, OK: false}, // red single
		{T: at(4), Variant: "a", Ev: EvEject, PR: 1},
		{T: at(5), Variant: "a", Ev: EvConflict, PR: 2},
		{T: at(5), Variant: "a", Ev: EvCancel, PRs: []int{2}},
		{T: at(6), Variant: "a", Ev: EvMoved},
		{T: at(7), Variant: "a", Ev: EvLand, PRs: []int{2}},
		{T: at(8), Variant: "a", Ev: EvLand, PRs: []int{2}}, // duplicate land keeps first time
		{T: at(9), Variant: "a", Ev: EvStats},               // stats never widen the window
		{T: at(90), Variant: "b", Ev: EvAdmit, PR: 9},
	}
	s := Summarize(evs, "a", 10)
	type counts struct{ admitted, builds, bisects, red, conflicts, ejected, cancelled, moved, merged int }
	got := counts{s.Admitted, s.Builds, s.Bisects, s.RedSingles, s.Conflicts, s.Ejected, s.Cancelled, s.BaseMoved, s.Merged}
	if want := (counts{2, 2, 1, 1, 1, 1, 1, 1, 1}); got != want {
		t.Fatalf("counters = %+v, want %+v", got, want)
	}
	if s.AvgBatch != 1.5 || s.BatchHist[2] != 1 || s.BatchHist[1] != 1 {
		t.Fatalf("batch stats wrong: avg %v hist %v", s.AvgBatch, s.BatchHist)
	}
	if got := s.LandTimes[2]; !got.Equal(at(7)) {
		t.Fatalf("first land must win, got %v", got)
	}
	if d := s.Hours - 8.0/60; d > 1e-9 || d < -1e-9 {
		t.Fatalf("hours must span variant events only, got %v", s.Hours)
	}
	if s.BuildsPerMrg != 2 || s.ExtraMinPerM != 20 {
		t.Fatalf("per-merge cost wrong: %v %v", s.BuildsPerMrg, s.ExtraMinPerM)
	}
	if s.TTMp50 != 7*time.Minute {
		t.Fatalf("ttm p50 = %v", s.TTMp50)
	}
}

func TestSummarizeCountsGateFailOpenPerVariant(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	evs := []Event{
		{T: t0, Variant: "a", Ev: EvGate, OK: false, Detail: "hive down"},
		{T: t0.Add(time.Minute), Variant: "a", Ev: EvGate, OK: false, Detail: "token rejected"},
		{T: t0.Add(2 * time.Minute), Variant: "a", Ev: EvGate, OK: true}, // a recovery marker is not a failure
		{T: t0.Add(3 * time.Minute), Variant: "b", Ev: EvGate, OK: false},
	}
	if s := Summarize(evs, "a", 10); s.GateErrors != 2 {
		t.Fatalf("gate fail-open windows = %d, want 2", s.GateErrors)
	}
	if s := Summarize(evs, "b", 10); s.GateErrors != 1 {
		t.Fatalf("other variants must count their own, got %d", s.GateErrors)
	}
}

func TestSummarizeCountsTickErrorsPerVariant(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		variant string
		want    int
	}{
		{name: "primary variant", variant: "a", want: 2},
		{name: "other variant", variant: "b", want: 1},
	}
	evs := []Event{
		{T: t0, Variant: "a", Ev: EvTick, OK: false, Detail: "forge 503"},
		{T: t0.Add(2 * time.Minute), Variant: "a", Ev: EvTick, OK: false, Detail: "token revoked"},
		{T: t0.Add(3 * time.Minute), Variant: "a", Ev: EvTick, OK: true},
		{T: t0.Add(4 * time.Minute), Variant: "b", Ev: EvTick, OK: false, Detail: "timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if s := Summarize(evs, tc.variant, 10); s.TickErrors != tc.want {
				t.Fatalf("tick errors = %d, want %d", s.TickErrors, tc.want)
			}
		})
	}
}

func TestSummarizeEmptyVariantIsZero(t *testing.T) {
	s := Summarize([]Event{{T: time.Now(), Variant: "x", Ev: EvAdmit, PR: 1}}, "none", 10)
	if s.Admitted != 0 || s.Hours != 0 || s.MergesPerHr != 0 || s.BuildsPerMrg != 0 || s.TTMp50 != 0 {
		t.Fatalf("expected zero summary, got %+v", s)
	}
}

func TestVariantsSortedAndDeduped(t *testing.T) {
	got := Variants([]Event{{Variant: "b"}, {Variant: "a"}, {Variant: "b"}})
	if strings.Join(got, ",") != "a,b" {
		t.Fatalf("got %v", got)
	}
	if len(Variants(nil)) != 0 {
		t.Fatal("no events must give no variants")
	}
}

func TestMarkdownRendersRowPerSummary(t *testing.T) {
	out := Markdown([]Summary{{Variant: "v1", Hours: 1.5, Admitted: 3, Merged: 2, CommentLost: 1, GateErrors: 2, TickErrors: 3, TTMp50: 90*time.Second + 400*time.Millisecond}, {Variant: "v2"}})
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("want header, rule and 2 rows, got %d lines:\n%s", len(lines), out)
	}
	if !strings.HasPrefix(lines[2], "| v1 | 1.50 | 3 | 2 |") || !strings.Contains(lines[2], "| 1m30s |") {
		t.Fatalf("row one wrong: %s", lines[2])
	}
	if !strings.Contains(lines[0], "Gate fail-open") || !strings.Contains(lines[0], "Tick errors") || !strings.Contains(lines[2], "| 1 | 2 | 3 | 1m30s |") {
		t.Fatalf("gate/tick columns missing or misplaced:\n%s", out)
	}
	if !strings.HasPrefix(lines[3], "| v2 | 0.00 | 0 | 0 |") {
		t.Fatalf("row two wrong: %s", lines[3])
	}
}
