package gitlab_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/gitlab"
)

const (
	baseTip   = "aaaa"
	memberSHA = "bbbb"
	rebased   = "cccc"
	batchRef  = "buzzsaw/queue/x"
)

// scripted answers only what a batch member merge needs, to pin the rebase
// handling that GitLab's "Fast-forward merge" method requires.
type scripted struct {
	mu        sync.Mutex
	status    string
	rebase    bool
	mergeErr  string
	calls     []string
	mergedSHA string
	// refuseMerges is how many merge PUTs still get refuseCode before the
	// next one merges, to pin the refused-merge retry handling.
	refuseMerges int
	refuseCode   int
	// diverged makes the target's tip no ancestor of the member, so a content
	// conflict is possible.
	diverged bool
	// clearAfter is how many forced rechecks (merge_ref reads) the host needs
	// before status becomes mergeable; 0 leaves the status alone.
	clearAfter int
	rechecks   int
	// member is what the host reports for the member's own merge request,
	// memberUpdates the updates it received, each answered with updateCode.
	member        map[string]string
	memberUpdates []map[string]string
	updateCode    int
	// tipAfterCheck is where the base moves once its ancestry was checked for
	// the first time, to pin a push that races the landing.
	tipAfterCheck string
	checked       bool
	// listed is the head the queue listing shows for the labelled member.
	listed string
	// failDeletes makes every branch delete answer 500, as a host that cannot
	// reach its ref store does.
	failDeletes bool
}

func (s *scripted) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := r.URL.Path
	s.calls = append(s.calls, r.Method+" "+p)
	write := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
	switch {
	case strings.HasSuffix(p, "/repository/merge_base"):
		s.checked = true
		id := baseTip
		if s.diverged {
			id = "0000"
		}
		write(200, map[string]string{"id": id})
	case strings.HasSuffix(p, "/merge_ref"):
		if s.rechecks++; s.rechecks == s.clearAfter {
			s.status = "mergeable"
		}
		if s.status != "mergeable" {
			write(400, map[string]string{"message": "Merge request is not mergeable"})
			return
		}
		write(200, map[string]string{"commit_id": "eeee"})
	case r.Method == "GET" && s.mergedSHA != "" && strings.HasSuffix(p, "/repository/branches/"+batchRef):
		write(200, map[string]any{"commit": map[string]string{"id": s.mergedSHA}})
	case r.Method == "GET" && s.checked && s.tipAfterCheck != "" && strings.Contains(p, "/repository/branches/"):
		write(200, map[string]any{"commit": map[string]string{"id": s.tipAfterCheck}})
	case r.Method == "GET" && strings.Contains(p, "/repository/branches/"):
		write(200, map[string]any{"commit": map[string]string{"id": baseTip}})
	case r.Method == "POST" && strings.HasSuffix(p, "/repository/branches"):
		write(201, nil)
	case r.Method == "GET" && s.listed != "" && strings.HasSuffix(p, "/merge_requests"):
		write(200, []map[string]any{{"iid": 2, "sha": s.listed, "labels": []string{"queue"}}})
	case r.Method == "DELETE":
		if s.failDeletes {
			write(500, map[string]string{"message": "delete failed"})
			return
		}
		write(204, nil)
	case r.Method == "POST" && strings.HasSuffix(p, "/merge_requests"):
		write(201, map[string]int{"iid": 9})
	case r.Method == "PUT" && strings.HasSuffix(p, "/rebase"):
		s.status, s.rebase = "mergeable", true
		write(202, map[string]bool{"rebase_in_progress": true})
	case r.Method == "GET" && strings.HasSuffix(p, "/merge_requests/9"):
		sha, mergeErr := memberSHA, ""
		if s.rebase {
			sha, mergeErr = rebased, s.mergeErr
		}
		write(200, map[string]any{"detailed_merge_status": s.status, "sha": sha, "merge_error": mergeErr})
	case r.Method == "GET" && strings.HasSuffix(p, "/merge_requests/2") && s.member != nil:
		write(200, s.member)
	case r.Method == "PUT" && strings.HasSuffix(p, "/merge_requests/2"):
		var update map[string]string
		_ = json.NewDecoder(r.Body).Decode(&update)
		s.memberUpdates = append(s.memberUpdates, update)
		write(s.updateCode, nil)
	case r.Method == "PUT" && strings.HasSuffix(p, "/merge"):
		if s.refuseMerges > 0 {
			s.refuseMerges--
			write(s.refuseCode, map[string]string{"message": "Branch cannot be merged"})
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mergedSHA = body["sha"]
		write(200, nil)
	default:
		write(404, nil)
	}
}

// mustStageMember stages PR 2's head as the only batch member.
func mustStageMember(t *testing.T, gl *gitlab.Forge) {
	t.Helper()
	if _, err := gl.CreateTempRef(context.Background(), batchRef, baseTip, []forge.PR{{Number: 2, HeadSHA: memberSHA}}); err != nil {
		t.Fatal(err)
	}
}

