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

// newLogged serves scripted answers and collects the lines the adapter logs,
// so the diagnostics hooks are pinned the same way the rebase handling is.
func newLogged(t *testing.T, s *scripted) (*scripted, *gitlab.Forge, *[]string) {
	var lines []string
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	gl := gitlab.New(gitlab.Config{BaseURL: srv.URL + "/api/v4", Repo: "g/p", RetryPause: time.Millisecond,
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

func TestConflictDiagnostics(t *testing.T) {
	const alwaysRefuse = 1000
	for _, tc := range []struct {
		name, status, mergeErr string
		refuseCode             int
		want                   string
	}{
		{name: "conflict", status: "conflict",
			want: `path=prepareMerge/status HTTP 200 detailed_merge_status="conflict" merge_error=""`},
		{name: "failed rebase", status: "need_rebase", mergeErr: "Rebase failed:\nconflict",
			want: `path=prepareMerge/rebase_error HTTP 200 detailed_merge_status="mergeable" merge_error="Rebase failed:\nconflict"`},
		{name: "refused merge 405", status: "mergeable", refuseCode: http.StatusMethodNotAllowed,
			want: `path=mergeScratch/merge_put HTTP 405 detailed_merge_status="mergeable" merge_error=""`},
		{name: "refused merge 406", status: "mergeable", refuseCode: http.StatusNotAcceptable,
			want: `path=mergeScratch/merge_put HTTP 406 detailed_merge_status="mergeable" merge_error=""`},
		{name: "refused merge 422", status: "mergeable", refuseCode: http.StatusUnprocessableEntity,
			want: `path=mergeScratch/merge_put HTTP 422 detailed_merge_status="mergeable" merge_error=""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &scripted{status: tc.status, mergeErr: tc.mergeErr, refuseCode: tc.refuseCode}
			if tc.refuseCode != 0 {
				s.refuseMerges = alwaysRefuse
			}
			_, gl, lines := newLogged(t, s)
			_, err := gl.CreateTempRef(context.Background(), batchRef, baseTip, []forge.PR{{Number: 2, HeadSHA: memberSHA}})
			var ce *forge.ConflictError
			if !errors.As(err, &ce) || ce.PR != 2 {
				t.Fatalf("want ConflictError for PR 2, got %v", err)
			}
			checkConflictLog(t, *lines, gl.RetryStats().NotFoundRetries, tc.want)
		})
	}
}

func checkConflictLog(t *testing.T, lines []string, retries int64, want string) {
	t.Helper()
	if int64(len(lines)) != retries+1 || !strings.Contains(lines[len(lines)-1], want) {
		t.Fatalf("want %d retry lines followed by one conflict with %q, got %q", retries, want, lines)
	}
}

// A mergeability check that never settles spends its poll budget silently and
// only then fails the member; the spent budget must be counted and logged so
// the wait is visible before the terminal error surfaces.
func TestMergeabilityPollBudgetIsCountedAndLogged(t *testing.T) {
	_, gl, lines := newLogged(t, &scripted{status: "checking"})
	_, err := gl.CreateTempRef(context.Background(), "buzzsaw/queue/x", baseTip, []forge.PR{{Number: 2, HeadSHA: memberSHA}})
	if err == nil || !strings.Contains(err.Error(), "cannot be merged") {
		t.Fatalf("a spent poll budget must surface the terminal status, got %v", err)
	}
	if st := gl.RetryStats(); st.NotFoundExhausted != 1 || st.NotFoundRetries != 0 {
		t.Fatalf("retry stats = %+v, want one spent poll budget and no merge retries", st)
	}
	if len(*lines) != 1 || !strings.Contains((*lines)[0], "mergeability") {
		t.Fatalf("the spent poll budget must be logged once, got:\n%s", strings.Join(*lines, "\n"))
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
