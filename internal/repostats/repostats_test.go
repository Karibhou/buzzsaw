package repostats

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// base is a fixed clock for the tests.
var base = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

// mustRecord records samples into the store, failing the test on a write
// error.
func mustRecord(t *testing.T, s *Store, at time.Time, samples ...Sample) {
	t.Helper()
	if err := s.Record(at, samples); err != nil {
		t.Fatal(err)
	}
}

// checksSample builds one checks stage sample carrying the wait/run split.
func checksSample(key string, mins float64, at time.Time) Sample {
	wait, run := mins/2, mins/2
	return Sample{Stage: StageChecks, Key: key, Minutes: mins, At: at, WaitMinutes: &wait, RunMinutes: &run}
}

func stage(t *testing.T, stages []Stage, name string) Stage {
	t.Helper()
	for _, s := range stages {
		if s.Stage == name {
			return s
		}
	}
	t.Fatalf("stage %q not found in %+v", name, stages)
	return Stage{}
}

func wantPtr(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Errorf("%s is null, want %.2f", name, want)
		return
	}
	if *got != want {
		t.Errorf("%s = %.2f, want %.2f", name, *got, want)
	}
}

// TestStatsAggregatesStages covers the whole aggregation: stages in a fixed
// order, p50 and p90 from the stored samples (not from medians of medians),
// the checks wait/run split carried along, and the measured/estimate label.
func TestStatsAggregatesStages(t *testing.T) {
	s := Open("", 7*24*time.Hour, 100)
	var samples []Sample
	for i, m := range []float64{10, 20, 30, 40} {
		samples = append(samples, checksSample(keyFor(i), m, base.Add(-time.Duration(i+1)*time.Hour)))
	}
	for i, m := range []float64{60, 70, 80, 90} {
		samples = append(samples, Sample{Stage: StageReviewWait, Key: keyFor(10 + i), Minutes: m,
			At: base.Add(-time.Duration(i+1) * time.Hour), Estimated: i == 0})
	}
	for i, m := range []float64{5, 6, 7, 8} {
		samples = append(samples, Sample{Stage: StageInReview, Key: keyFor(20 + i), Minutes: m,
			At: base.Add(-time.Duration(i+1) * time.Hour)})
	}
	mustRecord(t, s, base, samples...)
	stages := s.Stats(base, 3)
	if len(stages) != 3 {
		t.Fatalf("got %d stages, want 3: %+v", len(stages), stages)
	}
	// Fixed order: checks, review_wait, in_review.
	for i, want := range []string{StageChecks, StageReviewWait, StageInReview} {
		if stages[i].Stage != want {
			t.Errorf("stage %d = %q, want %q", i, stages[i].Stage, want)
		}
	}
	c := stage(t, stages, StageChecks)
	if c.Samples != 4 || c.Label != LabelMeasured || c.BelowMin {
		t.Errorf("checks = %+v", c)
	}
	// p50 of 4 samples is the 3rd value, p90 the 4th (nearest rank).
	wantPtr(t, "checks p50", c.P50Minutes, 30)
	wantPtr(t, "checks p90", c.P90Minutes, 40)
	wantPtr(t, "checks wait p50", c.WaitP50, 15)
	wantPtr(t, "checks wait p90", c.WaitP90, 20)
	wantPtr(t, "checks run p50", c.RunP50, 15)
	wantPtr(t, "checks run p90", c.RunP90, 20)
	if !c.WindowStart.Equal(base.Add(-7*24*time.Hour)) || !c.WindowEnd.Equal(base) {
		t.Errorf("checks window = [%v, %v]", c.WindowStart, c.WindowEnd)
	}
	if !c.AsOf.Equal(base) {
		t.Errorf("checks as_of = %v, want %v", c.AsOf, base)
	}
	w := stage(t, stages, StageReviewWait)
	if w.Samples != 4 || w.Label != LabelEstimate {
		t.Errorf("review_wait = %+v, want the estimate label when any sample is estimated", w)
	}
	wantPtr(t, "review_wait p50", w.P50Minutes, 80)
	if w.WaitP50 != nil || w.RunP50 != nil {
		t.Errorf("review_wait carries a checks split: %+v", w)
	}
	r := stage(t, stages, StageInReview)
	if r.Samples != 4 || r.Label != LabelMeasured {
		t.Errorf("in_review = %+v", r)
	}
	wantPtr(t, "in_review p50", r.P50Minutes, 7)
	wantPtr(t, "in_review p90", r.P90Minutes, 8)
}

func keyFor(i int) string { return fmt.Sprintf("k%d", i) }

// TestStatsBelowMinimum covers the sample gate: below the minimum a stage says
// so with its samples and no durations, and it is never dropped to zero.
func TestStatsBelowMinimum(t *testing.T) {
	s := Open("", 7*24*time.Hour, 100)
	var samples []Sample
	for i := 0; i < 3; i++ {
		samples = append(samples, Sample{Stage: StageChecks, Key: keyFor(i), Minutes: 10, At: base})
	}
	mustRecord(t, s, base, samples...)
	stages := s.Stats(base, 5)
	if len(stages) != 1 {
		t.Fatalf("got %d stages, want 1: %+v", len(stages), stages)
	}
	c := stages[0]
	if !c.BelowMin || c.Samples != 3 || c.P50Minutes != nil || c.P90Minutes != nil || c.WaitP50 != nil || c.RunP50 != nil {
		t.Errorf("below minimum stage = %+v, want samples 3, no durations", c)
	}
	// A stage with no samples in the window is left out entirely.
	if got := s.Stats(base.Add(8*24*time.Hour), 5); len(got) != 0 {
		t.Errorf("stages outside the window = %+v, want none", got)
	}
}

