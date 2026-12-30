// Self-tests for the shared fixtures: the fakes and helpers other packages
// borrow must themselves behave as documented, or every test that leans on
// them rests on nothing.
package testutil

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

func TestWriteFakeGHInstallsScriptOnPath(t *testing.T) {
	WriteFakeGH(t, "#!/bin/sh\necho fake-gh\n")
	if _, err := exec.LookPath("gh"); err != nil {
		t.Fatalf("gh not on PATH after WriteFakeGH: %v", err)
	}
}

func TestJobTimingsRelativeToEpoch(t *testing.T) {
	j := Job("unit", "success", 10, 5, 30)
	if j.Name != "unit" || j.Conclusion != "success" {
		t.Fatalf("job = %+v", j)
	}
	if !j.StartedAt.Equal(Epoch.Add(10 * time.Minute)) {
		t.Fatalf("StartedAt = %v, want 10 minutes after Epoch", j.StartedAt)
	}
	if !j.CreatedAt.Equal(j.StartedAt.Add(-30 * time.Second)) {
		t.Fatalf("CreatedAt = %v, want 30 seconds of queue before the start", j.CreatedAt)
	}
	if !j.CompletedAt.Equal(j.StartedAt.Add(5 * time.Minute)) {
		t.Fatalf("CompletedAt = %v, want 5 minutes of run time", j.CompletedAt)
	}
}

func TestEstimateRunsReplacesLeadingJobs(t *testing.T) {
	runs := Fixture().Runs
	est := EstimateRuns(runs, 2)
	if len(est) != len(runs) {
		t.Fatalf("EstimateRuns changed the run count: %d vs %d", len(est), len(runs))
	}
	for i := 0; i < 2; i++ {
		if len(est[i].Jobs) != 1 || !est[i].Jobs[0].Estimated || est[i].Jobs[0].Name != "(run)" {
			t.Fatalf("run %d not replaced by an estimate: %+v", i, est[i].Jobs)
		}
	}
	if len(runs[0].Jobs) < 2 {
		t.Fatalf("EstimateRuns mutated its input: %+v", runs[0].Jobs)
	}
}

func TestFixtureShape(t *testing.T) {
	f := Fixture()
	if f.Name() != "fake" || f.Repo() != "acme/widgets" {
		t.Fatalf("adapter = %s on %s", f.Name(), f.Repo())
	}
	runs, err := f.ListRuns(context.Background(), ci.Query{})
	if err != nil || len(runs) != 8 {
		t.Fatalf("ListRuns = %d runs, %v; the fixture documents 8", len(runs), err)
	}
	pr, err := f.PullRequest(context.Background(), 2)
	if err != nil || !pr.Merged {
		t.Fatalf("PullRequest(2) = %+v, %v; want merged", pr, err)
	}
	pr, err = f.PullRequest(context.Background(), 4)
	if err != nil || pr.Merged {
		t.Fatalf("PullRequest(4) = %+v, %v; want unmerged", pr, err)
	}
	files, err := f.PullRequestFiles(context.Background(), 3)
	if err != nil || len(files) != 1 || files[0] != "src/y.go" {
		t.Fatalf("PullRequestFiles(3) = %v, %v", files, err)
	}
	if f.ListedEvents() != nil {
		t.Fatalf("Fixture events = %v, want nil (every event)", f.ListedEvents())
	}
}

func TestFakeAdapterCacheSource(t *testing.T) {
	f := Fixture()
	u, err := f.CacheUsage(context.Background())
	if err != nil || u.ActiveCount != 5 {
		t.Fatalf("CacheUsage = %+v, %v", u, err)
	}
	cs, err := f.ListCaches(context.Background(), 3)
	if err != nil || len(cs) != 3 {
		t.Fatalf("ListCaches(3) = %d entries, %v; want the limit applied", len(cs), err)
	}
	f.CacheErr = errors.New("cache down")
	if _, err := f.CacheUsage(context.Background()); err == nil {
		t.Fatal("CacheUsage error = nil, want the configured failure")
	}
	if _, err := f.ListCaches(context.Background(), 10); err == nil {
		t.Fatal("ListCaches error = nil, want the configured failure")
	}
}

func TestCacheFixtureUnits(t *testing.T) {
	c := Cache(9, "key", "refs/heads/main", 1.5, 4)
	if c.ID != 9 || c.Key != "key" || c.Ref != "refs/heads/main" {
		t.Fatalf("cache = %+v", c)
	}
	if c.SizeBytes != int64(1.5*GB) {
		t.Fatalf("SizeBytes = %d, want 1.5 GiB", c.SizeBytes)
	}
	if !c.CreatedAt.Equal(Epoch) {
		t.Fatalf("CreatedAt = %v, want Epoch", c.CreatedAt)
	}
	if !c.LastAccessedAt.Equal(Epoch.Add(4 * 24 * time.Hour)) {
		t.Fatalf("LastAccessedAt = %v, want 4 days after Epoch", c.LastAccessedAt)
	}
}

func TestMustReturnsValue(t *testing.T) {
	if got := Must(t, 7, nil); got != 7 {
		t.Fatalf("Must = %v, want 7", got)
	}
}

func TestCaptureLogAndWantWarns(t *testing.T) {
	buf, restore := CaptureLog()
	defer restore()
	if buf.String() != "" {
		t.Fatal("fresh capture not empty")
	}
	logger := slog.New(slog.NewTextHandler(buf, nil))
	logger.Warn("ignoring invalid knob", "knob", "k", "value", "bogus", "keeping default", "5")
	if !strings.Contains(buf.String(), "ignoring invalid") {
		t.Fatalf("captured log missing the warning: %q", buf.String())
	}
	WantWarns(t, buf, 1, "k", "bogus", "5")
}

func TestWantWarnsCountsRejections(t *testing.T) {
	buf, restore := CaptureLog()
	defer restore()
	logger := slog.New(slog.NewTextHandler(buf, nil))
	logger.Warn("ignoring invalid first")
	logger.Warn("ignoring invalid second")
	logger.Info("unrelated line")
	WantWarns(t, buf, 2, "first", "second")
}

func TestGoldenCompares(t *testing.T) {
	Golden(t, "selftest-golden.txt", "stable output\n")
}
