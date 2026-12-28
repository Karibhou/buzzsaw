package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

// tipForge answers only BaseTip.
type tipForge struct {
	Forge
	err error
}

func (f tipForge) BaseTip(context.Context, string) (string, error) { return "tip", f.err }

func TestRefusedLanding(t *testing.T) {
	refusal, readErr := errors.New("protected"), errors.New("unreachable")
	for _, tc := range []struct {
		name     string
		ancestor bool
		tipErr   error
		err      error
		want     []error
	}{
		{name: "base moved", want: []error{ErrBaseMoved}},
		{name: "base unmoved", ancestor: true, want: []error{refusal}},
		{name: "tip unreadable", ancestor: true, tipErr: readErr, want: []error{refusal, readErr}},
		{name: "ancestry unreadable", err: readErr, want: []error{refusal, readErr}},
	} {
		got := RefusedLanding(context.Background(), tipForge{err: tc.tipErr}, "main", refusal, func(string) (bool, error) { return tc.ancestor, tc.err })
		for _, e := range []error{ErrBaseMoved, refusal, readErr} {
			if errors.Is(got, e) != slices.Contains(tc.want, e) {
				t.Errorf("%s: got %v, want exactly %v", tc.name, got, tc.want)
			}
		}
	}
}

func TestErrBaseMovedIsWrappable(t *testing.T) {
	wrapped := fmt.Errorf("land: %w", ErrBaseMoved)
	if !errors.Is(wrapped, ErrBaseMoved) {
		t.Fatal("errors.Is did not match ErrBaseMoved through a wrapped error")
	}
}