// TestWindowRolls covers samples leaving the window: figures describe the
// rolling window only, and a later record drops what left it.
func TestWindowRolls(t *testing.T) {
	s := Open("", 24*time.Hour, 100)
	old := checksSample("old", 99, base.Add(-23*time.Hour))
	mustRecord(t, s, base, old)
	if c := stage(t, s.Stats(base, 1), StageChecks); c.Samples != 1 {
		t.Errorf("samples = %d, want 1", c.Samples)
	}
	later := base.Add(2 * time.Hour)
	mustRecord(t, s, later, checksSample("new", 5, later.Add(-time.Hour)))
	stages := s.Stats(later, 1)
	if len(stages) != 1 {
		t.Fatalf("got %d stages, want 1: %+v", len(stages), stages)
	}
	c := stage(t, stages, StageChecks)
	if c.Samples != 1 {
		t.Errorf("samples = %d, want 1 (the old sample left the window)", c.Samples)
	}
	wantPtr(t, "p50", c.P50Minutes, 5)
	if !c.WindowStart.Equal(later.Add(-24 * time.Hour)) {
		t.Errorf("window_start = %v, want %v", c.WindowStart, later.Add(-24*time.Hour))
	}
}

// TestStorePersistsAcrossRestart covers the restart: samples recorded in one
// process are served by a store opened from the same file afterwards.
func TestStorePersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "acme__widgets.json")
	first := Open(path, 7*24*time.Hour, 100)
	mustRecord(t, first, base, checksSample("pr/1", 12, base.Add(-time.Hour)))
	reopened := Open(path, 7*24*time.Hour, 100)
	if got := reopened.LastRecord(); !got.Equal(base) {
		t.Errorf("as_of = %v, want %v", got, base)
	}
	c := stage(t, reopened.Stats(base, 1), StageChecks)
	if c.Samples != 1 {
		t.Fatalf("samples = %d, want 1", c.Samples)
	}
	wantPtr(t, "p50", c.P50Minutes, 12)
	wantPtr(t, "wait p50", c.WaitP50, 6)
	wantPtr(t, "run p50", c.RunP50, 6)
}

// TestStoreCapDropsOldest covers the size limit: beyond the cap the oldest
// samples are dropped, so the store stays bounded.
func TestStoreCapDropsOldest(t *testing.T) {
	s := Open("", 7*24*time.Hour, 3)
	var samples []Sample
	for i := 0; i < 5; i++ {
		samples = append(samples, checksSample(keyFor(i), float64(i+1), base.Add(-time.Duration(5-i)*time.Hour)))
	}
	mustRecord(t, s, base, samples...)
	c := stage(t, s.Stats(base, 1), StageChecks)
	if c.Samples != 3 {
		t.Fatalf("samples = %d, want 3 (the cap)", c.Samples)
	}
	wantPtr(t, "p50", c.P50Minutes, 4)
	wantPtr(t, "p90", c.P90Minutes, 5)
}

// TestRecordDedupesByKey covers the overwrite rule: a refresh that sees the
// same change again replaces its sample instead of counting it twice, and an
// open change recorded closed later keeps one sample.
func TestRecordDedupesByKey(t *testing.T) {
	s := Open("", 7*24*time.Hour, 100)
	mustRecord(t, s, base, checksSample("pr/7", 10, base.Add(-2*time.Hour)))
	mustRecord(t, s, base, checksSample("pr/7", 25, base.Add(-time.Hour)))
	c := stage(t, s.Stats(base, 1), StageChecks)
	if c.Samples != 1 {
		t.Fatalf("samples = %d, want 1", c.Samples)
	}
	wantPtr(t, "p50", c.P50Minutes, 25)
}

// rejectKeyless records one sample without a key and fails the test when the
// store accepts it.
func rejectKeyless(t *testing.T, s *Store, at time.Time) {
	t.Helper()
	if err := s.Record(at, []Sample{{Stage: StageChecks, Minutes: 5, At: at}}); err == nil {
		t.Fatalf("keyless sample at %v: err = nil, want an error", at)
	}
}

// TestRecordRejectsKeylessSample covers the guard: a sample without a key
// cannot be deduplicated, so it is refused rather than silently counted every
// refresh. The refusal leaves no trace: neither the in-memory store nor its
// file moves, so a rejected call cannot leave the memory ahead of the file.
func TestRecordRejectsKeylessSample(t *testing.T) {
	s := Open("", 7*24*time.Hour, 100)
	rejectKeyless(t, s, base)
	path := filepath.Join(t.TempDir(), "store.json")
	s = Open(path, 7*24*time.Hour, 100)
	mustRecord(t, s, base, checksSample("pr/7", 15, base))
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	later := base.Add(time.Hour)
	rejectKeyless(t, s, later)
	if !s.LastRecord().Equal(base) {
		t.Errorf("as_of = %v, want the accepted record's %v", s.LastRecord(), base)
	}
	c := stage(t, s.Stats(later, 1), StageChecks)
	if c.Samples != 1 || c.P50Minutes == nil || *c.P50Minutes != 15 {
		t.Errorf("checks = %+v, want the accepted sample only", c)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("the rejected call rewrote the store file")
	}
}

// TestOpenDiscardsUnreadableFile covers the startup path: a corrupt store
// starts empty rather than failing the process.
func TestOpenDiscardsUnreadableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	if err := os.WriteFile(path, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := Open(path, 7*24*time.Hour, 100)
	if got := s.Stats(base, 1); len(got) != 0 {
		t.Errorf("stages = %+v, want none from a corrupt file", got)
	}
}
