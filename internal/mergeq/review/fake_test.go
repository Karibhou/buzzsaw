package review

import (
	"context"
	"errors"
	"testing"
)

// The in-memory Gate starts unknown, records entries per PR (replacing an
// earlier entry for the same PR), copies its report so a caller cannot mutate
// the fake's state, and surfaces a configured error until it is cleared.
func TestFakeGate(t *testing.T) {
	g := NewFake()
	rep, err := g.Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Capacity.HeadroomPct != Unknown || rep.Capacity.FreeSlots != Unknown {
		t.Fatalf("fresh capacity = %+v, want unknown", rep.Capacity)
	}
	g.Set(Entry{Number: 7, State: Throttled})
	g.Set(Entry{Number: 8, State: Throttled})
	g.Set(Entry{Number: 7, State: Ready})
	rep, err = g.Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Entries) != 2 {
		t.Fatalf("entries = %+v, want one per PR", rep.Entries)
	}
	byNumber := map[int]Entry{}
	for _, e := range rep.Entries {
		byNumber[e.Number] = e
	}
	if byNumber[7].State != Ready {
		t.Fatalf("PR 7 state = %v, want the replaced entry", byNumber[7].State)
	}
	// Mutating the returned report must not change what the fake holds.
	rep.Entries[0] = Entry{Number: 99}
	if again, _ := g.Report(context.Background()); len(again.Entries) != 2 {
		t.Fatalf("mutating a report changed the fake: %+v", again.Entries)
	}
	g.SetCapacity(Capacity{HeadroomPct: 50, FreeSlots: 3})
	rep, _ = g.Report(context.Background())
	if rep.Capacity.FreeSlots != 3 {
		t.Fatalf("capacity = %+v, want the one set", rep.Capacity)
	}
	sentinel := errors.New("gate down")
	g.SetError(sentinel)
	if _, err := g.Report(context.Background()); !errors.Is(err, sentinel) {
		t.Fatalf("Report error = %v, want the sentinel", err)
	}
	g.SetError(nil)
	if _, err := g.Report(context.Background()); err != nil {
		t.Fatalf("Report error = %v after clearing, want nil", err)
	}
}
