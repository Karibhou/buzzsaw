package ghactions

import (
	"context"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

func TestPendingRunsReadsQueuedJobsWithLabels(t *testing.T) {
	api := &fakeAPI{routes: map[string]string{
		"repos/o/r/actions/runs?status=queued":      `{"total_count":1,"workflow_runs":[{"id":1,"name":"ci","head_sha":"abc","created_at":"2026-12-17T12:00:00Z","pull_requests":[{"number":7,"base":{"ref":"main"}}]}]}`,
		"repos/o/r/actions/runs?status=in_progress": `{"total_count":0,"workflow_runs":[]}`,
		"repos/o/r/actions/runs/1/jobs":             `{"jobs":[{"name":"build","status":"queued","created_at":"2026-12-17T12:00:05Z","started_at":null,"labels":["self-hosted","oke"]}]}`,
	}}
	runs, info, err := New("o/r", api, nil).PendingRuns(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if info.QueuedRuns != 1 || info.Truncated || len(runs) != 1 {
		t.Fatalf("info %+v runs %d", info, len(runs))
	}
	j := runs[0].Jobs[0]
	if j.Status != ci.StatusQueued || !j.StartedAt.IsZero() || len(j.Labels) != 2 || runs[0].PRs[0].Number != 7 {
		t.Fatalf("job %+v run %+v", j, runs[0])
	}
}

func TestPendingRunsBudgetTruncates(t *testing.T) {
	api := &fakeAPI{routes: map[string]string{
		"repos/o/r/actions/runs?status=queued":      `{"total_count":2,"workflow_runs":[{"id":1,"created_at":"2026-12-17T12:00:00Z"},{"id":2,"created_at":"2026-12-17T12:01:00Z"}]}`,
		"repos/o/r/actions/runs?status=in_progress": `{"total_count":0,"workflow_runs":[]}`,
		"repos/o/r/actions/runs/1/jobs":             `{"jobs":[]}`,
	}}
	runs, info, err := New("o/r", api, nil).PendingRuns(context.Background(), 1)
	if err != nil || len(runs) != 1 || runs[0].ID != 1 || !info.Truncated {
		t.Fatalf("oldest run first and truncated expected: %v %+v %+v", err, runs, info)
	}
}
