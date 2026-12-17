package review

import (
	"context"
	"sync"
)

// Fake is an in-memory Gate for tests.
type Fake struct {
	mu  sync.Mutex
	rep Report
	err error
}

// NewFake starts with unknown capacity and no entries.
func NewFake() *Fake {
	return &Fake{rep: Report{Capacity: Capacity{HeadroomPct: Unknown, FreeSlots: Unknown}}}
}

// Set records the status of one head, replacing any earlier entry for the PR.
func (f *Fake) Set(e Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.rep.Entries {
		if f.rep.Entries[i].Number == e.Number {
			f.rep.Entries[i] = e
			return
		}
	}
	f.rep.Entries = append(f.rep.Entries, e)
}

// SetCapacity replaces the reviewer pool state.
func (f *Fake) SetCapacity(c Capacity) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rep.Capacity = c
}

// SetError makes Report fail until cleared with nil.
func (f *Fake) SetError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// Report implements Gate.
func (f *Fake) Report(context.Context) (Report, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return Report{}, f.err
	}
	return Report{Capacity: f.rep.Capacity, Entries: append([]Entry(nil), f.rep.Entries...)}, nil
}

var _ Gate = (*Fake)(nil)
