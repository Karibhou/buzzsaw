package forge

import (
	"errors"
	"fmt"
	"testing"
)

func TestStateString(t *testing.T) {
	tests := []struct {
		state State
		want  string
	}{
		{Pending, "pending"},
		{Success, "success"},
		{Failure, "failure"},
		{State(99), "pending"},
	}
	for _, tc := range tests {
		if got := tc.state.String(); got != tc.want {
			t.Errorf("State(%d).String() = %q, want %q", int(tc.state), got, tc.want)
		}
	}
}

// A commit with no CI signal yet must read as Pending, so the zero Status is
// never mistaken for a verdict.
func TestZeroStatusIsPending(t *testing.T) {
	var s Status
	if s.State != Pending {
		t.Fatalf("zero Status.State = %v, want pending", s.State)
	}
}

func TestConflictError(t *testing.T) {
	err := error(&ConflictError{PR: 42})
	if got, want := err.Error(), "forge: merge conflict for PR #42"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}

	wrapped := fmt.Errorf("build batch: %w", err)
	var ce *ConflictError
	if !errors.As(wrapped, &ce) {
		t.Fatal("errors.As did not find *ConflictError through a wrapped error")
	}
	if ce.PR != 42 {
		t.Errorf("ConflictError.PR = %d, want 42", ce.PR)
	}
}

func TestErrBaseMovedIsWrappable(t *testing.T) {
	wrapped := fmt.Errorf("land: %w", ErrBaseMoved)
	if !errors.Is(wrapped, ErrBaseMoved) {
		t.Fatal("errors.Is did not match ErrBaseMoved through a wrapped error")
	}
}
