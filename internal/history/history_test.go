package history

import (
	"path/filepath"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 17, 14, 20, 0, 0, time.UTC)

func TestRecordPersistsAndMissingBucketsAreNull(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h", "x.json")
	s := Open(path, 6*time.Hour, 100)
	if !s.Empty() {
		t.Fatal("new store must be empty")
	}
	if err := s.Record(now.Add(-2*time.Hour), map[string]float64{MergesPerHr: 3}); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(now, map[string]float64{MergesPerHr: 0, QueueP50: 12}); err != nil {
		t.Fatal(err)
	}
	v := Open(path, 6*time.Hour, 100).View(now)
	m := v.Stats[MergesPerHr]
	if len(m.Values) != 6 || m.Better != "up" {
		t.Fatalf("grid %d better %s", len(m.Values), m.Better)
	}
	if m.Values[5] == nil || *m.Values[5] != 0 {
		t.Fatalf("a real zero must stay zero: %v", m.Values[5])
	}
	if m.Values[4] != nil || m.Values[3] == nil || *m.Values[3] != 3 {
		t.Fatalf("missing bucket must be null: %v", m.Values)
	}
	if v.Stats[ThrottledPct].Values[5] != nil {
		t.Fatal("unrecorded stat must be null")
	}
}

func TestRetentionAndCap(t *testing.T) {
	s := Open("", 3*time.Hour, 2)
	for h := 5; h >= 0; h-- {
		s.Record(now.Add(-time.Duration(h)*time.Hour), map[string]float64{HeadsPerPR: float64(h)})
	}
	if len(s.f.Buckets) != 2 {
		t.Fatalf("cap not enforced: %d", len(s.f.Buckets))
	}
	s2 := Open("", 3*time.Hour, 100)
	s2.Record(now.Add(-10*time.Hour), map[string]float64{HeadsPerPR: 1})
	s2.Record(now, map[string]float64{HeadsPerPR: 2})
	if len(s2.f.Buckets) != 1 {
		t.Fatalf("retention not enforced: %d", len(s2.f.Buckets))
	}
}

func TestBackfillNeverOverwrites(t *testing.T) {
	s := Open("", 24*time.Hour, 100)
	cur := now.Truncate(time.Hour)
	s.Record(now, map[string]float64{MinutesPerPR: 50})
	err := s.Backfill(now, map[time.Time]map[string]float64{
		cur:                     {MinutesPerPR: 1},
		cur.Add(-time.Hour):     {MinutesPerPR: 40},
		cur.Add(-2 * time.Hour): {},
		cur.Add(-3 * time.Hour): {MinutesPerPR: 30},
	})
	if err != nil {
		t.Fatal(err)
	}
	v := s.View(now)
	vals := v.Stats[MinutesPerPR].Values
	n := len(vals)
	if *vals[n-1] != 50 || *vals[n-2] != 40 || vals[n-3] != nil || *vals[n-4] != 30 || v.BackfilledUntil == nil {
		t.Fatalf("%v until=%v", vals[n-4:], v.BackfilledUntil)
	}
}

func TestThrottleSpans(t *testing.T) {
	s := Open("", 24*time.Hour, 100)
	s.AddThrottleSample(now, false)
	s.AddThrottleSample(now.Add(10*time.Minute), true)
	s.AddThrottleSample(now.Add(20*time.Minute), false)
	spans, known := s.ThrottleSpans(now, now.Add(time.Hour))
	if !known || len(spans) != 1 || spans[0][1].Sub(spans[0][0]) != 10*time.Minute {
		t.Fatalf("%v %v", spans, known)
	}
	if _, known := s.ThrottleSpans(now.Add(-time.Hour), now); known {
		t.Fatal("before first sample the split is unknown")
	}
}
