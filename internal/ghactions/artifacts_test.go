package ghactions

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

func TestListArtifactsWindowAndWorkflowNames(t *testing.T) {
	api := &fakeAPI{routes: map[string]string{
		"repos/o/r/actions/artifacts?": `{"total_count":3,"artifacts":[
		 {"id":1,"name":"dist-linux","size_in_bytes":2000000000,"expired":false,"created_at":"2026-12-03T00:00:00Z","expires_at":"2027-02-01T00:00:00Z","workflow_run":{"id":9}},
		 {"id":2,"name":"coverage","size_in_bytes":1000,"expired":true,"created_at":"2026-12-02T00:00:00Z","expires_at":"2026-12-09T00:00:00Z","workflow_run":{"id":5}},
		 {"id":3,"name":"old","size_in_bytes":5,"expired":true,"created_at":"2026-11-01T00:00:00Z","expires_at":"2026-11-08T00:00:00Z","workflow_run":{"id":1}}]}`,
		"repos/o/r/actions/runs/9": `{"id":9,"name":"release"}`,
	}}
	ad := New("o/r", api, NopCache{})
	ad.runNames.Store(int64(5), "tests")
	q := ci.Query{Since: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	list, err := ad.ListArtifacts(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	arts := list.Artifacts
	if list.Truncated {
		t.Fatal("a short page must not mark the list truncated")
	}
	if len(arts) != 2 {
		t.Fatalf("got %d artifacts, want 2 (the November one is outside the window): %+v", len(arts), arts)
	}
	tests := []struct {
		name, workflow string
		days           float64
	}{{"dist-linux", "release", 60}, {"coverage", "tests", 7}}
	for i, want := range tests {
		got := arts[i]
		if got.Name != want.name || got.Workflow != want.workflow || got.RetentionDays() != want.days {
			t.Errorf("artifact %d = %+v (retention %.0f d), want %+v", i, got, got.RetentionDays(), want)
		}
	}
	if got := api.calls.Load(); got != 2 { // one list page, one run lookup; run 5 came from ListRuns memory
		t.Fatalf("made %d API calls, want 2", got)
	}
}

func TestListArtifactsRunLookupBudget(t *testing.T) {
	t.Setenv(ArtifactRunLookupsEnv, "0")
	api := &fakeAPI{routes: map[string]string{
		"repos/o/r/actions/artifacts?": `{"artifacts":[{"id":1,"name":"a","size_in_bytes":1,"created_at":"2026-12-03T00:00:00Z","expires_at":"2026-12-10T00:00:00Z","workflow_run":{"id":9}}]}`,
	}}
	list, err := New("o/r", api, NopCache{}).ListArtifacts(context.Background(), ci.Query{})
	if err != nil {
		t.Fatal(err)
	}
	arts := list.Artifacts
	if len(arts) != 1 || arts[0].Workflow != "" || api.calls.Load() != 1 {
		t.Fatalf("budget 0 must leave the workflow unnamed without a lookup: %+v, calls %d", arts, api.calls.Load())
	}
}

// TestListArtifactsFailedRunLookupIsBestEffort: one unreadable run must not
// discard the measured artifacts; only a cancelled context is an error.
func TestListArtifactsFailedRunLookupIsBestEffort(t *testing.T) {
	routes := map[string]string{
		"repos/o/r/actions/artifacts?": `{"artifacts":[
		 {"id":1,"name":"a","size_in_bytes":1,"created_at":"2026-12-03T00:00:00Z","expires_at":"2026-12-10T00:00:00Z","workflow_run":{"id":9}},
		 {"id":2,"name":"b","size_in_bytes":1,"created_at":"2026-12-03T00:00:00Z","expires_at":"2026-12-10T00:00:00Z","workflow_run":{"id":9}},
		 {"id":3,"name":"c","size_in_bytes":1,"created_at":"2026-12-03T00:00:00Z","expires_at":"2026-12-10T00:00:00Z","workflow_run":{"id":5}}]}`,
		"repos/o/r/actions/runs/5": `{"id":5,"name":"tests"}`,
	}
	api := &fakeAPI{routes: routes} // run 9 has no route: the fake returns an error
	ad := New("o/r", api, NopCache{})
	list, err := ad.ListArtifacts(context.Background(), ci.Query{})
	if err != nil {
		t.Fatalf("a failed run lookup must not fail the listing: %v", err)
	}
	arts := list.Artifacts
	if len(arts) != 3 || arts[0].Workflow != "" || arts[1].Workflow != "" || arts[2].Workflow != "tests" {
		t.Fatalf("got %+v, want the unreadable run unnamed and the readable one named", arts)
	}
	if got := api.calls.Load(); got != 3 { // one list page, one failed lookup remembered, one good lookup
		t.Fatalf("made %d API calls, want 3 (the miss must not be retried)", got)
	}

	if _, ok := ad.runNames.Load(int64(9)); ok {
		t.Fatal("a failed lookup must not be remembered on the adapter")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New("o/r", &fakeAPI{routes: routes}, NopCache{}).ListArtifacts(ctx, ci.Query{}); err == nil {
		t.Fatal("a cancelled context must be returned, not swallowed")
	}
}

// listOnePage lists one page of artifacts since 2026-12-01 from api.
func listOnePage(api *fakeAPI) (ci.ArtifactList, error) {
	return New("o/r", api, NopCache{}).ListArtifacts(context.Background(), ci.Query{MaxPages: 1, Since: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
}

// TestListArtifactsTruncated marks the list when the page cap is reached with
// full in-window pages, and not when a page ends inside the cap.
func TestListArtifactsTruncated(t *testing.T) {
	t.Setenv(ArtifactRunLookupsEnv, "0")
	page := func(n int) string {
		var b strings.Builder
		b.WriteString(`{"artifacts":[`)
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"id":%d,"name":"a","size_in_bytes":1,"created_at":"2026-12-03T00:00:00Z","expires_at":"2026-12-10T00:00:00Z","workflow_run":{"id":0}}`, i+1)
		}
		b.WriteString(`]}`)
		return b.String()
	}
	for _, tc := range []struct {
		name string
		n    int
		want bool
	}{{"full page at the cap", perPage, true}, {"short page", perPage - 1, false}} {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeAPI{routes: map[string]string{"repos/o/r/actions/artifacts?": page(tc.n)}}
			list, err := listOnePage(api)
			if err != nil {
				t.Fatal(err)
			}
			if list.Truncated != tc.want || len(list.Artifacts) != tc.n {
				t.Fatalf("truncated=%v with %d artifacts, want %v with %d", list.Truncated, len(list.Artifacts), tc.want, tc.n)
			}
		})
	}
}

// TestListArtifactsLastPageReachesWindowStart: a full last page that already
// holds an artifact older than the window covers the window.
func TestListArtifactsLastPageReachesWindowStart(t *testing.T) {
	t.Setenv(ArtifactRunLookupsEnv, "0")
	row := `{"id":1,"name":"a","size_in_bytes":1,"created_at":"%s","expires_at":"2026-12-10T00:00:00Z","workflow_run":{"id":0}}`
	rows := make([]string, perPage)
	for i := range rows {
		rows[i] = fmt.Sprintf(row, "2026-12-03T00:00:00Z")
	}
	rows[perPage-1] = fmt.Sprintf(row, "2026-11-30T00:00:00Z")
	api := &fakeAPI{routes: map[string]string{"repos/o/r/actions/artifacts?": `{"artifacts":[` + strings.Join(rows, ",") + `]}`}}
	list, err := listOnePage(api)
	if err != nil {
		t.Fatal(err)
	}
	if list.Truncated || len(list.Artifacts) != perPage-1 {
		t.Fatalf("truncated=%v with %d artifacts, want false with %d", list.Truncated, len(list.Artifacts), perPage-1)
	}
}
