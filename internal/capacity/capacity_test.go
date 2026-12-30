package capacity

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

var t0 = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

func at(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }

// obs builds an observation with a recent p90 (minutes; negative means no samples).
func obs(now time.Time, p90Min float64, queued, running int) Observation {
	o := Observation{At: now, Since: now.Add(-24 * time.Hour), PendingKnown: true, Queued: queued, Running: running, Checks: []CheckStat{{Name: "build", P50: 60, P90: 120, N: 9, Queued: queued}}, Pools: []PoolStat{{Pool: "oke-pool", Queued: queued}}, PRs: []int{1, 2}}
	if p90Min >= 0 {
		o.Recent = &Dist{P50: p90Min * 30, P90: p90Min * 60, N: 20}
		o.Overall = o.Recent
	}
	return o
}

type tick struct {
	min    int
	o      Observation
	action string
}

func run(t *testing.T, cfg Config, ticks []tick) State {
	t.Helper()
	var st State
	for _, k := range ticks {
		d := Step(&st, k.o, cfg, at(k.min))
		if d.Action == ActionRecover {
			st.Active, st.Issue = false, nil
		}
		if d.Action != k.action {
			t.Fatalf("minute %d: action %q, want %q (%s)", k.min, d.Action, k.action, d.Reason)
		}
		if d.Action == ActionOpen && st.Issue == nil {
			st.Issue = &IssueRef{Number: 1, LastCommentAt: at(k.min)}
		}
	}
	return st
}

func TestStep(t *testing.T) {
	cfg := Default()
	noData := Observation{At: t0}
	bad := func(m int) tick { return tick{m, obs(at(m), 13, 0, 0), ""} }
	good := func(m int) tick { return tick{m, obs(at(m), 1, 0, 0), ""} }
	opened := []tick{bad(0), {15, obs(at(15), 13, 0, 0), ActionOpen}}
	cases := []struct {
		name  string
		ticks []tick
	}{
		{"shortfall opens after 15 min over 5 min p90", []tick{
			bad(0), bad(10), {15, obs(at(15), 14, 0, 0), ActionOpen},
		}},
		{"short blip does not open", []tick{
			bad(0), bad(10), good(11), bad(20), bad(30), {35, obs(at(35), 13, 0, 0), ActionOpen},
		}},
		{"p90 at the threshold is not a breach", []tick{
			{0, obs(at(0), 5, 0, 0), ""}, {20, obs(at(20), 5, 0, 0), ""},
		}},
		{"queued over N with flat running opens", []tick{
			{0, obs(at(0), 1, 150, 40), ""}, {10, obs(at(10), 1, 150, 40), ""}, {15, obs(at(15), 1, 150, 40), ActionOpen},
		}},
		{"running growth resets the queue trigger", []tick{
			{0, obs(at(0), 1, 150, 40), ""}, {10, obs(at(10), 1, 150, 55), ""}, {16, obs(at(16), 1, 150, 55), ""},
		}},
		{"hysteresis: 3 min p90 keeps the shortfall open and does not recover", []tick{
			opened[0], opened[1], good(20), {30, obs(at(30), 3, 0, 0), ""}, {60, obs(at(60), 3, 0, 0), ""}, bad(61),
		}},
		{"recovery after 30 min under 2 min", []tick{
			opened[0], opened[1], good(20), good(49), {50, obs(at(50), 1, 0, 0), ActionRecover},
		}},
		{"missing data keeps the shortfall and never recovers", []tick{
			{0, obs(at(0), 13, 0, 0), ""}, {15, obs(at(15), 13, 0, 0), ActionOpen}, {20, obs(at(20), 1, 0, 0), ""}, {30, noData, ""}, {60, noData, ""}, {61, obs(at(61), 1, 0, 0), ""},
		}},
		{"missing data resets a pending breach", []tick{
			bad(0), {10, noData, ""}, bad(16), bad(30), {31, obs(at(31), 13, 0, 0), ActionOpen},
		}},
		{"idle queue (no jobs, none queued) counts as recovered", []tick{
			opened[0], opened[1], {16, obs(at(16), -1, 0, 0), ""}, {46, obs(at(46), -1, 0, 0), ActionRecover},
		}},
		{"comment at most hourly", []tick{
			opened[0], opened[1], bad(30), bad(74), {75, obs(at(75), 13, 0, 0), ActionComment},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { run(t, cfg, c.ticks) })
	}
}

func TestSeverity(t *testing.T) {
	cfg := Default()
	cases := []struct {
		name   string
		p90    float64
		queued int
		want   string
	}{{"warning", 8, 10, SeverityWarning}, {"critical by wait", 16, 10, SeverityCritical}, {"critical by queued", 8, 500, SeverityCritical}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var st State
			Step(&st, obs(at(0), c.p90, c.queued, 1), cfg, at(0))
			Step(&st, obs(at(15), c.p90, c.queued, 1), cfg, at(15))
			if st.Severity != c.want {
				t.Fatalf("severity %q, want %q", st.Severity, c.want)
			}
		})
	}
}

