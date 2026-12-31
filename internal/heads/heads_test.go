package heads

import (
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/testutil"
)

// pushes builds one PR whose heads were created at the given minute offsets
// with the given head commit messages; every head runs one 10 minute job.
func pushes(pr int, offsets []float64, msgs []string, events []string) []ci.Run {
	var runs []ci.Run
	for i, off := range offsets {
		r := ci.Run{ID: int64(pr*100 + i), Workflow: "tests", Conclusion: "success", HeadSHA: string(rune('a'+i)) + string(rune('0'+pr)), Attempt: 1,
			CreatedAt: testutil.Epoch.Add(time.Duration(off * float64(time.Minute))), PRs: []ci.PRRef{{Number: pr, BaseRef: "main"}},
			Jobs: []ci.Job{testutil.Job("unit", "success", off, 10, 5)}}
		if i < len(msgs) {
			r.HeadMessage = msgs[i]
		}
		if i < len(events) {
			r.Event = events[i]
		}
		runs = append(runs, r)
	}
	return runs
}

func TestClassify(t *testing.T) {
	opts := Options{BatteryWindow: 15 * time.Minute, BatchWindow: 3 * time.Hour, MinutesPerHead: 10, WallMinutes: 10}
	tests := []struct {
		name  string
		runs  []ci.Run
		cause string
	}{
		{"merge from base", pushes(1, []float64{0, 60}, []string{"feat: x", "Merge branch 'main' into feat"}, nil), CauseStaleBase},
		{"rebase keeps message", pushes(1, []float64{0, 60}, []string{"feat: x", "feat: x"}, nil), CauseStaleBase},
		{"quick second push", pushes(1, []float64{0, 5}, []string{"feat: x", "feat: x fix typo"}, nil), CausePushBattery},
		{"later new commits", pushes(1, []float64{0, 60}, []string{"feat: x", "feat: x address review"}, nil), CauseNewCommits},
		{"no message, slow push", pushes(1, []float64{0, 60}, nil, nil), CauseNewCommits},
		{"no message, quick push", pushes(1, []float64{0, 14}, nil, nil), CausePushBattery},
		{"merge group", pushes(1, []float64{0, 60}, nil, []string{"", ci.EventMergeGroup}), CauseMergeGroup},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := Attribute(tc.runs, map[int]bool{1: true}, opts)
			if rep.ExtraHeads != 1 || rep.HeadsPerPR != 2 {
				t.Fatalf("want 1 extra head over 2, got %+v", rep)
			}
			c := rep.ByCause(tc.cause)
			if c.Heads != 1 || c.Minutes != 10 || c.Share != 1 {
				t.Errorf("cause %s = %+v, want 1 head, 10 min, share 1; causes %+v", tc.cause, c, rep.Causes)
			}
		})
	}
}

func TestRunLevelCauses(t *testing.T) {
	base := pushes(1, []float64{0}, nil, nil)
	rerun := base[0]
	rerun.ID, rerun.Attempt = 9, 2
	dup := base[0]
	dup.ID = 8
	runs := append(base, rerun, dup)
	rep := Attribute(runs, map[int]bool{1: true}, Options{MinutesPerHead: 10, WallMinutes: 10})
	if rep.ExtraHeads != 0 || rep.ExtraRuns != 2 || rep.HeadsPerPR != 1 {
		t.Fatalf("want 0 extra heads, 2 extra runs: %+v", rep)
	}
	for _, c := range []string{CauseRerun, CauseEventDuplicate} {
		got := rep.ByCause(c)
		if got.Runs != 1 || got.Heads != 0 || got.Minutes != 10 || got.Share != 0.5 {
			t.Errorf("%s = %+v", c, got)
		}
	}
}

func TestUnmergedAndEmpty(t *testing.T) {
	runs := pushes(1, []float64{0, 5}, nil, nil)
	rep := Attribute(runs, map[int]bool{}, Options{})
	if rep.MergedPRs != 0 || len(rep.Causes) != 0 || rep.Label != LabelMeasured {
		t.Errorf("unmerged PR must produce an empty report: %+v", rep)
	}
}

