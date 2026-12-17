package ghactions

import (
	"context"
	"testing"
)

func TestReviewSourceReadsCheckRunsAndEvents(t *testing.T) {
	api := &fakeAPI{routes: map[string]string{
		"repos/o/r/commits/abc1234/check-runs": `{"check_runs":[
		 {"name":"build","conclusion":"success","completed_at":"2026-12-17T12:10:00Z"},
		 {"name":"e2e","conclusion":null,"completed_at":null}]}`,
		"repos/o/r/pulls/7/reviews": `[
		 {"user":{"login":"hivecommons-hive[bot]"},"commit_id":"abc1234","submitted_at":"2026-12-17T12:30:00Z"},
		 {"user":{"login":"someone"},"commit_id":"abc1234","submitted_at":"2026-12-17T12:31:00Z"}]`,
		"repos/o/r/issues/7/comments": `[
		 {"user":{"login":"hivecommons-hive[bot]"},"body":"<!-- hive-review: correctness --> head abcdef0123456789 approved","created_at":"2026-12-17T12:20:00Z"},
		 {"user":{"login":"hivecommons-hive[bot]"},"body":"<!-- hive:status --> no marker abcdef0123456789","created_at":"2026-12-17T12:21:00Z"},
		 {"user":{"login":"x"},"body":"<!-- hive-review: style --> abcdef0123456789","created_at":"2026-12-17T12:22:00Z"}]`,
	}}
	ad := New("o/r", api, NopCache{})
	cr, err := ad.CheckRuns(context.Background(), "abc1234")
	if err != nil || len(cr) != 2 || cr[0].CompletedAt.IsZero() || !cr[1].CompletedAt.IsZero() {
		t.Fatalf("check runs %+v %v", cr, err)
	}
	ev, err := ad.ReviewEvents(context.Background(), 7)
	if err != nil || len(ev) != 2 {
		t.Fatalf("events %+v %v", ev, err)
	}
	if ev[0].HeadSHA != "abc1234" || ev[1].HeadSHA != "abcdef0123456789" {
		t.Fatalf("heads %+v", ev)
	}
}
