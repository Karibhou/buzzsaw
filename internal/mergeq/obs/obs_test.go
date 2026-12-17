package obs

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
)

func TestRecorderAndSummary(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	f := fake.New("main", clock, 10*time.Minute)
	var buf bytes.Buffer
	rec := NewRecorder(f, &buf, "v")
	rec.Now = clock
	q := mergeq.New(rec, mergeq.Config{Base: "main", BatchSize: 3, Depth: 2, MaxWait: time.Minute, Now: clock})
	for i := 1; i <= 3; i++ {
		f.AddPR(i, "main", map[string]string{string(rune('a' + i)): "x"}, 0)
		f.Enqueue(i)
	}
	for end := now.Add(30 * time.Minute); now.Before(end); now = now.Add(30 * time.Second) {
		if err := q.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	evs, err := Read(&buf)
	if err != nil {
		t.Fatal(err)
	}
	s := Summarize(evs, "v", 100)
	if s.Admitted != 3 || s.Merged != 3 || s.Builds != 1 || s.AvgBatch != 3 || s.ExtraMinPerM < 33 || s.ExtraMinPerM > 34 {
		t.Fatalf("unexpected summary %+v", s)
	}
	if s.TTMp50 < 10*time.Minute {
		t.Fatalf("time to merge must include CI: %v", s.TTMp50)
	}
}

func TestPercentileRule(t *testing.T) {
	four := []time.Duration{40 * time.Second, 10 * time.Second, 30 * time.Second, 20 * time.Second}
	tests := []struct {
		name string
		d    []time.Duration
		p    int
		want time.Duration
	}{
		{"p50 of 4 is the 2nd value", four, 50, 20 * time.Second},
		{"p90 of 4 is the 4th value", four, 90, 40 * time.Second},
		{"empty is zero", nil, 50, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Percentile(tc.d, tc.p); got != tc.want {
				t.Fatalf("Percentile(%v, %d) = %v, want %v", tc.d, tc.p, got, tc.want)
			}
		})
	}
}