func manager(t *testing.T, f IssueForge, file bool, path string) *Manager {
	t.Helper()
	cfg := Default()
	cfg.FileIssues = file
	return &Manager{Cfg: cfg, Repo: "org/app", Forge: f, StatePath: path}
}

func TestManagerFilesOnceCommentsAndCloses(t *testing.T) {
	f := &Fake{}
	m := manager(t, f, true, "")
	ctx := context.Background()
	for _, min := range []int{0, 15, 30, 75, 76} {
		m.Tick(ctx, obs(at(min), 13, 200, 5), at(min))
	}
	if len(f.Issues) != 1 {
		t.Fatalf("issues %d, want 1", len(f.Issues))
	}
	i := f.Issues[0]
	if i.Title != "Runner capacity shortfall: queue wait p90 13 min" || i.Labels[0] != "bug" || i.Assignee[0] != "clubanderson" {
		t.Fatalf("bad issue %+v", i)
	}
	if !strings.Contains(i.Body, Marker("org/app")) || !strings.Contains(i.Body, "| build |") || !strings.Contains(i.Body, "ephemeral") {
		t.Fatalf("body lacks evidence: %s", i.Body)
	}
	if len(i.Comments) != 1 {
		t.Fatalf("comments %d, want 1 (hourly cap)", len(i.Comments))
	}
	st := m.Tick(ctx, obs(at(80), 13, 200, 5), at(80))
	if st.IssueNumber == nil || st.Summary != "Runner capacity: shortfall detected, issue #1" {
		t.Fatalf("status %+v", st)
	}
	for _, min := range []int{90, 119, 120} {
		m.Tick(ctx, obs(at(min), 1, 0, 5), at(min))
	}
	if i.Open || len(i.Comments) != 2 || !strings.Contains(i.Comments[1], "Recovered") {
		t.Fatalf("not closed with recovery comment: open=%v comments=%d", i.Open, len(i.Comments))
	}
}

func TestManagerDryRunWritesNothing(t *testing.T) {
	f := &Fake{}
	m := manager(t, f, false, "")
	var st Status
	for _, min := range []int{0, 15, 30} {
		st = m.Tick(context.Background(), obs(at(min), 13, 0, 0), at(min))
	}
	if len(f.Issues) != 0 {
		t.Fatal("dry run wrote an issue")
	}
	if !st.DryRun || st.State != StateShortfall || st.IssueNumber != nil || !strings.Contains(st.Summary, "dry run") {
		t.Fatalf("status %+v", st)
	}
}

func TestManagerDedupeAfterRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.json")
	f := &Fake{}
	m := manager(t, f, true, path)
	m.Tick(ctx, obs(at(0), 13, 0, 0), at(0))
	m.Tick(ctx, obs(at(15), 13, 0, 0), at(15))

	// Restart with the state file: no new issue, no early comment.
	m2 := manager(t, f, true, path)
	st := m2.Tick(ctx, obs(at(20), 13, 0, 0), at(20))
	if len(f.Issues) != 1 || len(f.Issues[0].Comments) != 0 || st.IssueNumber == nil {
		t.Fatalf("restart duplicated or commented: %d issues, status %+v", len(f.Issues), st)
	}

	// Restart that lost its state: the marker adopts the open issue.
	m3 := manager(t, f, true, "")
	m3.Tick(ctx, obs(at(100), 13, 0, 0), at(100))
	st = m3.Tick(ctx, obs(at(115), 13, 0, 0), at(115))
	if len(f.Issues) != 1 || st.IssueNumber == nil || *st.IssueNumber != 1 {
		t.Fatalf("marker dedupe failed: %d issues, status %+v", len(f.Issues), st)
	}
}

func TestManagerFailedWriteIsRetried(t *testing.T) {
	f := &Fake{Err: context.DeadlineExceeded}
	m := manager(t, f, true, "")
	ctx := context.Background()
	m.Tick(ctx, obs(at(0), 13, 0, 0), at(0))
	st := m.Tick(ctx, obs(at(15), 13, 0, 0), at(15))
	if st.LastError == "" || st.IssueNumber != nil {
		t.Fatalf("error not reported: %+v", st)
	}
	f.Err = nil
	st = m.Tick(ctx, obs(at(16), 13, 0, 0), at(16))
	if len(f.Issues) != 1 || st.IssueNumber == nil {
		t.Fatalf("not retried: %+v", st)
	}
}

func TestManagerMissingDataStatus(t *testing.T) {
	m := manager(t, &Fake{}, false, "")
	st := m.Tick(context.Background(), Observation{At: t0}, t0)
	if st.State != StateUnknown || st.RecentP90Seconds != nil || st.QueuedChecks != nil {
		t.Fatalf("unknown must be null, got %+v", st)
	}
}

// TestManagerInsufficientDataStatus pins the status against the detector's
// own gate: wherever Step declines with insufficient data, the panel must
// report unknown with the cause, not ok (#531).
func TestManagerInsufficientDataStatus(t *testing.T) {
	few := func(n int) *Dist { return &Dist{P50: 60, P90: 120, N: n} }
	cases := []struct {
		name    string
		o       Observation
		state   string
		summary string
	}{
		{
			"no samples and the live queue was not read",
			Observation{At: t0},
			StateUnknown,
			"Runner capacity: unknown (no queue samples and the live queue was not read)",
		},
		{
			"few samples and the live queue was not read",
			Observation{At: t0, Recent: few(4)},
			StateUnknown,
			"Runner capacity: unknown (no queue samples and the live queue was not read)",
		},
		{
			"few samples with a sub-threshold queued count",
			Observation{At: t0, Recent: few(4), PendingKnown: true, Queued: 2, Running: 1},
			StateUnknown,
			"Runner capacity: unknown (too few queue samples to judge)",
		},
		{
			"few samples with an idle queue",
			Observation{At: t0, Recent: few(4), PendingKnown: true},
			StateOK,
			"Runner capacity: ok",
		},
		{
			"few samples with the queue over the threshold are judged by the queue trigger",
			Observation{At: t0, Recent: few(4), PendingKnown: true, Queued: 150, Running: 40},
			StateWatching,
			"Runner capacity: queue wait elevated, watching",
		},
		{
			"enough samples with the live queue not read still judges",
			Observation{At: t0, Recent: few(DefaultMinSamples)},
			StateOK,
			"Runner capacity: ok",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := manager(t, &Fake{}, false, "")
			st := m.Tick(context.Background(), c.o, t0)
			if st.State != c.state || st.Summary != c.summary {
				t.Fatalf("state %q summary %q, want %q and %q", st.State, st.Summary, c.state, c.summary)
			}
		})
	}
}

