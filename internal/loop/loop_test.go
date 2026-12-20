package loop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

const (
	queueLabel  = "queue"
	failedLabel = "queue/failed"
	baseSHA     = "base0"
)

var t0 = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

// fakeHost is an in-memory forge that records every write.
type fakeHost struct {
	prs    map[int]unstick.PR
	checks map[string][]unstick.Check // by head SHA
	base   []unstick.Check
	writes []string
	// fail makes a write kind return an error instead of recording it,
	// keyed by "comment" or "remove:<label>".
	fail map[string]error
}

func (f *fakeHost) Kind() string                                    { return "fake" }
func (f *fakeHost) BaseTip(context.Context, string) (string, error) { return baseSHA, nil }
func (f *fakeHost) ListOpenPRs(context.Context, string) ([]unstick.PR, error) {
	var out []unstick.PR
	for _, p := range f.prs {
		p.MergeableState = ""
		out = append(out, p)
	}
	return out, nil
}
func (f *fakeHost) PRDetail(_ context.Context, n int) (unstick.PR, error) { return f.prs[n], nil }
func (f *fakeHost) Checks(_ context.Context, sha string) ([]unstick.Check, error) {
	if sha == baseSHA {
		return f.base, nil
	}
	return f.checks[sha], nil
}
func (f *fakeHost) Files(context.Context, int) ([]string, error) { return nil, nil }
func (f *fakeHost) rec(format string, a ...any) error {
	f.writes = append(f.writes, fmt.Sprintf(format, a...))
	return nil
}
func (f *fakeHost) UpdateBranch(_ context.Context, n int, head string) error {
	return f.rec("update-branch %d at %s", n, head)
}
func (f *fakeHost) RerunFailed(_ context.Context, id int64) error     { return f.rec("rerun %d", id) }
func (f *fakeHost) Merge(_ context.Context, n int, _, _ string) error { return f.rec("merge %d", n) }
func (f *fakeHost) Comment(_ context.Context, n int, _ string) error {
	if err := f.fail["comment"]; err != nil {
		return err
	}
	return f.rec("comment %d", n)
}
func (f *fakeHost) AddLabel(_ context.Context, n int, l string) error {
	p := f.prs[n]
	p.Labels = append(append([]string{}, p.Labels...), l)
	f.prs[n] = p
	return f.rec("+%s %d", l, n)
}
func (f *fakeHost) RemoveLabel(_ context.Context, n int, l string) error {
	if err := f.fail["remove:"+l]; err != nil {
		return err
	}
	p := f.prs[n]
	p.Labels = slices.DeleteFunc(slices.Clone(p.Labels), func(x string) bool { return x == l })
	f.prs[n] = p
	return f.rec("-%s %d", l, n)
}

func ok(names ...string) []unstick.Check {
	var out []unstick.Check
	for _, n := range names {
		out = append(out, unstick.Check{Name: n, Conclusion: unstick.CheckSuccess})
	}
	return out
}

func green() []unstick.Check { return ok("build", "test", "lint", "PR Type") }

func newHost() *fakeHost {
	return &fakeHost{prs: map[int]unstick.PR{}, checks: map[string][]unstick.Check{}, base: ok("build", "test", "lint", "PR Type", "Docker Build")}
}

// add registers an open PR at head with the given labels and checks.
func (f *fakeHost) add(n int, head string, cs []unstick.Check, labels ...string) {
	f.prs[n] = unstick.PR{Number: n, Title: fmt.Sprint("PR ", n), Author: "dev", HeadSHA: head, Labels: labels, MergeableState: "clean"}
	f.checks[head] = cs
}

func testCfg(t *testing.T, now *time.Time) Config {
	rules, err := unstick.Resolve("hive", "")
	if err != nil {
		t.Fatal(err)
	}
	return Config{Repo: "o/r", Base: "main", Rules: rules, MaxReadmits: 2, Cooldown: 30 * time.Minute,
		Unstick: unstick.Config{MaxPerInterval: 6, Interval: time.Minute, Cache: unstick.NopCache{}, OwnerAck: rules.Ownership.Governor},
		Now:     func() time.Time { return *now }}
}

