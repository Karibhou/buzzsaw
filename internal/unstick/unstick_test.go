package unstick

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// fakeForge serves fixtures and records every call and write.
type fakeForge struct {
	base    string
	baseChk []Check
	prs     map[int]PR
	checks  map[string][]Check // by head SHA
	files   map[int][]string
	calls   int
	writes  []string
	remain  int
	fileErr error
}

func (f *fakeForge) Kind() string                                    { return "fake" }
func (f *fakeForge) BaseTip(context.Context, string) (string, error) { return f.base, f.hit() }
func (f *fakeForge) hit() error                                      { f.calls++; return nil }

func (f *fakeForge) ListOpenPRs(context.Context, string) ([]PR, error) {
	f.hit()
	var out []PR
	for _, p := range f.prs {
		p.MergeableState = "" // the list call does not know it
		out = append(out, p)
	}
	return out, nil
}
func (f *fakeForge) PRDetail(_ context.Context, n int) (PR, error) {
	f.calls++
	return f.prs[n], nil
}
func (f *fakeForge) Checks(_ context.Context, sha string) ([]Check, error) {
	f.calls++
	if sha == f.base {
		return f.baseChk, nil
	}
	return f.checks[sha], nil
}
func (f *fakeForge) Files(_ context.Context, n int) ([]string, error) {
	f.calls++
	return f.files[n], f.fileErr
}
func (f *fakeForge) UpdateBranch(_ context.Context, n int, _ string) error {
	f.writes = append(f.writes, fmt.Sprint("update-branch ", n))
	return nil
}
func (f *fakeForge) RerunFailed(_ context.Context, id int64) error {
	f.writes = append(f.writes, fmt.Sprintf("rerun %d", id))
	return nil
}
func (f *fakeForge) Merge(_ context.Context, n int, _, m string) error {
	f.writes = append(f.writes, "merge "+fmt.Sprint(n)+" "+m)
	return nil
}
func (f *fakeForge) Comment(_ context.Context, n int, _ string) error {
	f.writes = append(f.writes, "comment "+fmt.Sprint(n))
	return nil
}
func (f *fakeForge) RateRemaining() (int, bool) { return f.remain, f.remain > 0 }

func ok(names ...string) []Check {
	var out []Check
	for _, n := range names {
		out = append(out, Check{Name: n, Conclusion: CheckSuccess})
	}
	return out
}

func green() []Check { return ok("build", "test", "lint", "PR Type") }

func with(cs []Check, extra ...Check) []Check { return append(append([]Check{}, cs...), extra...) }

func pr(n int, state string) PR {
	return PR{Number: n, Title: fmt.Sprint("pr ", n), Author: "dev", HeadSHA: fmt.Sprint("sha", n), MergeableState: state,
		Updated: time.Unix(int64(n), 0)}
}

// newFixtureForge returns an empty fake forge whose base branch is green,
// Docker Build included.
func newFixtureForge() *fakeForge {
	return &fakeForge{base: "base1", prs: map[int]PR{}, checks: map[string][]Check{}, files: map[int][]string{},
		baseChk: with(green(), Check{Name: "Docker Build", Conclusion: CheckSuccess})}
}

// add registers a PR and the checks on its head.
func (f *fakeForge) add(p PR, cs []Check) { f.prs[p.Number] = p; f.checks[p.HeadSHA] = cs }

// drainFixture reproduces the PR situations from the Hive drain log.
func drainFixture() *fakeForge {
	f := newFixtureForge()
	add := f.add
	docker429 := Check{Name: "Docker Build", Conclusion: CheckFailure, RunID: 77,
		Output: "failed to copy: httpReadSeeker: toomanyrequests: You have reached your pull rate limit"}

	add(pr(24628, "clean"), with(green(), Check{Name: "tide", Conclusion: CheckPending}, Check{Name: "DCO", Conclusion: CheckFailure}))
	add(pr(24621, "clean"), with(ok("build", "test", "lint"), Check{Name: "PR Type", Conclusion: CheckFailure, Output: "no emoji in title"}))
	add(pr(24548, "dirty"), green())
	add(pr(24622, "clean"), green())
	f.files[24622] = []string{"docs/a.md", "deploy/Dockerfile"}
	add(pr(24627, "clean"), with(ok("build", "lint", "PR Type"), Check{Name: "test", Conclusion: CheckFailure, Output: "FAIL TestX"}))
	add(pr(24650, "clean"), with(ok("test", "lint", "PR Type"), docker429))
	add(pr(24651, "behind"), with(ok("test", "lint", "PR Type"), docker429))
	add(pr(24693, "clean"), with(ok("build", "test"), Check{Name: "lint", Conclusion: CheckPending}))
	p := pr(24557, "clean")
	p.Fork = true
	add(p, green())
	p = pr(24691, "clean")
	p.Bot = true
	add(p, green())
	p = pr(24515, "clean")
	p.Labels = []string{"needs-rebase"}
	add(p, green())
	for _, n := range []int{24701, 24702, 24703} { // silent infra failure, seen on several PRs at once
		add(pr(n, "clean"), with(ok("test", "lint", "PR Type"), Check{Name: "Docker Build", Conclusion: CheckFailure, RunID: int64(n)}))
	}
	return f
}

