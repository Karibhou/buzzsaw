package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/loop"
	"github.com/hivecommons/buzzsaw/internal/testutil"
)

type fakeAPI struct {
	paths []string
	body  string
}

func (f *fakeAPI) Get(_ context.Context, path string, v any) error {
	f.paths = append(f.paths, path)
	if f.body != "" {
		return json.Unmarshal([]byte(f.body), v)
	}
	return json.Unmarshal([]byte(`[
	 {"html_url":"https://github.com/a/b/issues/1","body":"x <!-- buzzsaw:id=bz-aaaaaaaaaaaa -->"},
	 {"html_url":"https://github.com/a/b/pull/2","pull_request":{},"body":"<!-- buzzsaw:id=bz-bbbbbbbbbbbb -->"},
	 {"html_url":"https://github.com/a/b/issues/3","body":"no marker"},
	 {"html_url":"https://github.com/a/b/issues/4","body":"<!-- buzzsaw:id=bz-aaaaaaaaaaaa -->"}]`), v)
}

func TestIssueLinks(t *testing.T) {
	api := &fakeAPI{}
	links, err := IssueLinks(context.Background(), api, "a/b")
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 || links["bz-aaaaaaaaaaaa"] != "https://github.com/a/b/issues/1" {
		t.Errorf("%v", links)
	}
	if len(api.paths) != 1 || !strings.Contains(api.paths[0], "labels=buzzsaw") {
		t.Errorf("%v", api.paths)
	}
}

func TestQueueMerged(t *testing.T) {
	api := &fakeAPI{body: `{"items":[{"number":7},{"number":9}]}`}
	got, err := QueueMerged(context.Background(), api, "a/b", "v6", time.Date(2026, 12, 16, 1, 2, 3, 0, time.UTC))
	if err != nil || !got[7] || !got[9] || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if len(api.paths) != 1 || !strings.Contains(api.paths[0], "search/issues") || !strings.Contains(api.paths[0], "base%3Av6") || !strings.Contains(api.paths[0], "2026-12-16T01%3A02%3A03Z") {
		t.Errorf("%v", api.paths)
	}
}

func TestRescuedFromLedger(t *testing.T) {
	dir := t.TempDir()
	s := Source{Repo: "a/b", CacheDir: dir}
	prs := []ci.MergedPR{{Number: 1}, {Number: 2}}
	if n, why := rescued(s, prs); n != nil || why == "" {
		t.Fatalf("missing state must be unknown: %v %q", n, why)
	}
	st := loop.NewState()
	st.Ledger = []loop.LedgerEntry{{PR: 1, Action: "rerun-failed"}, {PR: 1, Action: "update-branch"}, {PR: 9, Action: "rerun-failed"}}
	if err := st.Save(loop.DefaultStatePath(dir, "a/b")); err != nil {
		t.Fatal(err)
	}
	if n, _ := rescued(s, prs); n == nil || *n != 1 {
		t.Errorf("want 1 merged rescued PR (deduped, unmerged ignored), got %v", n)
	}
}

// TestMeasureChangeCISplitThreading covers the min-samples knob on Source:
// the same window reports the per change split only once the knob drops to
// the changes the fixture merged, both for measure and for the panel.
func TestMeasureChangeCISplitThreading(t *testing.T) {
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	def, err := Measure(context.Background(), Source{Repo: "acme/widgets", Adapter: testutil.Fixture(), NoCache: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if def.ChangeCI != nil {
		t.Errorf("default minimum: change_ci = %+v, want null below five changes", def.ChangeCI)
	}
	rep, err := Measure(context.Background(), Source{Repo: "acme/widgets", Adapter: testutil.Fixture(), NoCache: true, MinSamples: 2}, now)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ChangeCI == nil || rep.ChangeCI.N != 3 {
		t.Fatalf("min_samples 2: change_ci = %+v, want a split over three merged PRs", rep.ChangeCI)
	}
	pn, err := Panel(context.Background(), Source{Repo: "acme/widgets", Adapter: testutil.Fixture(), NoCache: true, MinSamples: 2}, now, diagnose.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if pn.ChangeCI == nil {
		t.Fatal("panel change_ci is null, want the same split as measure")
	}
	if pn.ChangeCI.N != rep.ChangeCI.N || pn.ChangeCIDefinedAs == "" {
		t.Errorf("panel change_ci = %+v (defined_as %q), want the measure split (n=%d)", pn.ChangeCI, pn.ChangeCIDefinedAs, rep.ChangeCI.N)
	}
}