func TestIssueBodyStaysUnderLimit(t *testing.T) {
	o := obs(t0, 13, 5, 1)
	for i := 0; i < 5000; i++ {
		o.Checks = append(o.Checks, CheckStat{Name: strings.Repeat("x", 100)})
		o.PRs = append(o.PRs, i)
	}
	cfg := Default()
	cfg.MaxBodyChars = 3000
	if n := len([]rune(IssueBody("org/app", o, cfg, SeverityWarning, t0))); n > cfg.MaxBodyChars {
		t.Fatalf("body %d chars over %d", n, cfg.MaxBodyChars)
	}
	if n := len(IssueBody("org/app", o, Default(), SeverityWarning, t0)); n >= DefaultMaxBodyChars {
		t.Fatalf("default body %d chars", n)
	}
}

func TestObserve(t *testing.T) {
	cfg := Default()
	done := ci.Run{HeadSHA: "a", Jobs: []ci.Job{
		{Name: "build", CreatedAt: at(-60), StartedAt: at(-50), CompletedAt: at(-40)},
		{Name: "skipped", Conclusion: ci.ConclusionSkipped, CreatedAt: at(-60), StartedAt: at(-50)},
		{Name: "run-level"}, // no created_at: unknown, not 0 s
	}}
	pend := ci.Run{HeadSHA: "b", PRs: []ci.PRRef{{Number: 7}}, Jobs: []ci.Job{
		{Name: "build", Status: ci.StatusQueued, CreatedAt: at(-15), Labels: []string{"oke", "linux"}},
		{Name: "test", Status: ci.StatusInProgress, CreatedAt: at(-3), StartedAt: at(-1), Labels: []string{"oke", "linux"}},
	}}
	o := Observe([]ci.Run{done}, []ci.Run{pend}, &ci.PendingInfo{QueuedRuns: 1}, at(-1440), t0, cfg)
	if o.Queued != 1 || o.Running != 1 || len(o.PRs) != 1 || o.PRs[0] != 7 {
		t.Fatalf("counts %+v", o)
	}
	if o.Overall.N != 3 || o.Recent.N != 2 || o.Recent.P90 != 900 {
		t.Fatalf("dists overall=%+v recent=%+v", o.Overall, o.Recent)
	}
	if o.Checks[0].Name != "build" || o.Checks[0].P90 != 900 || o.Checks[0].Queued != 1 {
		t.Fatalf("checks %+v", o.Checks)
	}
	if len(o.Pools) != 1 || o.Pools[0].Pool != "linux,oke" || o.Pools[0].Queued != 1 {
		t.Fatalf("pools %+v", o.Pools)
	}
	empty := Observe(nil, nil, nil, at(-1440), t0, cfg)
	if empty.Overall != nil || empty.Recent != nil || empty.PerHead != nil || empty.PendingKnown {
		t.Fatalf("no data must be nil, got %+v", empty)
	}
}

func TestManagerLogsActionsAndFailures(t *testing.T) {
	var lines []string
	logf := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	ctx := context.Background()

	f := &Fake{}
	m := manager(t, f, true, "")
	m.Log = logf
	m.Tick(ctx, obs(at(0), 13, 0, 0), at(0))
	m.Tick(ctx, obs(at(15), 13, 0, 0), at(15))
	if got := strings.Join(lines, "\n"); !strings.Contains(got, "org/app: opened ") {
		t.Fatalf("no log for opened issue: %q", got)
	}

	lines = nil
	f2 := &Fake{Err: context.DeadlineExceeded}
	m2 := manager(t, f2, true, "")
	m2.Log = logf
	m2.Tick(ctx, obs(at(0), 13, 0, 0), at(0))
	m2.Tick(ctx, obs(at(15), 13, 0, 0), at(15))
	if got := strings.Join(lines, "\n"); !strings.Contains(got, "org/app: capacity open failed: context deadline exceeded") {
		t.Fatalf("no log for failed action: %q", got)
	}

	lines = nil
	m3 := manager(t, nil, true, "")
	m3.Log = logf
	m3.Tick(ctx, obs(at(0), 13, 0, 0), at(0))
	m3.Tick(ctx, obs(at(15), 13, 0, 0), at(15))
	if got := strings.Join(lines, "\n"); !strings.Contains(got, "no token is available") {
		t.Fatalf("no log for missing token: %q", got)
	}
}
