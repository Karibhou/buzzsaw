package forge

import (
	"net/http"
	"testing"
	"time"
)

// A response without the remaining header must leave the last observation
// untouched, and a missing reset header must keep the previous reset time.
func TestRateTrackerNote(t *testing.T) {
	tr := NewRateTracker("X-Remaining", "X-Reset")
	if _, known := tr.Budget(); known {
		t.Fatal("budget must be unknown before any response")
	}
	reset := time.Unix(1700000000, 0)
	resp := &http.Response{Header: http.Header{}}
	resp.Header.Set("X-Remaining", "42")
	resp.Header.Set("X-Reset", "1700000000")
	tr.Note(resp)
	b, known := tr.Budget()
	if !known || b.Remaining != 42 || !b.Reset.Equal(reset) {
		t.Fatalf("budget = %+v known=%v, want remaining 42 and reset %v", b, known, reset)
	}
	// Same remaining, no reset header: reset is kept.
	resp2 := &http.Response{Header: http.Header{}}
	resp2.Header.Set("X-Remaining", "40")
	tr.Note(resp2)
	b, _ = tr.Budget()
	if b.Remaining != 40 || !b.Reset.Equal(reset) {
		t.Fatalf("budget = %+v, want remaining 40 and the old reset", b)
	}
	// No remaining header at all: nothing changes.
	resp3 := &http.Response{Header: http.Header{}}
	resp3.Header.Set("X-Reset", "1700000099")
	tr.Note(resp3)
	b, _ = tr.Budget()
	if b.Remaining != 40 || !b.Reset.Equal(reset) {
		t.Fatalf("budget = %+v, want the last observation untouched", b)
	}
}
