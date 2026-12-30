package gitlab_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgetest"
	"github.com/hivecommons/buzzsaw/internal/mergeq/gitlab"
)

// serve starts h and returns its API root.
func serve(t *testing.T, h http.Handler) string {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL + "/api/v4"
}

// newLogged serves scripted answers and collects the lines the adapter logs,
// so the diagnostics hooks are pinned the same way the rebase handling is.
func newLogged(t *testing.T, s *scripted) (*scripted, *gitlab.Forge, *[]string) {
	var lines []string
	gl := gitlab.New(gitlab.Config{BaseURL: serve(t, s), Repo: "g/p", RetryPause: time.Millisecond,
		Log: func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }})
	return s, gl, &lines
}

// A merge GitLab refuses while mergeability is still settling is retried
// silently in the adapter; the retry rounds must be counted for the queue
// exposition and logged, so a slow GitLab is tellable from a broken queue.
func TestRefusedMergeRetriesAreCountedAndLogged(t *testing.T) {
	for _, code := range []int{http.StatusMethodNotAllowed, http.StatusNotAcceptable, http.StatusUnprocessableEntity} {
		t.Run(fmt.Sprint(code), func(t *testing.T) { checkRefusedMergeRetries(t, code) })
	}
}

func checkRefusedMergeRetries(t *testing.T, code int) {
	s, gl, lines := newLogged(t, &scripted{status: "mergeable", refuseMerges: 2, refuseCode: code})
	mustStageMember(t, gl)
	if s.mergedSHA != memberSHA {
		t.Fatalf("merge must land %q after the refusals, got %q", memberSHA, s.mergedSHA)
	}
	if st := gl.RetryStats(); st.NotFoundRetries != 2 || st.NotFoundExhausted != 0 {
		t.Fatalf("retry stats = %+v, want 2 refused-merge retries and no spent poll budget", st)
	}
	if len(*lines) != 2 {
		t.Fatalf("one line per refused-merge retry round wanted, got:\n%s", strings.Join(*lines, "\n"))
	}
	for _, l := range *lines {
		if !strings.Contains(l, "refused") {
			t.Fatalf("refusal round must be named, got %q", l)
		}
	}
}

// alwaysRefuse is more refusals than the adapter's bound on retrying one.
const alwaysRefuse = 1000

