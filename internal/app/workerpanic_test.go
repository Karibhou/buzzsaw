package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/panics"
	"github.com/hivecommons/buzzsaw/internal/testutil"
)

// panicReviewSource panics reading the review events of one PR, the way a
// decoding bug in worker code on an externally sourced payload would.
type panicReviewSource struct {
	bad int
}

func (a panicReviewSource) Name() string                                         { return "fake" }
func (a panicReviewSource) Repo() string                                         { return "o/r" }
func (a panicReviewSource) ListRuns(context.Context, ci.Query) ([]ci.Run, error) { return nil, nil }
func (a panicReviewSource) PullRequest(_ context.Context, n int) (ci.PullRequest, error) {
	return ci.PullRequest{Number: n}, nil
}

func (a panicReviewSource) PullRequestFiles(_ context.Context, _ int) ([]string, error) {
	return nil, nil
}

func (a panicReviewSource) CheckRuns(_ context.Context, _ string) ([]ci.CheckRun, error) {
	return nil, nil
}

func (a panicReviewSource) ReviewEvents(_ context.Context, n int) ([]ci.ReviewEvent, error) {
	if n == a.bad {
		panic("boom")
	}
	return nil, nil
}

var _ ci.Adapter = panicReviewSource{}
var _ ci.ReviewSource = panicReviewSource{}

// TestReviewClocksWorkerPanicSkipsPR covers the ReviewClocks worker pool: a
// panic on one per-PR goroutine used to kill the whole serve process,
// bypassing every counter and log. This pool has no error path (review time
// is best effort, like a failed evidence fetch), so the panicking PR is
// skipped from the sample while the others still report, the panic is
// counted process-wide by the panics package and logged at error level; the
// test completing is the process surviving.
func TestReviewClocksWorkerPanicSkipsPR(t *testing.T) {
	panics.Reset()
	log, restore := testutil.CaptureLog()
	defer restore()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	runs := []ci.Run{
		{ID: 1, HeadSHA: "aaaaaaaa", CreatedAt: now, PRs: []ci.PRRef{{Number: 1}}},
		{ID: 2, HeadSHA: "bbbbbbbb", CreatedAt: now, PRs: []ci.PRRef{{Number: 2}}},
	}
	prs := []ci.MergedPR{{Number: 1, MergedAt: now}, {Number: 2, MergedAt: now}}
	clocks, sampled, total, ok := ReviewClocks(context.Background(), panicReviewSource{bad: 1}, diskcache.NopCache{}, runs, prs, now, nil, nil)
	if sampled != 1 || total != 2 || !ok {
		t.Fatalf("sampled %d of %d ok %v, want the healthy PR sampled and ok", sampled, total, ok)
	}
	if len(clocks) != 1 {
		t.Fatalf("clocks %d, want 1 from the healthy PR", len(clocks))
	}
	if panics.Recovered() != 1 {
		t.Fatalf("panics.Recovered() = %d, want 1", panics.Recovered())
	}
	if !strings.Contains(log.String(), `level=ERROR msg="worker panicked" site="review evidence for PR 1"`) {
		t.Errorf("log missing the worker panic line:\n%s", log.String())
	}
}