// openPR is a setup that adds PR 1 with all checks green and the given labels.
func openPR(labels ...string) func(*fakeHost, *State) {
	return func(h *fakeHost, _ *State) { h.add(1, "h1", green(), labels...) }
}

// ejected adds PR 1 at head, ejected at ejectHead the given time before t0.
func ejected(h *fakeHost, st *State, head, ejectHead string, ago time.Duration, cs ...unstick.Check) {
	if cs == nil {
		cs = green()
	}
	h.add(1, head, cs, failedLabel)
	st.pr(1).EjectHead, st.pr(1).EjectAt = ejectHead, t0.Add(ago)
}

func routeOf(rep Report, n int) Route {
	for _, r := range rep.Routes {
		if r.PR == n {
			return r
		}
	}
	return Route{}
}

// step runs one collect plus apply pass, as the CLI does.
func step(t *testing.T, h *fakeHost, cfg Config, st *State) Report {
	t.Helper()
	rep, err := Collect(context.Background(), h, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(context.Background(), h, cfg, &rep, st); err != nil {
		t.Fatal(err)
	}
	return rep
}

var readmitWrites = []string{"+queue 1", "-queue/failed 1", "-buzzsaw/needs-author 1", "comment 1"}

func TestRouting(t *testing.T) {
	infra := append(green()[:3:3], unstick.Check{Name: "Docker Build", Conclusion: unstick.CheckFailure, RunID: 7,
		Output: "failed to copy: toomanyrequests"})
	realFail := append(green()[:3:3], unstick.Check{Name: "e2e", Conclusion: unstick.CheckFailure, Output: "assertion failed"})
	tests := []struct {
		name       string
		setup      func(h *fakeHost, st *State)
		pr         int
		dir, act   string
		source     string
		wantWrites []string
	}{
		{"ready PR goes to the queue", openPR(),
			1, DirToQueue, ActAdmit, "ready", []string{"+queue 1"}},
		{"already queued stays with the queue", openPR(queueLabel),
			1, DirInQueue, ActSkip, "", nil},
		{"new ejection is observed, nothing written", openPR(failedLabel),
			1, DirToUnstick, ActObserve, "new-ejection", nil},
		{"real failure gets a diagnosis and needs-author", func(h *fakeHost, st *State) { ejected(h, st, "h1", "h1", 0, realFail...) },
			1, DirToUnstick, ActComment, unstick.ClassRealFailure, []string{"comment 1", "+buzzsaw/needs-author 1"}},
		{"infra flake is re-run", func(h *fakeHost, st *State) { ejected(h, st, "h1", "h1", 0, infra...) },
			1, DirToUnstick, ActRerunFailed, "infra", []string{"rerun 7"}},
		{"diagnosis is posted once per head", func(h *fakeHost, st *State) {
			ejected(h, st, "h1", "h1", 0, realFail...)
			st.pr(1).Commented = unstick.ClassRealFailure + "@h1"
		}, 1, DirToUnstick, ActWait, unstick.ClassRealFailure, nil},
		{"max re-admits parks the PR", func(h *fakeHost, st *State) {
			h.add(1, "h1", green(), failedLabel)
			st.pr(1).EjectHead, st.pr(1).EjectAt, st.pr(1).Readmits = "h1", t0.Add(-time.Hour), 2
		}, 1, DirToUnstick, ActPark, "green-alone", []string{"+buzzsaw/loop-parked 1", "comment 1"}},
		{"parked PR is left alone", func(h *fakeHost, st *State) {
			h.add(1, "h1", green(), failedLabel, ParkedLabel)
			st.pr(1).EjectHead = "h1"
		}, 1, DirToUnstick, ActSkip, "", nil},
		{"infra flake on an open PR is re-run, not queued", func(h *fakeHost, _ *State) { h.add(1, "h1", infra) },
			1, DirUnstick, ActRerunFailed, "infra", []string{"rerun 7"}},
		{"hold label is respected", openPR("hold"),
			1, DirUnstick, ActSkip, "", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now, h, st := t0, newHost(), NewState()
			tc.setup(h, st)
			rep := step(t, h, testCfg(t, &now), st)
			r := routeOf(rep, tc.pr)
			if r.Direction != tc.dir || r.Action != tc.act || r.Source != tc.source {
				t.Fatalf("route = %s/%s/%s, want %s/%s/%s (%s)", r.Direction, r.Action, r.Source, tc.dir, tc.act, tc.source, r.Reason)
			}
			if fmt.Sprint(h.writes) != fmt.Sprint(tc.wantWrites) {
				t.Fatalf("writes = %v, want %v", h.writes, tc.wantWrites)
			}
		})
	}
}

