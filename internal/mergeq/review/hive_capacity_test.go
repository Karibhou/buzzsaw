package review

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

const headroomBody = `{"readings":true,"providers":[{"available":true,"pct_remaining":7}]}`

func TestHiveGateCapacity(t *testing.T) {
	items := `"items":[
	 {"repo":"o/r","number":1,"head_sha":"a","reviewed":false,"required_reviews_satisfied":true,"ci_state":"success"},
	 {"repo":"o/r","number":2,"head_sha":"b","required_reviews_satisfied":false,"ci_state":"success"},
	 {"repo":"o/r","number":3,"head_sha":"c","required_reviews_satisfied":false,"restack_bound":true,"pending_since":"2026-12-16T00:00:00Z"}]`
	tests := []struct {
		name        string
		queue       string
		wantStates  []State
		wantRestack []bool
		wantHead    float64
		wantFree    int
		wantThrot   bool
		wantSource  string
		wantHeadCal int32
	}{
		{
			name: "new shape with slots",
			queue: `{"has_more":false,"capacity":{"headroom_pct":55.5,"headroom_floor_pct":10,"throttled":false,
				"free_reviewer_slots":2,"total_reviewer_slots":5,"in_flight_reviews":3,"perspectives_per_head":5},` + items + `}`,
			wantStates:  []State{Ready, Pending, Pending},
			wantRestack: []bool{false, false, true},
			wantHead:    55.5, wantFree: 2, wantSource: SourceHive,
		},
		{
			name: "null headroom is unknown and not throttled",
			queue: `{"has_more":false,"capacity":{"headroom_pct":null,"headroom_floor_pct":10,"throttled":false,
				"free_reviewer_slots":0,"total_reviewer_slots":5,"in_flight_reviews":5},` + items + `}`,
			wantStates:  []State{Ready, Pending, Pending},
			wantRestack: []bool{false, false, true},
			wantHead:    Unknown, wantFree: 0, wantSource: SourceHive,
		},
		{
			name: "throttled",
			queue: `{"has_more":false,"capacity":{"headroom_pct":4,"headroom_floor_pct":10,"throttled":true,
				"throttle_reason":"provider-headroom","free_reviewer_slots":5,"total_reviewer_slots":5},` + items + `}`,
			wantStates:  []State{Ready, Throttled, Pending},
			wantRestack: []bool{false, false, true},
			wantHead:    4, wantFree: 5, wantThrot: true, wantSource: SourceHive,
		},
		{
			name: "old shape falls back to headroom and reviewed",
			queue: `{"has_more":false,"items":[
				{"repo":"o/r","number":1,"head_sha":"a","reviewed":true,"ci_state":"success"},
				{"repo":"o/r","number":2,"head_sha":"b","reviewed":false,"ci_state":"success"},
				{"repo":"o/r","number":3,"head_sha":"c","pending_since":"2026-12-16T00:00:00Z","superseded":{}}]}`,
			wantStates:  []State{Ready, Throttled, Pending},
			wantRestack: []bool{false, false, true},
			wantHead:    7, wantFree: Unknown, wantThrot: true, wantSource: SourceDerived, wantHeadCal: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var headroomCalls atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/api/providers/headroom", func(w http.ResponseWriter, _ *http.Request) {
				headroomCalls.Add(1)
				_, _ = w.Write([]byte(headroomBody))
			})
			mux.HandleFunc("/api/review/queue", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.queue))
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			rep, err := (&HiveGate{BaseURL: srv.URL, Repo: "o/r"}).Report(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			c := rep.Capacity
			if c.HeadroomPct != tc.wantHead || c.FreeSlots != tc.wantFree || c.Throttled != tc.wantThrot ||
				c.Source != tc.wantSource || c.MinHeadroomPct != DefaultMinHeadroomPct {
				t.Fatalf("capacity %+v", c)
			}
			if got := headroomCalls.Load(); got != tc.wantHeadCal {
				t.Fatalf("headroom calls %d want %d", got, tc.wantHeadCal)
			}
			if len(rep.Entries) != len(tc.wantStates) {
				t.Fatalf("entries %+v", rep.Entries)
			}
			for i, e := range rep.Entries {
				if e.State != tc.wantStates[i] || e.Restack != tc.wantRestack[i] {
					t.Errorf("PR %d state %v restack %v", e.Number, e.State, e.Restack)
				}
			}
		})
	}
}

func TestHiveGateCapacityEndpoint(t *testing.T) {
	tests := []struct {
		name       string
		capStatus  int
		capBody    string
		wantErrC   int
		wantSource string
		wantFree   int
	}{
		{"published", http.StatusOK, `{"headroom_pct":30,"headroom_floor_pct":10,"throttled":false,"free_reviewer_slots":3}`, 0, SourceHive, 3},
		{"older hive 404 falls back", http.StatusNotFound, ``, 0, SourceDerived, Unknown},
		{"401 surfaces", http.StatusUnauthorized, ``, http.StatusUnauthorized, "", Unknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/api/providers/headroom", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(headroomBody))
			})
			mux.HandleFunc("/api/review/capacity", func(w http.ResponseWriter, _ *http.Request) {
				if tc.capStatus != http.StatusOK {
					http.Error(w, "x", tc.capStatus)
					return
				}
				_, _ = w.Write([]byte(tc.capBody))
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			c, err := (&HiveGate{BaseURL: srv.URL}).Capacity(context.Background())
			if tc.wantErrC != 0 {
				var se *StatusError
				if !errors.As(err, &se) || se.Code != tc.wantErrC {
					t.Fatalf("err %v", err)
				}
				return
			}
			if err != nil || c.Source != tc.wantSource || c.FreeSlots != tc.wantFree {
				t.Fatalf("%+v %v", c, err)
			}
		})
	}
}

func TestHiveGateQuery401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	_, err := (&HiveGate{BaseURL: srv.URL}).Report(context.Background())
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusUnauthorized {
		t.Fatalf("want 401 StatusError, got %v", err)
	}
}