func hive(t *testing.T) *Rules {
	t.Helper()
	r, err := LoadProfile("hive")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func collect(t *testing.T, f Forge, cfg Config) Report {
	t.Helper()
	rep, err := Collect(context.Background(), f, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func byPR(rep Report) map[int]Recommendation {
	m := map[int]Recommendation{}
	for _, r := range rep.Recommendations {
		m[r.PR] = r
	}
	return m
}

func TestClassifyDrainLog(t *testing.T) {
	rep := collect(t, drainFixture(), Config{Repo: "o/r", Base: "main", Rules: hive(t)})
	got := byPR(rep)
	tests := []struct {
		pr            int
		class, action string
	}{
		{24628, ClassMergeReady, ActMerge}, // tide and DCO are ignored
		{24621, ClassOwnTrivial, ActFixTitle},
		{24548, ClassConflict, ActComment},
		{24515, ClassConflict, ActComment},
		{24622, ClassNeedsHuman, ActSkip}, // green but touches a Dockerfile
		{24627, ClassRealFailure, ActSkip},
		{24650, ClassInfraStale, ActRerunFailed},
		{24651, ClassInfraStale, ActUpdateBranch}, // behind: take the fix from base
		{24693, ClassPending, ActSkip},
		{24557, ClassNeedsHuman, ActSkip}, // fork
		{24691, ClassNeedsHuman, ActSkip}, // bot
		{24701, ClassInfraStale, ActRerunFailed},
	}
	for _, tc := range tests {
		r, ok := got[tc.pr]
		if !ok {
			t.Fatalf("PR %d missing", tc.pr)
		}
		if r.Class != tc.class || r.RecommendedAction != tc.action {
			t.Errorf("PR %d: got %s/%s (%s), want %s/%s", tc.pr, r.Class, r.RecommendedAction, r.Reason, tc.class, tc.action)
		}
	}
	e := got[24650].Evidence
	if len(e.Checks) != 1 || e.Checks[0].BaseConclusion != CheckSuccess || e.Base.SHA != "base1" || e.Rule != "docker-hub-pull" {
		t.Errorf("infra evidence incomplete: %+v", e)
	}
	if n := got[24701].Evidence.Checks[0].FailingOnPRs; n != 5 {
		t.Errorf("corroboration count = %d, want 5", n)
	}
	if rep.Summary.MergeReady != 1 || rep.Summary.Unlockable < 5 || rep.Summary.EstimateLabel != "estimate" {
		t.Errorf("summary = %+v", rep.Summary)
	}
}

func TestBaseRedIsBaseBroken(t *testing.T) {
	f := drainFixture()
	f.baseChk = with(ok("test", "lint", "PR Type"), Check{Name: "Docker Build", Conclusion: CheckFailure})
	got := byPR(collect(t, f, Config{Repo: "o/r", Rules: hive(t)}))
	if got[24650].Class != ClassBaseBroken || got[24650].RecommendedAction != ActSkip {
		t.Errorf("got %+v", got[24650])
	}
}

func TestPlanPacing(t *testing.T) {
	var recs []Recommendation
	for i := 1; i <= 7; i++ {
		recs = append(recs, Recommendation{PR: i, RecommendedAction: ActMerge})
	}
	recs = append(recs, Recommendation{PR: 20, RecommendedAction: ActUpdateBranch}, Recommendation{PR: 21, RecommendedAction: ActRerunFailed},
		Recommendation{PR: 22, RecommendedAction: ActSkip})
	p := BuildPlan(recs, 5, 9*time.Minute)
	if len(p.Steps) != 2 || len(p.Steps[0].Actions) != 5 || len(p.Steps[1].Actions) != 4 {
		t.Fatalf("steps = %+v", p.Steps)
	}
	if p.Steps[1].OffsetSeconds != 540 || p.Steps[1].Actions[2].Action != ActRerunFailed || p.Steps[1].Actions[3].Action != ActUpdateBranch {
		t.Errorf("order or offset wrong: %+v", p.Steps[1])
	}
}

func TestBudgetAndCache(t *testing.T) {
	f := drainFixture()
	rep := collect(t, f, Config{Repo: "o/r", Rules: hive(t), Budget: 5})
	if rep.Budget.Used != 5 || rep.Budget.Stopped == "" {
		t.Errorf("budget = %+v", rep.Budget)
	}
	var unknown int
	for _, r := range rep.Recommendations {
		if r.Class == ClassUnknown {
			unknown++
		}
	}
	if unknown == 0 {
		t.Error("PRs past the budget should be unknown, not silently classified")
	}
	if rep.Unread != unknown || rep.UnreadCause != ErrBudget.Error() {
		t.Errorf("unread = %d cause %q, want %d and the budget error", rep.Unread, rep.UnreadCause, unknown)
	}

	f = drainFixture()
	cache := &MemCache{}
	cfg := Config{Repo: "o/r", Rules: hive(t), Cache: cache}
	collect(t, f, cfg)
	first := f.calls
	rep = collect(t, f, cfg)
	if second := f.calls - first; second >= first || rep.Budget.CacheHits == 0 {
		t.Errorf("cache reuse: first=%d second=%d hits=%d", first, second, rep.Budget.CacheHits)
	}

	f = drainFixture()
	f.remain = 50 // below the default floor of 100
	if _, err := Collect(context.Background(), f, Config{Repo: "o/r", Rules: hive(t)}); !errors.Is(err, ErrRateFloor) {
		t.Errorf("rate floor should stop the run, got %v", err)
	}
}

// TestRerunToGreenIsSeen covers a re-run that turns a failed check green on the
// same SHA: the next round must classify from the new result, on a PR head and
// on the base tip, also when an earlier version left the failure in the cache.
func TestRerunToGreenIsSeen(t *testing.T) {
	const num = 24650 // red on Docker Build only
	head := pr(num, "").HeadSHA
	dockerRed := with(green(), Check{Name: "Docker Build", Conclusion: CheckFailure})
	dockerGreen := with(green(), Check{Name: "Docker Build", Conclusion: CheckSuccess})
	tests := []struct {
		name          string
		setup         func(*fakeForge, *MemCache)
		before, after string
		rerun         func(*fakeForge)
	}{
		{
			name:   "PR head",
			setup:  func(*fakeForge, *MemCache) {},
			before: ClassInfraStale,
			rerun:  func(f *fakeForge) { f.checks[head] = dockerGreen },
			after:  ClassMergeReady,
		},
		{
			name:   "base tip",
			setup:  func(f *fakeForge, _ *MemCache) { f.baseChk = dockerRed },
			before: ClassBaseBroken,
			rerun:  func(f *fakeForge) { f.baseChk = dockerGreen },
			after:  ClassInfraStale,
		},
		{
			name: "failure cached by an earlier version",
			setup: func(f *fakeForge, c *MemCache) {
				c.Save("unstick/checks/o/r/"+head, f.checks[head])
				f.checks[head] = dockerGreen
			},
			before: ClassMergeReady,
			rerun:  func(*fakeForge) {},
			after:  ClassMergeReady,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, cache := drainFixture(), &MemCache{}
			tc.setup(f, cache)
			cfg := Config{Repo: "o/r", Rules: hive(t), Cache: cache}
			expect := func(round, want string) {
				t.Helper()
				if got := byPR(collect(t, f, cfg))[num]; got.Class != want {
					t.Errorf("%s the re-run: got %s (%s), want %s", round, got.Class, got.Reason, want)
				}
			}
			expect("before", tc.before)
			tc.rerun(f)
			expect("after", tc.after)
		})
	}
}

func TestApplyGuards(t *testing.T) {
	f := drainFixture()
	cfg := Config{Repo: "o/r", Rules: hive(t), MaxPerInterval: 10, OwnerAck: "hive"}
	rep := collect(t, f, cfg)
	if len(f.writes) != 0 {
		t.Fatalf("collect wrote: %v", f.writes)
	}
	if err := Apply(context.Background(), f, cfg, &rep); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"merge 24628 squash": true, "rerun 77": true, "update-branch 24651": true}
	for _, w := range f.writes {
		delete(want, w)
	}
	if len(want) != 0 {
		t.Errorf("missing writes %v in %v", want, f.writes)
	}
	for _, w := range f.writes {
		if w == "comment 24548" || w == "merge 24622" {
			t.Errorf("unallowed or held action executed: %s", w)
		}
	}

	// A head that moved after the recommendation must not be merged.
	f = drainFixture()
	rep = collect(t, f, cfg)
	f.checks["sha24628"] = with(ok("build", "test", "lint"), Check{Name: "test", Conclusion: CheckFailure})
	f.writes = nil
	if err := Apply(context.Background(), f, cfg, &rep); err != nil {
		t.Fatal(err)
	}
	for _, w := range f.writes {
		if w == "merge 24628 squash" {
			t.Error("merged a PR that is no longer green")
		}
	}

	// Empty allowlist: nothing runs.
	f = drainFixture()
	cfg.Rules = hive(t)
	cfg.Rules.Apply.AllowedActions = nil
	rep = collect(t, f, cfg)
	Apply(context.Background(), f, cfg, &rep)
	if len(f.writes) != 0 {
		t.Errorf("empty allowlist still wrote %v", f.writes)
	}
}

func TestKillSwitch(t *testing.T) {
	t.Setenv(DisableEnv, "1")
	f := drainFixture()
	cfg := Config{Repo: "o/r", Rules: hive(t), OwnerAck: "hive"}
	rep := collect(t, f, cfg)
	if err := Apply(context.Background(), f, cfg, &rep); !errors.Is(err, ErrKilled) || len(f.writes) != 0 {
		t.Errorf("err=%v writes=%v", err, f.writes)
	}
}

// The hive profile names hive as the governor of red and merge management:
// the dry run reports what hive owns, and --apply refuses until the operator
// acknowledges hive by name.
func TestOwnershipGuard(t *testing.T) {
	t.Setenv(OwnerAckEnv, "")
	f := drainFixture()
	cfg := Config{Repo: "o/r", Rules: hive(t), MaxPerInterval: 10}
	rep := collect(t, f, cfg)
	if rep.Ownership != (Ownership{Governor: "hive", ReportOnly: true}) {
		t.Errorf("ownership = %+v, want hive report-only", rep.Ownership)
	}
	recs := byPR(rep)
	if recs[24628].Owner != "hive" || recs[24628].Class != ClassMergeReady {
		t.Errorf("merge-ready PR not marked governor-owned: %+v", recs[24628])
	}
	if recs[24548].Owner != "" {
		t.Errorf("non-executable action marked owned: %+v", recs[24548])
	}
	if rep.Summary.GovernorOwned == 0 || rep.Summary.GovernorOwned != rep.Summary.Actions[ActMerge]+rep.Summary.Actions[ActRerunFailed]+rep.Summary.Actions[ActUpdateBranch] {
		t.Errorf("governor_owned = %d, actions %v", rep.Summary.GovernorOwned, rep.Summary.Actions)
	}

	cases := []struct {
		name    string
		ack     string
		env     string
		wantErr bool
	}{
		{name: "no acknowledgement", wantErr: true},
		{name: "wrong governor", ack: "buzzsaw", wantErr: true},
		{name: "acknowledged by flag", ack: "hive"},
		{name: "acknowledged by env", env: "hive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(OwnerAckEnv, tc.env)
			f := drainFixture()
			c := cfg
			c.OwnerAck = tc.ack
			rep := collect(t, f, c)
			err := Apply(context.Background(), f, c, &rep)
			if tc.wantErr {
				if !errors.Is(err, ErrOwnership) || len(f.writes) != 0 || rep.Mode != ModeDryRun {
					t.Fatalf("err=%v writes=%v mode=%s, want ownership refusal", err, f.writes, rep.Mode)
				}
				return
			}
			if err != nil || len(f.writes) == 0 || !rep.Ownership.Acknowledged || rep.Ownership.ReportOnly {
				t.Fatalf("err=%v writes=%v ownership=%+v", err, f.writes, rep.Ownership)
			}
		})
	}

	// ApplyAction (the loop's path) refuses one action the same way.
	f = drainFixture()
	rep = collect(t, f, cfg)
	res := ApplyAction(context.Background(), f, cfg, rep.Base, recs[24628], PlanAction{PR: 24628, Action: ActMerge})
	if res.Status != StatusSkipped || len(f.writes) != 0 {
		t.Errorf("ApplyAction = %+v writes=%v, want skipped", res, f.writes)
	}

	// A profile without a governor needs no acknowledgement.
	plain, err := LoadProfile("default")
	if err != nil {
		t.Fatal(err)
	}
	if plain.Ownership.External() || !plain.Ownership.Acknowledged("") {
		t.Errorf("default profile has an owner: %+v", plain.Ownership)
	}
	if rep := collect(t, drainFixture(), Config{Repo: "o/r", Rules: plain}); rep.Ownership.ReportOnly || rep.Summary.GovernorOwned != 0 {
		t.Errorf("default profile report-only: %+v owned=%d", rep.Ownership, rep.Summary.GovernorOwned)
	}
}

