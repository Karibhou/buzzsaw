package ci

import (
	"testing"
	"time"
)

func TestJobTiming(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		job       Job
		wantRan   bool
		wantMin   float64
		wantQueue float64
		wantQOK   bool
	}{
		{
			name:    "completed job",
			job:     Job{Conclusion: ConclusionSuccess, CreatedAt: t0, StartedAt: t0.Add(30 * time.Second), CompletedAt: t0.Add(30*time.Second + 5*time.Minute)},
			wantRan: true, wantMin: 5, wantQueue: 30, wantQOK: true,
		},
		{
			name: "skipped job consumes nothing and has no queue time",
			job:  Job{Conclusion: ConclusionSkipped, CreatedAt: t0, StartedAt: t0.Add(time.Second), CompletedAt: t0.Add(time.Minute)},
		},
		{
			name:    "never started",
			job:     Job{Conclusion: ConclusionCancelled, CreatedAt: t0},
			wantRan: false,
		},
		{
			name:    "started but not completed",
			job:     Job{Conclusion: ConclusionFailure, CreatedAt: t0, StartedAt: t0.Add(10 * time.Second)},
			wantRan: false, wantQueue: 10, wantQOK: true,
		},
		{
			name:    "start before create clamps queue to zero",
			job:     Job{Conclusion: ConclusionSuccess, CreatedAt: t0, StartedAt: t0.Add(-5 * time.Second), CompletedAt: t0.Add(time.Minute)},
			wantRan: true, wantMin: 65.0 / 60, wantQueue: 0, wantQOK: true,
		},
		{
			name:    "missing created time has no queue time",
			job:     Job{Conclusion: ConclusionSuccess, StartedAt: t0, CompletedAt: t0.Add(time.Minute)},
			wantRan: true, wantMin: 1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.job.Ran(); got != c.wantRan {
				t.Errorf("Ran() = %v, want %v", got, c.wantRan)
			}
			if got := c.job.Minutes(); got != c.wantMin {
				t.Errorf("Minutes() = %v, want %v", got, c.wantMin)
			}
			q, ok := c.job.QueueSeconds()
			if ok != c.wantQOK || q != c.wantQueue {
				t.Errorf("QueueSeconds() = %v, %v, want %v, %v", q, ok, c.wantQueue, c.wantQOK)
			}
		})
	}
}