func TestDryRunNeverWrites(t *testing.T) {
	now, h := t0, newHost()
	h.add(1, "h1", green())
	h.add(2, "h2", green(), failedLabel)
	st := NewState()
	rep, err := Collect(context.Background(), h, testCfg(t, &now), st.Clone())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Mode != unstick.ModeDryRun || len(h.writes) != 0 || len(rep.Applied) != 0 || len(st.PRs) != 0 {
		t.Fatalf("dry run changed something: mode=%s writes=%v state=%v", rep.Mode, h.writes, st.PRs)
	}
	if rep.Summary.Admit != 1 || rep.Summary.ToUnstick != 1 {
		t.Fatalf("summary = %+v", rep.Summary)
	}
}

func TestKillSwitchAndAllowlist(t *testing.T) {
	now, h := t0, newHost()
	h.add(1, "h1", green())
	cfg := testCfg(t, &now)
	cfg.Allow = []string{ActComment}
	rep := step(t, h, cfg, NewState())
	if len(h.writes) != 0 || rep.Applied[0].Status != unstick.StatusSkipped {
		t.Fatalf("allowlist did not hold: %v %+v", h.writes, rep.Applied)
	}
	t.Setenv(DisableEnv, "1")
	cfg.Allow = nil
	rep, err := Collect(context.Background(), h, cfg, NewState())
	if err != nil || !rep.Killed {
		t.Fatalf("killed = %v, err = %v", rep.Killed, err)
	}
	if err := Apply(context.Background(), h, cfg, &rep, NewState()); err != ErrKilled || len(h.writes) != 0 {
		t.Fatalf("kill switch let a write through: %v %v", err, h.writes)
	}
}

func TestPacing(t *testing.T) {
	now, h := t0, newHost()
	for n := 1; n <= 5; n++ {
		h.add(n, fmt.Sprint("h", n), green())
	}
	cfg := testCfg(t, &now)
	cfg.Unstick.MaxPerInterval = 2
	rep := step(t, h, cfg, NewState())
	if len(rep.Plan.Steps) != 3 || len(h.writes) != 2 {
		t.Fatalf("steps = %d, writes = %v", len(rep.Plan.Steps), h.writes)
	}
}

// TestNoPingPong drives a PR the queue keeps ejecting. The loop must re-admit
// it exactly MaxReadmits times, then park it and never touch it again.
func TestNoPingPong(t *testing.T) {
	now, h, st := t0, newHost(), NewState()
	cfg := testCfg(t, &now)
	h.add(1, "h1", green(), failedLabel)
	readmits := 0
	for round := 0; round < 12; round++ {
		before := len(h.writes)
		rep := step(t, h, cfg, st)
		if routeOf(rep, 1).Action == ActReadmit {
			readmits++
			// The queue ejects it again.
			h.RemoveLabel(context.Background(), 1, queueLabel)
			h.AddLabel(context.Background(), 1, failedLabel)
		}
		if st.pr(1).Parked && len(h.writes) > before+2 && routeOf(rep, 1).Action != ActPark {
			t.Fatalf("wrote after parking: %v", h.writes[before:])
		}
		now = now.Add(cfg.Cooldown + time.Minute)
	}
	if readmits != cfg.MaxReadmits || !st.pr(1).Parked || !slices.Contains(h.writes, "+buzzsaw/loop-parked 1") {
		t.Fatalf("readmits = %d, parked = %v, writes = %v", readmits, st.pr(1).Parked, h.writes)
	}
	// A human removes the parked label: the counter resets.
	h.RemoveLabel(context.Background(), 1, ParkedLabel)
	rep := step(t, h, cfg, st)
	if r := routeOf(rep, 1); r.Readmits != 0 || r.Parked {
		t.Fatalf("not released: %+v", r)
	}
}