func TestParseRulesRejectsTypos(t *testing.T) {
	bad := map[string]string{
		"unknown key":    "version: 1\nignore_check: [a]\n",
		"bad class":      "version: 1\ncheck_rules:\n  - {id: x, class: nope, action: skip}\n",
		"bad action":     "version: 1\ncheck_rules:\n  - {id: x, class: infra-stale, action: nuke}\n",
		"bad regex":      "version: 1\nignore_checks: ['(']\n",
		"bad version":    "version: 2\n",
		"bad base":       "version: 1\ncheck_rules:\n  - {id: x, class: infra-stale, action: skip, base: blue}\n",
		"bad allowlist":  "version: 1\napply: {allowed_actions: [format-disk]}\n",
		"bad confidence": "version: 1\ncheck_rules:\n  - {id: x, class: infra-stale, action: skip, confidence: 2}\n",
	}
	for name, y := range bad {
		if _, err := ParseRules([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, p := range ProfileNames() {
		if _, err := LoadProfile(p); err != nil {
			t.Errorf("profile %s: %v", p, err)
		}
	}
}

func TestMixedInfraAndRealFailures(t *testing.T) {
	r := hive(t)
	in := Input{PR: PR{Number: 1, HeadSHA: "h"}, Base: BaseRef{Branch: "v6"},
		BaseChecks: map[string]string{"docker (hub)": CheckSuccess, "test (rest 1/4)": CheckSuccess, "coverage": CheckSuccess},
		FailingPRs: map[string]int{"docker (hub)": 5, "test (rest 1/4)": 16, "coverage": 1},
		Checks:     []Check{ok("lint")[0], {Name: "docker (hub)", Conclusion: CheckFailure}, {Name: "test (rest 1/4)", Conclusion: CheckFailure}}}

	// Shared shard plus a registry failure: nothing here is the author's fault.
	got := r.Classify(in)
	if got.Class != ClassBaseBroken || got.RecommendedAction != ActSkip {
		t.Errorf("widespread shard: %+v", got)
	}
	if len(got.Evidence.FailureMix[ClassInfraStale]) != 1 || len(got.Evidence.FailureMix[ClassBaseBroken]) != 1 {
		t.Errorf("mix %v", got.Evidence.FailureMix)
	}

	// A failure unique to this PR still wins and is reported next to the infra ones.
	in.Checks = append(in.Checks, Check{Name: "coverage", Conclusion: CheckFailure})
	got = r.Classify(in)
	if got.Class != ClassRealFailure || len(got.Evidence.FailureMix) != 3 {
		t.Errorf("real failure: %s %v", got.Class, got.Evidence.FailureMix)
	}
}

// A failed changed-files read leaves the PR unclassified, so it counts as
// unread although the run itself succeeds.
func TestFailedFilesReadCountsAsUnread(t *testing.T) {
	f := drainFixture()
	if rep := collect(t, f, Config{Repo: "o/r", Rules: hive(t)}); rep.Unread != 0 {
		t.Fatalf("a complete run reported %d unread PRs: %s", rep.Unread, rep.UnreadCause)
	}
	f = drainFixture()
	f.fileErr = errors.New("403 forbidden")
	rep := collect(t, f, Config{Repo: "o/r", Rules: hive(t)})
	if rep.Unread == 0 || rep.UnreadCause != "403 forbidden" {
		t.Errorf("unread = %d cause %q, want the failed files read counted", rep.Unread, rep.UnreadCause)
	}
}
