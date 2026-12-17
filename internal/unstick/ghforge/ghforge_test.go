package ghforge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/mergeq/github"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

func TestChecksAndReadOnly(t *testing.T) {
	var writes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes++
		}
		w.Header().Set("X-RateLimit-Remaining", "4000")
		switch {
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			w.Write([]byte(`{"check_runs":[
{"name":"build","status":"completed","conclusion":"failure","details_url":"https://github.com/o/r/actions/runs/99/job/5","output":{"title":"x","summary":"toomanyrequests"}},
{"name":"lint","status":"in_progress","conclusion":null,"details_url":""},
{"name":"docs","status":"completed","conclusion":"skipped","details_url":""}]}`))
		case strings.HasSuffix(r.URL.Path, "/status"):
			w.Write([]byte(`{"statuses":[{"context":"tide","state":"pending","description":""}]}`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	f := New(github.New(github.Config{BaseURL: srv.URL, Repo: "o/r", DryRun: true}))
	cs, err := f.Checks(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	want := []unstick.Check{{Name: "build", Conclusion: unstick.CheckFailure, RunID: 99, Output: "x toomanyrequests"},
		{Name: "lint", Conclusion: unstick.CheckPending}, {Name: "docs", Conclusion: unstick.CheckSuccess},
		{Name: "tide", Conclusion: unstick.CheckPending}}
	if len(cs) != len(want) {
		t.Fatalf("got %+v", cs)
	}
	for i := range want {
		if cs[i] != want[i] {
			t.Errorf("check %d = %+v, want %+v", i, cs[i], want[i])
		}
	}
	if n, ok := f.RateRemaining(); !ok || n != 4000 {
		t.Errorf("rate remaining = %d %v", n, ok)
	}
	for name, err := range map[string]error{
		"merge":  f.Merge(context.Background(), 1, "abc", "squash"),
		"update": f.UpdateBranch(context.Background(), 1, "abc"),
		"rerun":  f.RerunFailed(context.Background(), 1),
	} {
		if err == nil {
			t.Errorf("%s: read-only adapter accepted a write", name)
		}
	}
	if writes != 0 {
		t.Errorf("%d writes reached the server", writes)
	}
}

func TestLabels(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.EscapedPath())
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNotFound)
		}
		w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	f := New(github.New(github.Config{BaseURL: srv.URL, Repo: "o/r"}))
	ctx := context.Background()
	if err := f.AddLabel(ctx, 4, "queue"); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveLabel(ctx, 4, "queue/failed"); err != nil {
		t.Errorf("a label that is already gone must not be an error: %v", err)
	}
	if want := "POST /repos/o/r/issues/4/labels,DELETE /repos/o/r/issues/4/labels/queue%2Ffailed"; strings.Join(got, ",") != want {
		t.Errorf("calls = %v", got)
	}
	ro := New(github.New(github.Config{BaseURL: srv.URL, Repo: "o/r", DryRun: true}))
	if ro.AddLabel(ctx, 4, "queue") == nil || ro.RemoveLabel(ctx, 4, "queue") == nil {
		t.Error("read-only adapter accepted a label write")
	}
}