func TestStateRoundTrip(t *testing.T) {
	path := t.TempDir() + "/state.json"
	st := NewState()
	st.pr(7).Readmits, st.pr(7).EjectHead = 2, "abc"
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(path)
	if err != nil || got.PRs[7].Readmits != 2 || got.PRs[7].EjectHead != "abc" {
		t.Fatalf("%v %+v", err, got)
	}
	if missing, err := LoadState(path + ".none"); err != nil || len(missing.PRs) != 0 {
		t.Fatalf("missing file: %v %+v", err, missing)
	}
}

// TestReadmitGuards covers when an ejected PR that is green again may come back.
func TestReadmitGuards(t *testing.T) {
	tests := []struct {
		name, head, action, source string
		ago                        time.Duration
	}{
		{"same head after cool-down", "h1", ActReadmit, "green-alone", -time.Hour},
		{"same head inside cool-down", "h1", ActWait, "green-alone", -time.Minute},
		{"author fix skips the cool-down", "h2", ActReadmit, "fixed", -time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now, h, st := t0, newHost(), NewState()
			ejected(h, st, tc.head, "h1", tc.ago)
			r := routeOf(step(t, h, testCfg(t, &now), st), 1)
			if r.Action != tc.action || r.Source != tc.source || (tc.action == ActWait) != (r.NotBefore != nil) {
				t.Fatalf("route = %+v", r)
			}
			if tc.action == ActReadmit && fmt.Sprint(h.writes) != fmt.Sprint(readmitWrites) || tc.action == ActWait && len(h.writes) != 0 {
				t.Fatalf("writes = %v", h.writes)
			}
		})
	}
}

// TestReadmitSideEffectFailures checks that a failed needs-author removal or
// re-admit comment is recorded as a warning and logged instead of discarded,
// while the primary re-admission still reports applied.
func TestReadmitSideEffectFailures(t *testing.T) {
	tests := []struct {
		name         string
		fail         map[string]error
		wantWarnings []string
		wantWrites   []string
	}{
		{"needs-author removal fails",
			map[string]error{"remove:" + NeedsAuthorLabel: errors.New("label forbidden")},
			[]string{"removing " + NeedsAuthorLabel + " label: label forbidden"},
			[]string{"+queue 1", "-" + failedLabel + " 1", "comment 1"}},
		{"re-admit comment fails",
			map[string]error{"comment": errors.New("rate limited")},
			[]string{"posting re-admit comment: rate limited"},
			[]string{"+queue 1", "-" + failedLabel + " 1", "-" + NeedsAuthorLabel + " 1"}},
		{"both side effects fail",
			map[string]error{"remove:" + NeedsAuthorLabel: errors.New("label forbidden"), "comment": errors.New("rate limited")},
			[]string{"removing " + NeedsAuthorLabel + " label: label forbidden", "posting re-admit comment: rate limited"},
			[]string{"+queue 1", "-" + failedLabel + " 1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now, h, st := t0, newHost(), NewState()
			h.fail = tc.fail
			ejected(h, st, "h1", "h1", -time.Hour) // green again, past the cool-down
			var logbuf bytes.Buffer
			cfg := testCfg(t, &now)
			cfg.Log = log.New(&logbuf, "", 0)
			res := step(t, h, cfg, st).Applied[0]
			if res.Action != ActReadmit || res.Status != unstick.StatusApplied {
				t.Fatalf("result = %s/%s, want readmit/applied (%+v)", res.Action, res.Status, res)
			}
			if fmt.Sprint(res.Warnings) != fmt.Sprint(tc.wantWarnings) {
				t.Fatalf("warnings = %v, want %v", res.Warnings, tc.wantWarnings)
			}
			if fmt.Sprint(h.writes) != fmt.Sprint(tc.wantWrites) {
				t.Fatalf("writes = %v, want %v", h.writes, tc.wantWrites)
			}
			for _, w := range tc.wantWarnings {
				if line := "pr 1 readmit: " + w; !strings.Contains(logbuf.String(), line) {
					t.Fatalf("log %q does not contain %q", logbuf.String(), line)
				}
			}
		})
	}
}