func TestBatchingWindow(t *testing.T) {
	tests := []struct {
		name    string
		offsets []float64
		window  time.Duration
		skipped int
		saved   float64
		latency float64
	}{
		{"single head", []float64{0}, 3 * time.Hour, 0, 0, 0},
		{"two heads in window run first and last", []float64{0, 30}, 3 * time.Hour, 0, 0, 150},
		{"middle heads skipped", []float64{0, 10, 20, 30}, 3 * time.Hour, 2, 20, 150},
		{"outside window starts a new one", []float64{0, 10, 200, 210}, 3 * time.Hour, 0, 0, 170 + 170},
		{"short window", []float64{0, 10, 20, 30}, 15 * time.Minute, 0, 0, 5 + 5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := Attribute(pushes(1, tc.offsets, nil, nil), map[int]bool{1: true}, Options{BatchWindow: tc.window, MinutesPerHead: 10, WallMinutes: 10})
			b := rep.Batching
			if b.Label != LabelEstimate || b.HeadsSkipped != tc.skipped || b.MinutesSaved != tc.saved || b.LatencyAddedPerPR != tc.latency {
				t.Errorf("got %+v, want skipped %d saved %.0f latency %.0f", b, tc.skipped, tc.saved, tc.latency)
			}
		})
	}
}

func TestQueueVerdict(t *testing.T) {
	stale := []string{"feat", "Merge branch 'main' into feat", "Merge branch 'main' into feat", "Merge branch 'main' into feat"}
	fresh := []string{"feat", "feat 2", "feat 3", "feat 4"}
	spread, quick := []float64{0, 60, 120, 180}, []float64{0, 5, 10, 15}
	tests := []struct {
		name    string
		msgs    []string
		offsets []float64
		window  time.Duration
		wall    float64
		verdict string
	}{
		// 4 heads per PR over 4 PRs; 3 stale heads per PR cost 30 min, one queue run costs 10.
		{"stale base at low rate", stale, spread, 24 * time.Hour, 10, VerdictNative},
		// Same stale heads, but the PRs land 4 per hour against a 60 minute wall.
		{"stale base at high rate", stale, spread, time.Hour, 60, VerdictBuzzsaw},
		{"new commits only", fresh, spread, 24 * time.Hour, 10, VerdictNoQueue},
		// Quick pushes at a low rate: batching saves 20 min per PR, but it needs no
		// queue, so neither queue may win on that saving alone.
		{"push battery at low rate", fresh, quick, 24 * time.Hour, 10, VerdictNoQueue},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var runs []ci.Run
			merged := map[int]bool{}
			for pr := 1; pr <= 4; pr++ {
				runs = append(runs, pushes(pr, tc.offsets, tc.msgs, nil)...)
				merged[pr] = true
			}
			opts := Options{BatchWindow: 3 * time.Hour, MinutesPerHead: 10, WallMinutes: tc.wall, Since: testutil.Epoch, Until: testutil.Epoch.Add(tc.window)}
			q := Attribute(runs, merged, opts).Queue
			if q.Verdict != tc.verdict || q.Label != LabelEstimate || q.Reason == "" {
				t.Errorf("verdict %s (%+v), want %s", q.Verdict, q, tc.verdict)
			}
			if q.TodayMinutesPerPR != 40 {
				t.Errorf("today minutes per PR = %v, want 40 measured from heads", q.TodayMinutesPerPR)
			}
		})
	}
}

func TestWindowDefaultsFromEnv(t *testing.T) {
	defaults := Options{BatteryWindow: DefaultBatteryWindow, BatchWindow: DefaultBatchWindow}
	tests := []struct {
		name    string
		battery string
		batch   string
		want    Options
		warns   int
	}{
		{"unset", "", "", defaults, 0},
		{"valid", "5", "90", Options{BatteryWindow: 5 * time.Minute, BatchWindow: 90 * time.Minute}, 0},
		{"unparseable", "1.5", "1Om", defaults, 2},
		{"zero", "0", "0", defaults, 2},
		{"negative", "-5", "-5", defaults, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(BatteryWindowEnv, tc.battery)
			t.Setenv(BatchWindowEnv, tc.batch)
			log, restore := testutil.CaptureLog()
			defer restore()

			// Repeated attribution should warn only once per rejected value.
			for range 2 {
				if got := (Options{}).withDefaults(); got != tc.want {
					t.Fatalf("got %+v, want %+v", got, tc.want)
				}
			}
			testutil.WantWarns(t, log, tc.warns, "level=WARN",
				BatteryWindowEnv, tc.battery, "keeping default 15",
				BatchWindowEnv, tc.batch, "keeping default 180")
		})
	}
}