// Every outcome of merging one member: only a conflict that GitLab confirms on
// a forced recheck, and that the commits allow, names the PR. A state GitLab
// has not settled is waited out, or reported as unsettled once the bound is
// spent. The temporary and scratch branches are deleted whenever staging fails.
func TestMemberMergeOutcomes(t *testing.T) {
	const wait = 50 * time.Millisecond
	const (
		merged = iota
		conflict
		unsettled
	)
	refused := func(code, times int) *scripted {
		return &scripted{status: "mergeable", refuseCode: code, refuseMerges: times}
	}
	for _, tc := range []struct {
		name string
		s    *scripted
		wait time.Duration
		want int
		log  string
	}{
		{name: "real conflict", s: &scripted{status: "conflict", diverged: true}, want: conflict,
			log: `path=prepareMerge/status HTTP 200 detailed_merge_status="conflict" merge_error=""`},
		{name: "failed rebase", s: &scripted{status: "need_rebase", mergeErr: "Rebase failed:\nconflict"}, want: conflict,
			log: `path=prepareMerge/rebase_error HTTP 200 detailed_merge_status="mergeable" merge_error="Rebase failed:\nconflict"`},
		{name: "conflict cleared by a recheck", s: &scripted{status: "conflict", clearAfter: 1}, want: merged,
			log: `path=prepareMerge/status HTTP 200 detailed_merge_status="conflict"`},
		{name: "conflict cleared by a recheck of a diverged member", s: &scripted{status: "conflict", diverged: true, clearAfter: 3}, want: merged,
			log: `path=prepareMerge/status HTTP 200 detailed_merge_status="conflict"`},
		{name: "conflict on a fast-forward cleared late", s: &scripted{status: "conflict", clearAfter: 8}, want: merged,
			log: `path=prepareMerge/status HTTP 200 detailed_merge_status="conflict"`},
		{name: "conflict on a fast-forward never clears", s: &scripted{status: "conflict"}, want: unsettled,
			log: `path=prepareMerge/status HTTP 200 detailed_merge_status="conflict"`},
		{name: "checking never settles, attempts", s: &scripted{status: "checking"}, want: unsettled,
			log: `mergeability still "checking" after 61 polls`},
		{name: "checking never settles, time", s: &scripted{status: "unchecked"}, wait: wait, want: unsettled,
			log: `mergeability still "unchecked"`},
		{name: "refused 405 resolves", s: refused(http.StatusMethodNotAllowed, 4), want: merged,
			log: `path=mergeScratch/merge_put HTTP 405 detailed_merge_status="mergeable" merge_error=""`},
		{name: "refused 406 resolves", s: refused(http.StatusNotAcceptable, 4), want: merged,
			log: `path=mergeScratch/merge_put HTTP 406 detailed_merge_status="mergeable" merge_error=""`},
		{name: "refused 422 resolves", s: refused(http.StatusUnprocessableEntity, 4), want: merged,
			log: `path=mergeScratch/merge_put HTTP 422 detailed_merge_status="mergeable" merge_error=""`},
		{name: "refused 422 never resolves", s: refused(http.StatusUnprocessableEntity, alwaysRefuse), want: unsettled,
			log: `path=mergeScratch/merge_put HTTP 422 detailed_merge_status="mergeable" merge_error=""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, gl, lines := newLogged(t, tc.s)
			if tc.wait != 0 {
				gl = gitlab.New(gitlab.Config{BaseURL: serve(t, s), Repo: "g/p", RetryPause: time.Millisecond, MergeabilityWait: tc.wait,
					Log: func(format string, args ...any) { *lines = append(*lines, fmt.Sprintf(format, args...)) }})
			}
			_, err := gl.CreateTempRef(context.Background(), batchRef, baseTip, []forge.PR{{Number: 2, HeadSHA: memberSHA}})
			var ce *forge.ConflictError
			isConflict := errors.As(err, &ce) && ce.PR == 2
			isUnsettled := err != nil && strings.Contains(err.Error(), "GitLab did not finish checking mergeability")
			if (err == nil) != (tc.want == merged) || isConflict != (tc.want == conflict) || isUnsettled != (tc.want == unsettled) {
				t.Fatalf("err = %v, want outcome %d", err, tc.want)
			}
			if (s.mergedSHA != "") != (tc.want == merged) {
				t.Fatalf("merged %q, want outcome %d", s.mergedSHA, tc.want)
			}
			if !strings.Contains(strings.Join(*lines, "\n"), tc.log) {
				t.Fatalf("log must name %q, got %q", tc.log, *lines)
			}
			checkCleanup(t, s, tc.want != merged)
		})
	}
}

// checkCleanup requires that the scratch branch is always deleted, and the
// temporary branch whenever staging failed.
func checkCleanup(t *testing.T, s *scripted, failed bool) {
	t.Helper()
	calls := strings.Join(s.calls, "\n")
	if !strings.Contains(calls, "DELETE /api/v4/projects/g/p/repository/branches/buzzsaw/scratch/"+memberSHA) {
		t.Fatalf("scratch branch must be deleted, got:\n%s", calls)
	}
	if strings.Contains(calls, "DELETE /api/v4/projects/g/p/repository/branches/"+batchRef) != failed {
		t.Fatalf("temporary branch deleted must be %v, got:\n%s", failed, calls)
	}
}

// A landing whose merge GitLab never stops refusing is an error that keeps the
// batch, and ErrBaseMoved only when the base did move meanwhile.
func TestUnsettledLandingIsNotBaseMovedUnlessItMoved(t *testing.T) {
	for _, moved := range []bool{false, true} {
		s := &scripted{status: "mergeable", refuseCode: http.StatusUnprocessableEntity, refuseMerges: alwaysRefuse}
		if moved {
			s.tipAfterCheck = "dddd"
		}
		_, gl, _ := newLogged(t, s)
		if err := gl.FastForward(context.Background(), "main", memberSHA); err == nil || errors.Is(err, forge.ErrBaseMoved) != moved {
			t.Fatalf("got %v, want base moved %v", err, moved)
		}
	}
}

func checkConflictLog(t *testing.T, lines []string, want string) {
	t.Helper()
	if len(lines) != 1 || !strings.Contains(lines[0], want) {
		t.Fatalf("want one conflict line with %q, got %q", want, lines)
	}
}

// A mergeability check that never settles spends its poll budget; it must be
// counted and logged so the wait is visible next to the error.
func TestMergeabilityPollBudgetIsCountedAndLogged(t *testing.T) {
	_, gl, lines := newLogged(t, &scripted{status: "checking"})
	_, err := gl.CreateTempRef(context.Background(), batchRef, baseTip, []forge.PR{{Number: 2, HeadSHA: memberSHA}})
	if err == nil {
		t.Fatal("a spent poll budget must fail the staging")
	}
	if st := gl.RetryStats(); st.NotFoundExhausted != 1 || st.NotFoundRetries != 0 {
		t.Fatalf("retry stats = %+v, want one spent poll budget and no merge retries", st)
	}
	if len(*lines) != 1 || !strings.Contains((*lines)[0], "mergeability") {
		t.Fatalf("the spent poll budget must be logged once, got:\n%s", strings.Join(*lines, "\n"))
	}
}

// A temp ref delete that fails while rolling back a failed batch build must
// be counted and logged, not dropped: the ref stays on the host, and silence
// would hide the leak (#480).
func TestFailedRollbackDeleteIsCountedAndLogged(t *testing.T) {
	cases := []struct {
		name         string
		s            *scripted
		wantConflict bool
	}{
		{name: "conflict rollback", s: &scripted{status: "conflict", diverged: true}, wantConflict: true},
		{name: "unsettled rollback", s: &scripted{status: "mergeable", refuseCode: http.StatusUnprocessableEntity, refuseMerges: alwaysRefuse}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, gl, lines := newLogged(t, tc.s)
			s.failDeletes = true
			_, err := gl.CreateTempRef(context.Background(), batchRef, baseTip, []forge.PR{{Number: 2, HeadSHA: memberSHA}})
			var ce *forge.ConflictError
			if errors.As(err, &ce) != tc.wantConflict {
				t.Fatalf("err = %v, want conflict %v", err, tc.wantConflict)
			}
			if st := gl.RetryStats(); st.CleanupErrors != 1 {
				t.Fatalf("cleanup errors = %d, want 1", st.CleanupErrors)
			}
			want := "deleting temp ref " + batchRef
			if !strings.Contains(strings.Join(*lines, "\n"), want) {
				t.Fatalf("the failed rollback delete must be logged naming the ref, got:\n%s", strings.Join(*lines, "\n"))
			}
		})
	}
}

// newThrottled serves one 429 carrying the given Retry-After, then answers
// the branch read every adapter path starts from.
func newThrottled(t *testing.T, retryAfter string, lines *[]string) *gitlab.Forge {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		forgetest.WriteJSON(w, 200, map[string]any{"commit": map[string]string{"id": "abc"}})
	}))
	t.Cleanup(srv.Close)
	return gitlab.New(gitlab.Config{BaseURL: srv.URL + "/api/v4", Repo: "g/p",
		Log: func(format string, args ...any) { *lines = append(*lines, fmt.Sprintf(format, args...)) }})
}

// A 429's Retry-After is waited out before the next request, with one log
// line, instead of failing the tick and retrying at the poll interval against
// a host that asked buzzsaw to back off.
func TestThrottleWaitsOutRetryAfter(t *testing.T) {
	var lines []string
	gl := newThrottled(t, "1", &lines)
	ctx := context.Background()
	if _, err := gl.BaseTip(ctx, "main"); err == nil {
		t.Fatal("the 429 must fail the first call")
	}
	start := time.Now()
	tip, err := gl.BaseTip(ctx, "main")
	if err != nil || tip != "abc" {
		t.Fatalf("tip = %q, err = %v; the wait must clear the throttle", tip, err)
	}
	if time.Since(start) < 500*time.Millisecond {
		t.Fatal("the second call must wait out the Retry-After instead of hitting the API at once")
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "429") {
		t.Fatalf("the wait must be logged once, got:\n%s", strings.Join(lines, "\n"))
	}
}

// A 429 without Retry-After carries no wait to honor, so the call fails at
// once and logs nothing: the queue's own poll interval is the backoff then.
func TestThrottleWithoutRetryAfterDoesNotWait(t *testing.T) {
	var lines []string
	gl := newThrottled(t, "", &lines)
	ctx := context.Background()
	if _, err := gl.BaseTip(ctx, "main"); err == nil {
		t.Fatal("the 429 must fail the first call")
	}
	start := time.Now()
	tip, err := gl.BaseTip(ctx, "main")
	if err != nil || tip != "abc" {
		t.Fatalf("tip = %q, err = %v; without Retry-After the next call must proceed", tip, err)
	}
	if time.Since(start) >= 500*time.Millisecond {
		t.Fatal("without Retry-After the second call must not wait")
	}
	if len(lines) != 0 {
		t.Fatalf("nothing must be logged without a wait, got:\n%s", strings.Join(lines, "\n"))
	}
}

// A Retry-After long enough to stall the queue is clamped, so a nonsensical
// header costs one bounded wait per round, not the whole demanded delay.
func TestThrottleWaitIsBounded(t *testing.T) {
	var lines []string
	gl := newThrottled(t, "3600", &lines)
	ctx := context.Background()
	if _, err := gl.BaseTip(ctx, "main"); err == nil {
		t.Fatal("the 429 must fail the first call")
	}
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := gl.BaseTip(ctx, "main"); err == nil {
		t.Fatal("the clamped wait must still block the second call")
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "1m0s") {
		t.Fatalf("the wait must be logged once, clamped to the bound, got:\n%s", strings.Join(lines, "\n"))
	}
}