// TestLedger checks that applied unstick actions are appended and a dry run
// leaves the ledger alone.
func TestLedger(t *testing.T) {
	now, h, st := t0, newHost(), NewState()
	h.add(1, "h1", append(green()[:3:3], unstick.Check{Name: "Docker Build", Conclusion: unstick.CheckFailure, RunID: 7,
		Output: "failed to copy: toomanyrequests"}))
	cfg := testCfg(t, &now)
	step(t, h, cfg, st)
	want := []LedgerEntry{{PR: 1, Action: ActRerunFailed, Head: "h1", At: t0}}
	if fmt.Sprint(st.Ledger) != fmt.Sprint(want) || fmt.Sprint(st.Clone().Ledger) != fmt.Sprint(want) {
		t.Fatalf("ledger = %+v", st.Ledger)
	}
	if rep2, _ := Collect(context.Background(), h, cfg, st); fmt.Sprint(rep2.Ledger) != fmt.Sprint(want) {
		t.Fatalf("report ledger = %+v", rep2.Ledger)
	}
}

func TestBranchUpdateHeldWhileReviewed(t *testing.T) {
	rec := unstick.Recommendation{PR: 1, RecommendedAction: ActUpdateBranch}
	rec.Evidence.HeadSHA = "h1"
	for _, tc := range []struct {
		name    string
		entry   *review.Entry
		wantAct string
	}{
		{"no review activity updates the branch", nil, ActUpdateBranch},
		{"reviewed head is not superseded", &review.Entry{Number: 1, HeadSHA: "h1", State: review.Ready}, ActWait},
		{"review in flight is not superseded", &review.Entry{Number: 1, HeadSHA: "h1", State: review.Pending, WaitingSince: t0}, ActWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decider{cfg: Config{Cooldown: time.Minute}, st: NewState(), now: t0, review: &review.Report{}}
			if tc.entry != nil {
				d.review.Entries = []review.Entry{*tc.entry}
			}
			rt := Route{PR: 1}
			d.touch(&rt, rec, d.st.pr(1))
			if rt.Action != tc.wantAct {
				t.Fatalf("action %s (%s), want %s", rt.Action, rt.Reason, tc.wantAct)
			}
		})
	}
}

type fakeGate struct {
	rep review.Report
	err error
}

func (g fakeGate) Report(context.Context) (review.Report, error) { return g.rep, g.err }

func TestReviewGateStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		gate       review.Gate
		wantStatus string
		wantErr    string
	}{
		{"no gate configured", nil, ReviewGateNone, ""},
		{"gate read", fakeGate{}, ReviewGateOK, ""},
		{"gate unreadable", fakeGate{err: errors.New("hive: 401")}, ReviewGateError, "hive: 401"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, h, st := t0, newHost(), NewState()
			h.add(1, "h1", green())
			cfg := testCfg(t, &now)
			cfg.Review = tc.gate
			rep, err := Collect(context.Background(), h, cfg, st)
			if err != nil {
				t.Fatal(err)
			}
			if rep.ReviewGate != tc.wantStatus {
				t.Errorf("review gate status %q, want %q", rep.ReviewGate, tc.wantStatus)
			}
			if rep.ReviewGateError != tc.wantErr {
				t.Errorf("review gate error %q, want %q", rep.ReviewGateError, tc.wantErr)
			}
		})
	}
}
