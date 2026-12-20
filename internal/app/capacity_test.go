package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/capacity"
	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/panel"
)

// pendingAdapter is a ci.Adapter with the optional PendingRuns capability,
// which either fails or returns nothing, and counts its calls.
type pendingAdapter struct {
	err   error
	calls int
}

func (a *pendingAdapter) Name() string { return "fake" }
func (a *pendingAdapter) Repo() string { return "a/b" }
func (a *pendingAdapter) ListRuns(context.Context, ci.Query) ([]ci.Run, error) {
	return nil, nil
}
func (a *pendingAdapter) PullRequest(context.Context, int) (ci.PullRequest, error) {
	return ci.PullRequest{}, nil
}
func (a *pendingAdapter) PullRequestFiles(context.Context, int) ([]string, error) {
	return nil, nil
}
func (a *pendingAdapter) PendingRuns(context.Context, int) ([]ci.Run, ci.PendingInfo, error) {
	a.calls++
	return nil, ci.PendingInfo{}, a.err
}

// loggedCapacityManager builds a dry-run manager that records its log lines.
func loggedCapacityManager(lines *[]string) *capacity.Manager {
	return &capacity.Manager{
		Cfg:  capacity.Default(),
		Repo: "a/b",
		Log: func(format string, args ...any) {
			*lines = append(*lines, fmt.Sprintf(format, args...))
		},
	}
}

func TestWithCapacityLogsPendingRunsFailure(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantLog string
	}{
		{"failed live queue read is logged with the repo", errors.New("api down"), "a/b: live queue read failed, queue counts unknown: api down"},
		{"successful live queue read logs nothing", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var lines []string
			s := Source{Repo: "a/b", Capacity: loggedCapacityManager(&lines)}
			pn := &panel.Panel{}
			s.withCapacity(context.Background(), pn, &pendingAdapter{err: c.err}, nil, time.Now().Add(-24*time.Hour), time.Now())
			if c.wantLog == "" {
				if len(lines) != 0 {
					t.Fatalf("unexpected log lines %q", lines)
				}
				return
			}
			if len(lines) != 1 || lines[0] != c.wantLog {
				t.Fatalf("log lines %q, want [%q]", lines, c.wantLog)
			}
		})
	}
}

func TestPanelTicksCapacityOncePerRefresh(t *testing.T) {
	ad := &pendingAdapter{}
	var lines []string
	s := Source{Repo: "a/b", Adapter: ad, Capacity: loggedCapacityManager(&lines), NoCache: true}
	if _, err := Panel(context.Background(), s, time.Now(), diagnose.Options{}); err != nil {
		t.Fatal(err)
	}
	if ad.calls != 1 {
		t.Fatalf("live queue read %d times in one panel refresh, want 1", ad.calls)
	}
}
