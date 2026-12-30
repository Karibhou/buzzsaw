// The optional-capability helpers and the retention arithmetic, exercised
// apart from the job timing table in ci_test.go.
package ci

import (
	"testing"
	"time"
)

// scopeAdapter implements EventScope; the zero value lists every event.
type scopeAdapter struct {
	Adapter
	events []string
}

func (a scopeAdapter) ListedEvents() []string { return a.events }

func TestListedEventsDefaultsToPullRequests(t *testing.T) {
	// An EventScope reporting nil means every event, and passes through.
	if got := ListedEvents(scopeAdapter{}); got != nil {
		t.Fatalf("ListedEvents(EventScope nil slice) = %v, want nil (every event)", got)
	}
	custom := []string{EventSchedule, EventMergeGroup}
	if got := ListedEvents(scopeAdapter{events: custom}); len(got) != 2 || got[0] != EventSchedule {
		t.Fatalf("ListedEvents(custom) = %v, want %v", got, custom)
	}
	plain := struct{ Adapter }{}
	if got := ListedEvents(plain); len(got) != 1 || got[0] != EventPullRequest {
		t.Fatalf("ListedEvents(plain adapter) = %v, want [pull_request]", got)
	}
}

func TestNewMinutesBasis(t *testing.T) {
	if _, ok := NewMinutesBasis(0, 10); ok {
		t.Fatal("ok must be false when no run was estimated")
	}
	if _, ok := NewMinutesBasis(3, 0); ok {
		t.Fatal("ok must be false with no runs")
	}
	b, ok := NewMinutesBasis(2, 8)
	if !ok {
		t.Fatal("ok must be true with estimates and runs")
	}
	if b.EstimatedRuns != 2 || b.EstimatedShare != 0.25 {
		t.Fatalf("basis = %+v, want 2 of 8 at 0.25", b)
	}
	if b.Note == "" {
		t.Fatal("note must explain the estimate")
	}
}

func TestArtifactRetentionDays(t *testing.T) {
	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		a    Artifact
		want float64
	}{
		{"30 day window", Artifact{CreatedAt: created, ExpiresAt: created.Add(30 * 24 * time.Hour)}, 30},
		{"missing created", Artifact{ExpiresAt: created}, 0},
		{"missing expiry", Artifact{CreatedAt: created}, 0},
		{"expiry before created", Artifact{CreatedAt: created, ExpiresAt: created.Add(-time.Hour)}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.a.RetentionDays(); got != tc.want {
				t.Fatalf("RetentionDays() = %v, want %v", got, tc.want)
			}
		})
	}
}
