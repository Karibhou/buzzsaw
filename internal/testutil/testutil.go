// Package testutil has shared fakes and fixtures for tests.
package testutil

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/oplog"
)

// WriteFakeGH installs an executable gh script on PATH that stands in for
// the real gh in tests. The script is a unix shell script, so a test that
// needs it is skipped on Windows.
func WriteFakeGH(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake gh is a shell script")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

// Epoch is the fixed base time for fixtures.
var Epoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// Job builds a job that waited q seconds then ran for mins minutes, starting
// startMin minutes after Epoch.
func Job(name, conclusion string, startMin, mins float64, queueSec float64) ci.Job {
	start := Epoch.Add(time.Duration(startMin * float64(time.Minute)))
	return ci.Job{Name: name, Conclusion: conclusion,
		CreatedAt:   start.Add(-time.Duration(queueSec * float64(time.Second))),
		StartedAt:   start,
		CompletedAt: start.Add(time.Duration(mins * float64(time.Minute)))}
}

// EstimateRuns returns a copy of runs in which the first n runs carry one
// Estimated "(run)" placeholder job instead of their per-job timings, as an
// adapter does once its job-fetch budget runs out.
func EstimateRuns(runs []ci.Run, n int) []ci.Run {
	out := append([]ci.Run(nil), runs...)
	for i := 0; i < n && i < len(out); i++ {
		out[i].Jobs = []ci.Job{{Name: "(run)", Conclusion: out[i].Conclusion, StartedAt: Epoch, CompletedAt: Epoch.Add(5 * time.Minute), Estimated: true}}
	}
	return out
}

// FakeAdapter is an in-memory ci.Adapter.
type FakeAdapter struct {
	RepoName string
	Runs     []ci.Run
	Merged   map[int]bool
	Files    map[int][]string
	// PanicFiles lists PRs whose file read panics; tests use it to cover
	// the worker-pool panic recovery paths.
	PanicFiles map[int]bool
	// Events is what ListedEvents reports; nil means every trigger event.
	Events []string
	// Usage and Caches back ci.CacheSource; CacheErr makes both reads fail.
	Usage    ci.CacheUsage
	Caches   []ci.CacheEntry
	CacheErr error
}

// ListedEvents implements ci.EventScope.
func (f *FakeAdapter) ListedEvents() []string { return f.Events }

// Name implements ci.Adapter.
func (f *FakeAdapter) Name() string { return "fake" }

// Repo implements ci.Adapter.
func (f *FakeAdapter) Repo() string { return f.RepoName }

// ListRuns implements ci.Adapter.
func (f *FakeAdapter) ListRuns(context.Context, ci.Query) ([]ci.Run, error) { return f.Runs, nil }

// PullRequest implements ci.Adapter.
func (f *FakeAdapter) PullRequest(_ context.Context, n int) (ci.PullRequest, error) {
	return ci.PullRequest{Number: n, Merged: f.Merged[n]}, nil
}

// PullRequestFiles implements ci.Adapter.
func (f *FakeAdapter) PullRequestFiles(_ context.Context, n int) ([]string, error) {
	if f.PanicFiles[n] {
		panic("boom")
	}
	return f.Files[n], nil
}

// CacheUsage implements ci.CacheSource.
func (f *FakeAdapter) CacheUsage(context.Context) (ci.CacheUsage, error) {
	return f.Usage, f.CacheErr
}

// ListCaches implements ci.CacheSource.
func (f *FakeAdapter) ListCaches(_ context.Context, limit int) ([]ci.CacheEntry, error) {
	if f.CacheErr != nil {
		return nil, f.CacheErr
	}
	if len(f.Caches) > limit {
		return f.Caches[:limit], nil
	}
	return f.Caches, nil
}

// GB is one gibibyte, for cache fixtures.
const GB = 1024 * 1024 * 1024

// Cache builds a cache entry of gb gibibytes saved at Epoch and last
// restored accessDays later.
func Cache(id int64, key, ref string, gb float64, accessDays int) ci.CacheEntry {
	return ci.CacheEntry{ID: id, Key: key, Ref: ref, SizeBytes: int64(gb * GB), CreatedAt: Epoch, LastAccessedAt: Epoch.Add(time.Duration(accessDays) * 24 * time.Hour)}
}

// Fixture is a small deterministic history: 3 merged PRs (one with a rerun
// head and cancelled work) and one unmerged PR.
func Fixture() *FakeAdapter {
	pr := func(n int) []ci.PRRef { return []ci.PRRef{{Number: n, BaseRef: "main"}} }
	run := func(id int64, wf, concl, sha string, n int, attempt int, jobs ...ci.Job) ci.Run {
		return ci.Run{ID: id, Workflow: wf, Conclusion: concl, HeadSHA: sha, Attempt: attempt, CreatedAt: Epoch, PRs: pr(n), Jobs: jobs}
	}
	var runs []ci.Run
	id := int64(0)
	add := func(r ci.Run) { id++; r.ID = id; runs = append(runs, r) }
	// PR 1: docs-only, one head, tests and docs checks.
	add(run(0, "tests", "success", "a1", 1, 1, Job("unit (1)", "success", 0, 10, 20), Job("unit (2)", "success", 0, 10, 30), Job("lint", "success", 0, 2, 5)))
	add(run(0, "docker", "success", "a1", 1, 1, Job("build", "success", 1, 6, 40)))
	// PR 2: two heads; first head cancelled midway by a push.
	add(run(0, "tests", "cancelled", "b1", 2, 1, Job("unit (1)", "cancelled", 10, 4, 15), Job("unit (2)", "cancelled", 10, 4, 25), Job("lint", "success", 10, 2, 5)))
	add(run(0, "tests", "success", "b2", 2, 1, Job("unit (1)", "success", 20, 12, 10), Job("unit (2)", "success", 20, 6, 12), Job("lint", "success", 20, 2, 5)))
	add(run(0, "docker", "success", "b2", 2, 2, Job("build", "success", 21, 6, 60)))
	// PR 3: failure then rerun success on the same head.
	add(run(0, "tests", "failure", "c1", 3, 1, Job("unit (1)", "failure", 30, 9, 10), Job("unit (2)", "success", 30, 10, 12), Job("lint", "success", 30, 2, 5)))
	add(run(0, "tests", "success", "c1", 3, 2, Job("unit (1)", "success", 45, 10, 10), Job("unit (2)", "skipped", 45, 0, 0), Job("lint", "success", 45, 2, 5)))
	// PR 4: never merged.
	add(run(0, "tests", "success", "d1", 4, 1, Job("unit (1)", "success", 50, 10, 9), Job("unit (2)", "success", 50, 10, 9), Job("lint", "success", 50, 2, 5)))
	// Cache state: 9.5 GB of 10 GB, a go module cache duplicated per PR ref
	// and one big reused image layer cache that fits a registry better.
	caches := []ci.CacheEntry{
		Cache(1, "Linux-go-0123456789abcdef", "refs/heads/main", 2.5, 3),
		Cache(2, "Linux-go-fedcba9876543210", "refs/pull/2/merge", 2.5, 0),
		Cache(3, "Linux-go-abcdef0123456789", "refs/pull/3/merge", 2.0, 0),
		Cache(4, "docker-layers-v1.2.3", "refs/heads/main", 2.0, 5),
		Cache(5, "npm-Linux-00ff00ff00ff", "refs/heads/main", 0.5, 2),
	}
	return &FakeAdapter{
		RepoName: "acme/widgets",
		Runs:     runs,
		Merged:   map[int]bool{1: true, 2: true, 3: true},
		Files:    map[int][]string{1: {"docs/a.md", "README.md"}, 2: {"src/x.go"}, 3: {"src/y.go"}},
		Usage:    ci.CacheUsage{ActiveBytes: int64(9.5 * GB), ActiveCount: len(caches)},
		Caches:   caches,
	}
}

// Golden compares got with testdata/name, rewriting it when UPDATE_GOLDEN=1.
func Golden(t *testing.T, name, got string) {
	t.Helper()
	path := "testdata/" + name
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden %s: %v (run with UPDATE_GOLDEN=1)", path, err)
	}
	if strings.TrimSpace(string(want)) != strings.TrimSpace(got) {
		t.Errorf("golden %s mismatch\n--- want\n%s\n--- got\n%s", name, want, got)
	}
}

