package ghforge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forgetest"
	"github.com/hivecommons/buzzsaw/internal/mergeq/github"
	"github.com/hivecommons/buzzsaw/internal/testutil"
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

// TestChecksReadsEveryPage drives Checks against a server that pages its
// listings the way GitHub does. Page one is full of green entries; the
// deciding entries sit on page two, so a caller that reads only the first
// page would see a fully green commit.
func TestChecksReadsEveryPage(t *testing.T) {
	runs := append(forgetest.GreenCheckRuns("green", 100),
		map[string]any{"name": "late-fail", "status": "completed", "conclusion": "failure",
			"details_url": "https://github.com/o/r/actions/runs/77/job/5", "output": map[string]string{"title": "late", "summary": "failed"}})
	statuses := append(forgetest.GreenStatuses("ctx", 100),
		map[string]string{"context": "late-status", "state": "failure", "description": "boom"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		enc := json.NewEncoder(w)
		switch {
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			lo, hi := forgetest.SlicePage(r, "per_page", 30, len(runs))
			_ = enc.Encode(map[string]any{"total_count": len(runs), "check_runs": runs[lo:hi]})
		case strings.HasSuffix(r.URL.Path, "/status"):
			lo, hi := forgetest.SlicePage(r, "per_page", 30, len(statuses))
			_ = enc.Encode(map[string]any{"state": "failure", "total_count": len(statuses), "statuses": statuses[lo:hi]})
		default:
			_ = enc.Encode(map[string]any{})
		}
	}))
	defer srv.Close()
	f := New(github.New(github.Config{BaseURL: srv.URL, Repo: "o/r", DryRun: true}))
	cs, err := f.Checks(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]unstick.Check{}
	for _, c := range cs {
		by[c.Name] = c
	}
	if len(cs) != 202 {
		t.Fatalf("got %d checks, want 202 (101 runs and 101 statuses)", len(cs))
	}
	if c := by["late-fail"]; c.Conclusion != unstick.CheckFailure || c.RunID != 77 || c.Output != "late failed" {
		t.Errorf("late-fail = %+v", c)
	}
	if c := by["late-status"]; c.Conclusion != unstick.CheckFailure || c.Output != "boom" {
		t.Errorf("late-status = %+v", c)
	}
	if c := by["green-000"]; c.Conclusion != unstick.CheckSuccess {
		t.Errorf("green-000 = %+v", c)
	}
}

// TestChecksRefusesAnEndlessListing checks that a listing too long to read
// within the page cap is an error, not a truncated list the rules would
// classify on.
func TestChecksRefusesAnEndlessListing(t *testing.T) {
	endless := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		enc := json.NewEncoder(w)
		if strings.HasSuffix(r.URL.Path, "/check-runs") {
			_ = enc.Encode(map[string]any{"total_count": 10000, "check_runs": forgetest.GreenCheckRuns("run", 100)})
			return
		}
		endless = true
		_ = enc.Encode(map[string]any{"statuses": []any{}})
	}))
	defer srv.Close()
	f := New(github.New(github.Config{BaseURL: srv.URL, Repo: "o/r", DryRun: true}))
	_, err := f.Checks(context.Background(), "abc")
	wantPageCapError(t, err, "filled all")
	if endless {
		t.Fatal("the status listing must not be read after the check-run listing refused")
	}
}

// TestChecksRefusesAnEndlessStatusListing is the commit-status half of the
// page cap: a complete check-run listing must not be returned without the
// statuses that did not fit.
func TestChecksRefusesAnEndlessStatusListing(t *testing.T) {
	const giveUp = 1000 // well past the cap, so a missing cap ends the test instead of hanging it
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		if strings.HasSuffix(r.URL.Path, "/check-runs") {
			_ = enc.Encode(map[string]any{"check_runs": []any{}})
			return
		}
		requests++
		statuses := forgetest.GreenStatuses("ctx", perPage)
		if requests > giveUp {
			statuses = nil
		}
		_ = enc.Encode(map[string]any{"statuses": statuses})
	}))
	defer srv.Close()
	f := New(github.New(github.Config{BaseURL: srv.URL, Repo: "o/r", DryRun: true}))
	_, err := f.Checks(context.Background(), "abc")
	wantPageCapError(t, err, "status listing of abc filled all")
}

// wantPageCapError fails the test unless err is the page-cap refusal and its
// message contains want.
func wantPageCapError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want the page-cap error %q, got %v", want, err)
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

// Open pins the gh auth token fallback to the host of apiURL, so a GitHub
// Enterprise base URL gets that host's credential: the token the adapter
// sends is the one gh resolved for the API server it talks to, never one a
// GH_HOST in the shell re-selected for another instance.
func TestOpenPinsTokenToAPIURLHost(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Header().Set("X-RateLimit-Remaining", "4000")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	// The fake gh answers with a credential named for the host it was pinned
	// to, preferring GH_HOST when it leaks through.
	testutil.WriteFakeGH(t, "#!/bin/sh\nhost=\nprev=\nfor a in \"$@\"; do\n"+
		"  [ \"$prev\" = --hostname ] && host=$a\n  prev=$a\ndone\n"+
		"  [ -n \"${GH_HOST:-}\" ] && host=$GH_HOST\n  printf 'cred-for-%s' \"${host:-github.com}\"\n")
	t.Setenv("GH_HOST", "ghe.example.com")
	t.Setenv("GH_TOKEN", "")
	f, err := Open("o/r", srv.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Checks(context.Background(), "abc"); err != nil {
		t.Fatal(err)
	}
	want := "Bearer cred-for-127.0.0.1"
	if auth != want {
		t.Fatalf("Authorization = %q, want %q (the credential for the API URL's host)", auth, want)
	}
}
