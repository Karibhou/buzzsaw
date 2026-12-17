package gitlab_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/gitlab"
)

const (
	baseTip   = "aaaa"
	memberSHA = "bbbb"
	rebased   = "cccc"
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
}

func (s *scripted) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := r.URL.Path
	s.calls = append(s.calls, r.Method+" "+p)
	write := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
	switch {
	case strings.HasSuffix(p, "/repository/merge_base"):
		write(200, map[string]string{"id": baseTip})
	case r.Method == "GET" && strings.Contains(p, "/repository/branches/"):
		write(200, map[string]any{"commit": map[string]string{"id": baseTip}})
	case r.Method == "POST" && strings.HasSuffix(p, "/repository/branches"):
		write(201, nil)
	case r.Method == "DELETE":
		write(204, nil)
	case r.Method == "POST" && strings.HasSuffix(p, "/merge_requests"):
		write(201, map[string]int{"iid": 9})
	case r.Method == "PUT" && strings.HasSuffix(p, "/rebase"):
		s.status, s.rebase = "mergeable", true
		write(202, map[string]bool{"rebase_in_progress": true})
	case r.Method == "GET" && strings.HasSuffix(p, "/merge_requests/9"):
		sha := memberSHA
		if s.rebase {
			sha = rebased
		}
		write(200, map[string]any{"detailed_merge_status": s.status, "sha": sha, "merge_error": s.mergeErr})
	case r.Method == "PUT" && strings.HasSuffix(p, "/merge"):
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mergedSHA = body["sha"]
		write(200, nil)
	default:
		write(404, nil)
	}
}

func newScripted(t *testing.T, status, mergeErr string) (*scripted, *gitlab.Forge) {
	s := &scripted{status: status, mergeErr: mergeErr}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, gitlab.New(gitlab.Config{BaseURL: srv.URL + "/api/v4", Repo: "g/p", RetryPause: time.Millisecond})
}

func TestBatchMemberIsRebasedWhenNotFastForward(t *testing.T) {
	s, gl := newScripted(t, "need_rebase", "")
	if _, err := gl.CreateTempRef(context.Background(), "buzzsaw/queue/x", baseTip, []forge.PR{{Number: 2, HeadSHA: memberSHA}}); err != nil {
		t.Fatal(err)
	}
	if s.mergedSHA != rebased {
		t.Fatalf("merge must use the rebased head %q, got %q", rebased, s.mergedSHA)
	}
}

func TestRebaseFailureIsAConflict(t *testing.T) {
	_, gl := newScripted(t, "need_rebase", "Rebase failed: conflict")
	_, err := gl.CreateTempRef(context.Background(), "buzzsaw/queue/x", baseTip, []forge.PR{{Number: 2, HeadSHA: memberSHA}})
	var ce *forge.ConflictError
	if !errors.As(err, &ce) || ce.PR != 2 {
		t.Fatalf("want ConflictError for PR 2, got %v", err)
	}
}

func TestLandingNeverRebases(t *testing.T) {
	s, gl := newScripted(t, "need_rebase", "")
	err := gl.FastForward(context.Background(), "main", memberSHA)
	if !errors.Is(err, forge.ErrBaseMoved) {
		t.Fatalf("want ErrBaseMoved, got %v", err)
	}
	for _, c := range s.calls {
		if strings.HasSuffix(c, "/rebase") {
			t.Fatalf("landing must not rebase: %v", s.calls)
		}
	}
}