// Must fails the test on error.
func Must[T any](t *testing.T, v T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(fmt.Sprint(err))
	}
	return v
}

// SyncBuffer is a writer safe for code that logs from worker goroutines;
// tests hand it to a logger and read what was written.
type SyncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

// Write appends p under the lock.
func (b *SyncBuffer) Write(p []byte) (n int, err error) {
	b.mu.Lock()
	n, err = b.buf.Write(p)
	b.mu.Unlock()
	return n, err
}

// String returns everything written so far.
func (b *SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.buf.String()
	return out
}

// CaptureLog redirects the process-wide operational log to a buffer and
// returns it with a func restoring the previous logger; tests use it for
// lines logged from packages under test, such as recovered worker panics.
func CaptureLog() (*SyncBuffer, func()) {
	log := &SyncBuffer{}
	return log, oplog.Swap(slog.New(slog.NewTextHandler(log, nil)))
}

// WantWarns fails t when log does not hold exactly n knob-rejection
// warnings; each of wants must appear in them, so a test names the knob,
// the rejected value and the default kept.
func WantWarns(t *testing.T, log *SyncBuffer, n int, wants ...string) {
	t.Helper()
	if got := strings.Count(log.String(), "ignoring invalid"); got != n {
		t.Fatalf("got %d rejection warnings, want %d:\n%s", got, n, log)
	}
	if n == 0 {
		return
	}
	for _, want := range wants {
		if !strings.Contains(log.String(), want) {
			t.Errorf("warning missing %q:\n%s", want, log)
		}
	}
}