func TestBatchMemberIsRebasedWhenNotFastForward(t *testing.T) {
	s, gl, _ := newLogged(t, &scripted{status: "need_rebase"})
	mustStageMember(t, gl)
	if s.mergedSHA != rebased {
		t.Fatalf("merge must use the rebased head %q, got %q", rebased, s.mergedSHA)
	}
}

func TestLandingNeverRebases(t *testing.T) {
	for _, tc := range []struct {
		name          string
		tipAfterCheck string
		moved         bool
	}{
		{name: "base unmoved"},
		{name: "base moved during the landing", tipAfterCheck: "dddd", moved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, gl, lines := newLogged(t, &scripted{status: "need_rebase", tipAfterCheck: tc.tipAfterCheck})
			err := gl.FastForward(context.Background(), "main", memberSHA)
			if err == nil || errors.Is(err, forge.ErrBaseMoved) != tc.moved {
				t.Fatalf("got %v, want base moved %v", err, tc.moved)
			}
			checkConflictLog(t, *lines, `path=prepareMerge/status HTTP 200 detailed_merge_status="need_rebase" merge_error=""`)
			for _, c := range s.calls {
				if strings.HasSuffix(c, "/rebase") {
					t.Fatalf("landing must not rebase: %v", s.calls)
				}
			}
		})
	}
}

// A rebased member lands under a new SHA, so GitLab leaves its merge request
// open and admitted: the adapter must close it, but only while it still shows
// the head that landed.
func TestLandingClosesRebasedMembers(t *testing.T) {
	opened := func(sha, target string) map[string]string {
		return map[string]string{"state": "opened", "sha": sha, "target_branch": target}
	}
	for _, tc := range []struct {
		name       string
		status     string
		member     map[string]string
		updateCode int
		dropRef    bool
		updates    int
		logged     int
	}{
		{name: "rebased member is closed", status: "need_rebase", member: opened(memberSHA, "main"), updateCode: 200, updates: 1},
		{name: "failed close is logged, not returned", status: "need_rebase", member: opened(memberSHA, "main"), updateCode: 500, updates: 1, logged: 1},
		{name: "new commits are left alone", status: "need_rebase", member: opened("dddd", "main"), updateCode: 200},
		{name: "other target is left alone", status: "need_rebase", member: opened(memberSHA, "dev"), updateCode: 200},
		{name: "already closed", status: "need_rebase", updateCode: 200,
			member: map[string]string{"state": "closed", "sha": memberSHA, "target_branch": "main"}},
		{name: "no such merge request", status: "need_rebase", updateCode: 200},
		{name: "member that was not rebased", status: "mergeable", member: opened(memberSHA, "main"), updateCode: 200},
		{name: "deleted temp ref is forgotten", status: "need_rebase", member: opened(memberSHA, "main"), updateCode: 200, dropRef: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, gl, lines := newLogged(t, &scripted{status: tc.status, member: tc.member, updateCode: tc.updateCode})
			mustStageMember(t, gl)
			if len(s.memberUpdates) != 0 {
				t.Fatalf("staging must not touch the member: %v", s.memberUpdates)
			}
			tip := s.mergedSHA
			if tc.dropRef {
				if err := gl.DeleteRef(context.Background(), batchRef); err != nil {
					t.Fatal(err)
				}
			}
			if err := gl.FastForward(context.Background(), "main", tip); err != nil {
				t.Fatalf("landing must succeed: %v", err)
			}
			if len(s.memberUpdates) != tc.updates || len(*lines) != tc.logged {
				t.Fatalf("updates = %v, log = %q, want %d and %d", s.memberUpdates, *lines, tc.updates, tc.logged)
			}
			for _, u := range s.memberUpdates {
				if u["state_event"] != "close" || u["remove_labels"] != "queue" {
					t.Fatalf("update must close and unlabel the member, got %v", u)
				}
			}
		})
	}
}

// A landed member whose close failed still carries the queue label: it must
// stay out of the queue while the close is retried.
func TestUnclosedLandedMemberIsNotRequeued(t *testing.T) {
	s, gl, _ := newLogged(t, &scripted{status: "need_rebase", updateCode: 500, listed: memberSHA,
		member: map[string]string{"state": "opened", "sha": memberSHA, "target_branch": "main"}})
	mustStageMember(t, gl)
	if err := gl.FastForward(context.Background(), "main", s.mergedSHA); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name            string
		listed          string
		updateCode      int
		queued, updates int
	}{
		{name: "close still failing", listed: memberSHA, updateCode: 500, updates: 2},
		{name: "new commits are admitted", listed: "dddd", updateCode: 500, queued: 1, updates: 2},
		{name: "retried close succeeds", listed: memberSHA, updateCode: 200, updates: 3},
		{name: "closed member is forgotten", listed: memberSHA, updateCode: 200, queued: 1, updates: 3},
	} {
		s.mu.Lock()
		s.listed, s.updateCode = step.listed, step.updateCode
		s.mu.Unlock()
		got, err := gl.ListQueued(context.Background(), "main")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != step.queued || len(s.memberUpdates) != step.updates {
			t.Fatalf("%s: queued = %v, updates = %d, want %d queued and %d updates", step.name, got, len(s.memberUpdates), step.queued, step.updates)
		}
	}
}
