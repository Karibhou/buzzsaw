package review

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestPrioritize(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	c := []Candidate{
		{Number: 1, Queued: true, Size: 40, WaitingSince: t0},
		{Number: 2, Queued: true, CIGreen: true, Size: 30, WaitingSince: t0},
		{Number: 3, Queued: true, CIGreen: true, Size: 3, WaitingSince: t0},
		{Number: 4, CIGreen: true, Size: 1},
		{Number: 5, Queued: true, CIGreen: true, Size: 1, Restack: true},
		{Number: 6, Queued: true, CIGreen: true, Size: 3, WaitingSince: t0.Add(-time.Hour)},
	}
	if got, want := Prioritize(c, 0), []int{6, 3, 2, 1, 4, 5}; !reflect.DeepEqual(got, want) {
		t.Fatalf("order %v want %v", got, want)
	}
	if got, want := Prioritize(c, 3), []int{6, 3, 2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("top 3 %v want %v", got, want)
	}
	if got := Prioritize(c[4:5], 2); len(got) != 0 {
		t.Fatalf("restack heads get no scarce slot, got %v", got)
	}
}

func TestStatusIgnoresOtherHeads(t *testing.T) {
	r := Report{Capacity: Capacity{Throttled: true}, Entries: []Entry{{Number: 1, HeadSHA: "old", State: Ready}}}
	if e := r.Status(1, "new"); e.State != Throttled {
		t.Fatalf("got %v", e.State)
	}
	if e := r.Status(1, "old"); e.State != Ready {
		t.Fatalf("got %v", e.State)
	}
}

func TestHiveGate(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/providers/headroom", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"readings":true,"providers":[{"available":true,"pct_remaining":7},{"available":true,"pct_remaining":60}]}`))
	})
	mux.HandleFunc("/api/review/queue", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"has_more":false,"items":[
		 {"repo":"o/r","number":1,"head_sha":"a","reviewed":true,"ci_state":"success"},
		 {"repo":"o/r","number":2,"head_sha":"b","reviewed":false,"ci_state":"success"},
		 {"repo":"o/r","number":3,"head_sha":"c","reviewed":false,"pending_since":"2026-12-16T00:00:00Z","superseded":{}},
		 {"repo":"x/y","number":9,"head_sha":"z","reviewed":true}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	rep, err := (&HiveGate{BaseURL: srv.URL, Repo: "o/r", Token: "tok"}).Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Capacity.Throttled || rep.Capacity.HeadroomPct != 7 || len(rep.Entries) != 3 {
		t.Fatalf("%+v", rep)
	}
	want := []State{Ready, Throttled, Pending}
	for i, e := range rep.Entries {
		if e.State != want[i] {
			t.Errorf("PR %d state %v want %v", e.Number, e.State, want[i])
		}
	}
	if !rep.Entries[0].CIGreen || !rep.Entries[2].Restack {
		t.Fatalf("ci or restack lost: %+v", rep.Entries)
	}
	if _, err := (&HiveGate{BaseURL: srv.URL, Repo: "o/r"}).Report(context.Background()); err == nil {
		t.Fatal("missing token should surface an error")
	}
}
