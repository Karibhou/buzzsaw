package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
)

// The forge token must never default into a Tekton trigger: Tekton sends it
// as a bearer token to the EventListener URL, which is not the forge and may
// not even be HTTPS. Only github-actions and gitlab, which call the forge
// API, keep the forge-token default; a tekton trigger needs an explicit
// -trigger-token-env.
func TestOpenTriggerTokenDefault(t *testing.T) {
	const forgeToken = "forge-secret"
	t.Setenv(forges.DefaultTokenEnv(forges.GitHub), forgeToken)
	t.Setenv("TEKTON_TOKEN", "tekton-secret")
	t.Setenv(forges.URLEnv, "https://ghe.example.com/api/v3")

	cases := []struct {
		name        string
		q           queueFlags
		wantTok     string
		wantBaseURL string
	}{
		{
			name:    "tekton never takes the forge token",
			q:       queueFlags{forgeName: forges.GitHub, trigger: citrigger.KindTekton, triggerURL: "http://listener.example"},
			wantTok: "",
		},
		{
			name: "tekton takes an explicit trigger token",
			q: queueFlags{forgeName: forges.GitHub, trigger: citrigger.KindTekton,
				triggerURL: "http://listener.example", triggerTokenEnv: "TEKTON_TOKEN"},
			wantTok: "tekton-secret",
		},
		{
			name: "github-actions keeps the forge-token default",
			q: queueFlags{forgeName: forges.GitHub, trigger: citrigger.KindGitHubActions,
				repo: "org/r", triggerWorkflow: "ci.yml"},
			wantTok: forgeToken,
		},
		{
			// The trigger must call the resolved forge URL, the host its
			// token was resolved for, not just the raw --api-url flag.
			name: "github-actions dispatches to the resolved forge URL",
			q: queueFlags{forgeName: forges.GitHub, trigger: citrigger.KindGitHubActions,
				repo: "org/r", triggerWorkflow: "ci.yml"},
			wantTok:     forgeToken,
			wantBaseURL: "https://ghe.example.com/api/v3",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trig, err := tc.q.openTrigger()
			if err != nil {
				t.Fatal(err)
			}
			var got, base string
			switch v := trig.(type) {
			case citrigger.Tekton:
				got = v.Token
			case citrigger.GitHubActions:
				got, base = v.Token, v.BaseURL
			default:
				t.Fatalf("openTrigger built %T, want Tekton or GitHubActions", trig)
			}
			if got != tc.wantTok {
				t.Fatalf("trigger token = %q, want %q", got, tc.wantTok)
			}
			if tc.wantBaseURL != "" && base != tc.wantBaseURL {
				t.Fatalf("trigger API URL = %q, want %q", base, tc.wantBaseURL)
			}
		})
	}
}

// parseQueueFlags builds the flag set the run command uses, so queueConfig can
// see which flags the user set explicitly.
func parseQueueFlags(t *testing.T, args ...string) (*flag.FlagSet, *queueFlags) {
	t.Helper()
	fs := flag.NewFlagSet("queue run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var qf queueFlags
	qf.register(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	qf.noteSetFlags(fs)
	return fs, &qf
}

func TestQueueConfigLanes(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		wantLanes int
		wantB     int
		wantD     int
		wantTier  bool
	}{
		{name: "no tier, no lanes", wantLanes: 1, wantB: 6, wantD: 5},
		{name: "lanes flag", args: []string{"-lanes", "4"}, wantLanes: 4, wantB: 6, wantD: 5},
		{name: "tier 250k", args: []string{"-tier", "250k"}, wantLanes: 1, wantB: 6, wantD: 5, wantTier: true},
		{name: "tier 1m", args: []string{"-tier", "1m"}, wantLanes: 1, wantB: 8, wantD: 11, wantTier: true},
		{name: "tier 1m-lanes", args: []string{"-tier", "1m-lanes"}, wantLanes: 4, wantB: 6, wantD: 5, wantTier: true},
		{name: "tier 5m", args: []string{"-tier", "5m"}, wantLanes: 20, wantB: 6, wantD: 5, wantTier: true},
		{name: "lanes overrides tier", args: []string{"-tier", "5m", "-lanes", "3"}, wantLanes: 3, wantB: 6, wantD: 5, wantTier: true},
		{name: "batch and depth override tier", args: []string{"-tier", "1m-lanes", "-batch", "2", "-depth", "1"}, wantLanes: 4, wantB: 2, wantD: 1, wantTier: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs, qf := parseQueueFlags(t, tc.args...)
			cfg, lanes, tier, err := qf.queueConfig(fs, citrigger.Noop{})
			if err != nil {
				t.Fatal(err)
			}
			if lanes != tc.wantLanes {
				t.Errorf("lanes = %d, want %d", lanes, tc.wantLanes)
			}
			if cfg.BatchSize != tc.wantB || cfg.Depth != tc.wantD {
				t.Errorf("batch/depth = %d/%d, want %d/%d", cfg.BatchSize, cfg.Depth, tc.wantB, tc.wantD)
			}
			if (tier != nil) != tc.wantTier {
				t.Errorf("tier resolved = %v, want a tier: %v", tier, tc.wantTier)
			}
		})
	}
}

func TestResolveLabels(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		want    policy.Labels
		wantErr bool
	}{
		{name: "flags alone", want: policy.Labels{Queue: "queue", Hold: []string{"hold"}}},
		{name: "admit-any flag", args: []string{"-admit-any-labels", "a, b"},
			want: policy.Labels{Queue: "queue", AdmitAny: []string{"a", "b"}, Hold: []string{"hold"}}},
		{name: "hive profile", args: []string{"-label-profile", "hive"},
			want: policy.Labels{AdmitAny: []string{policy.HiveActionableLabel, policy.HiveClaimedLabel},
				Hold: []string{policy.DefaultHoldLabel, policy.HiveHoldLabel, policy.HiveNeedsHumanLabel, policy.HiveNeedsDecisionLabel}}},
		{name: "explicit flags override the profile", args: []string{"-label-profile", "hive", "-hold-labels", "wip", "-required-checks", "ci"},
			want: policy.Labels{AdmitAny: []string{policy.HiveActionableLabel, policy.HiveClaimedLabel},
				Hold: []string{"wip"}, RequiredChecks: []string{"ci"}}},
		{name: "unknown profile", args: []string{"-label-profile", "nope"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs, qf := parseQueueFlags(t, tc.args...)
			err := qf.resolveLabels(fs)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if err == nil && !reflect.DeepEqual(qf.labels, tc.want) {
				t.Errorf("labels = %+v, want %+v", qf.labels, tc.want)
			}
		})
	}
}

func TestQueueConfigLanesRejectsBadInput(t *testing.T) {
	for _, args := range [][]string{
		{"-lanes", "0"},
		{"-lanes", "-1"},
		{"-tier", "10m"},
	} {
		fs, qf := parseQueueFlags(t, args...)
		if _, _, _, err := qf.queueConfig(fs, citrigger.Noop{}); err == nil {
			t.Errorf("args %v must be rejected", args)
		}
	}
}

func TestLaneDefs(t *testing.T) {
	want := []mergeq.Lane{
		{Name: "lane-0", Base: "main-lane-0"},
		{Name: "lane-1", Base: "main-lane-1"},
		{Name: "lane-2", Base: "main-lane-2"},
	}
	if got := laneDefs("main", 3); !reflect.DeepEqual(got, want) {
		t.Errorf("laneDefs = %+v, want %+v", got, want)
	}
}

func TestCheckLaneBases(t *testing.T) {
	f := fake.New("main", time.Now, 0)
	root, err := f.BaseTip(context.Background(), "main")
	if err != nil {
		t.Fatal(err)
	}
	f.CreateRef("main-lane-0", root)
	err = checkLaneBases(context.Background(), f, "main", laneDefs("main", 2))
	if err == nil || !strings.Contains(err.Error(), "main-lane-1") || !strings.Contains(err.Error(), "git push origin main:refs/heads/main-lane-1") {
		t.Fatalf("want guidance to create the missing lane branch, got %v", err)
	}
	f.CreateRef("main-lane-1", root)
	if err := checkLaneBases(context.Background(), f, "main", laneDefs("main", 2)); err != nil {
		t.Fatalf("existing lane branches must pass: %v", err)
	}
}

// wireGateLog must send a review gate read failure to both operational
// sinks: one leveled stderr line naming the variant and the cause, and one
// gate event in the audit log, so a queue that fails open no longer shows
// only a rising counter.
func TestWireGateLogNamesCauseAndRecordsEvent(t *testing.T) {
	g := review.NewFake()
	g.SetError(errors.New("hive down"))
	f := fake.New("main", time.Now, 0)
	var events, stderr bytes.Buffer
	rec := obs.NewRecorder(f, &events, "live")
	q := mergeq.New(rec, mergeq.Config{Base: "main", BatchSize: 1, Depth: 1, Review: g})
	wireGateLog(q, rec, &stderr)
	if err := q.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	logged := stderr.String()
	if !strings.Contains(logged, "review gate unreadable, queue failed open") ||
		!strings.Contains(logged, "variant=live") || !strings.Contains(logged, "hive down") {
		t.Fatalf("stderr must name the variant and the cause: %q", logged)
	}
	evs, _, err := obs.Read(&events)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Ev != obs.EvGate || evs[0].OK || evs[0].Detail != "hive down" {
		t.Fatalf("want one gate event with ok false and the cause, got %+v", evs)
	}
}

// queue report must say how many event log lines it could not read: the log
// is the only history a crashed run leaves, and without the count its report
// is silently understated exactly when someone goes looking for it.
func TestQueueReportWarnsOnSkippedEventLines(t *testing.T) {
	log := `{"t":"2026-12-16T00:00:00Z","variant":"a","ev":"admit","pr":1}` + "\n" +
		`{"t":"2026-12-16T00:10:00Z","variant":"a","ev":"land","prs":[1]}` + "\n" +
		`{"t":"2026-12-16T00:1` // torn trailing write
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(path, []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if code := runQueueReport([]string{"-events", path}, &out, &errBuf); code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Unreadable event lines skipped in "+path+": 1") {
		t.Fatalf("report must name the file and the skipped count, got:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "| a |") {
		t.Fatalf("report must still summarize the parsed events, got:\n%s", out.String())
	}
}

// A clean log must carry no warning: the footer exists to expose a hole, not
// to decorate every report.
func TestQueueReportSilentOnCleanLog(t *testing.T) {
	log := `{"t":"2026-12-16T00:00:00Z","variant":"a","ev":"admit","pr":1}` + "\n"
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(path, []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if code := runQueueReport([]string{"-events", path}, &out, &errBuf); code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errBuf.String())
	}
	if strings.Contains(out.String(), "Unreadable event lines skipped") {
		t.Fatalf("clean log must not warn, got:\n%s", out.String())
	}
}

// A per-forge flag set for a forge that ignores it must fail the run instead
// of being silently dropped (#589), and the queue's own default
// -exclude-branches, which is the GitHub prefix list, must not trip that
// rejection on a non-GitHub forge.
func TestOptionsRejectPerForgeFlags(t *testing.T) {
	cases := []struct {
		name             string
		args             []string
		wantErr          string
		wantExcludeUnset bool
	}{
		{name: "gitlab defaults set no github-only field", args: []string{"-repo", "o/r", "-forge", "gitlab"}, wantExcludeUnset: true},
		{name: "forgejo defaults set no github-only field", args: []string{"-repo", "o/r", "-forge", "forgejo", "-api-url", "https://h/api/v1"}, wantExcludeUnset: true},
		{name: "explicit exclude branches on gitlab", args: []string{"-repo", "o/r", "-forge", "gitlab", "-exclude-branches", "bot/"},
			wantErr: "-exclude-branches is github only, not gitlab"},
		{name: "allow forks on forgejo", args: []string{"-repo", "o/r", "-forge", "forgejo", "-api-url", "https://h/api/v1", "-allow-forks"},
			wantErr: "-allow-forks is github only, not forgejo"},
		{name: "git merge on gitlab", args: []string{"-repo", "o/r", "-forge", "gitlab", "-git-merge"},
			wantErr: "-git-merge is forgejo/gitea only, not gitlab"},
		{name: "list cache on github", args: []string{"-repo", "o/r", "-list-cache", "5m"},
			wantErr: "-list-cache is forgejo/gitea only, not github"},
		{name: "git merge stays valid on forgejo", args: []string{"-repo", "o/r", "-forge", "forgejo", "-api-url", "https://h/api/v1", "-git-merge"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(forges.URLEnv, "")
			_, qf := parseQueueFlags(t, tc.args...)
			o := qf.options(false)
			if tc.wantExcludeUnset && o.ExcludeBranches != nil {
				t.Fatalf("an unset -exclude-branches must not forward the GitHub default list to %s: %#v", qf.forgeName, o.ExcludeBranches)
			}
			_, err := forges.Open(o)
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tc.wantErr {
				t.Fatalf("Open = %q, want %q", got, tc.wantErr)
			}
		})
	}
}

// The queue command itself must fail on a per-forge flag the chosen forge
// ignores (#589), before any API call is made.
func TestQueueRunRejectsPerForgeFlag(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runQueueLive([]string{"-repo", "o/r", "-forge", "gitlab", "-git-merge"}, &out, &errBuf); code != 2 {
		t.Fatalf("exit %d, stderr %s", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "-git-merge is forgejo/gitea only, not gitlab") {
		t.Fatalf("stderr must name the flag and the forges that honor it, got:\n%s", errBuf.String())
	}
}

// An explicit -exclude-branches="" must disable the default prefix list, not
// fall back to it: split("") returns nil, which the GitHub adapter reads as
// "use the defaults", so the wiring must hand it an empty non-nil slice.
func TestOptionsExcludeBranches(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{name: "default", want: []string{"sync/", "topup/"}},
		{name: "explicit empty disables the list", args: []string{"-exclude-branches", ""}, want: []string{}},
		{name: "value with no non-empty parts disables the list", args: []string{"-exclude-branches", ","}, want: []string{}},
		{name: "replaced", args: []string{"-exclude-branches", "bot/, wip/"}, want: []string{"bot/", "wip/"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, qf := parseQueueFlags(t, tc.args...)
			got := qf.options(false).ExcludeBranches
			if got == nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ExcludeBranches = %#v, want non-nil %#v", got, tc.want)
			}
		})
	}
}

func TestTickErrLimiterRateLimitsAndResets(t *testing.T) {
	t0 := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	now := t0
	var events bytes.Buffer
	rec := obs.NewRecorder(fake.New("main", func() time.Time { return now }, 0), &events, "live")
	lim := tickErrLimiter{now: func() time.Time { return now }}

	steps := []struct {
		name     string
		advance  time.Duration
		err      error
		wantEmit bool
		wantDet  string
	}{
		{name: "first failure emits folded cause", err: errors.New("forge 503:\n\tupstream down"), wantEmit: true, wantDet: "forge 503: upstream down"},
		{name: "within window suppressed", advance: 30 * time.Second, err: errors.New("still down"), wantEmit: false},
		{name: "after window emits", advance: 30 * time.Second, err: errors.New("still down"), wantEmit: true, wantDet: "still down"},
		{name: "success resets window", advance: 10 * time.Second, err: nil, wantEmit: false},
		{name: "new outage after success emits immediately", advance: 10 * time.Second, err: errors.New("token revoked"), wantEmit: true, wantDet: "token revoked"},
	}

	emitted := 0
	for _, tc := range steps {
		t.Run(tc.name, func(t *testing.T) {
			now = now.Add(tc.advance)
			lim.record(rec, tc.err)
			evs, _, err := obs.Read(bytes.NewReader(events.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantEmit {
				emitted++
			}
			if len(evs) != emitted {
				t.Fatalf("events = %d, want %d (%+v)", len(evs), emitted, evs)
			}
			if tc.wantEmit {
				got := evs[len(evs)-1]
				if got.Ev != obs.EvTick || got.OK || got.Variant != "live" || got.Detail != tc.wantDet {
					t.Fatalf("got event %+v, want ev=tick ok=false variant=live detail=%q", got, tc.wantDet)
				}
			}
		})
	}
}

type tickFailingForge struct {
	*fake.Forge
	err    error
	calls  int
	cancel context.CancelFunc
}

func (f *tickFailingForge) fail() error {
	f.calls++
	if f.calls >= 2 && f.cancel != nil {
		f.cancel()
	}
	return f.err
}

func (f *tickFailingForge) ListQueued(context.Context, string) ([]forge.PR, error) {
	return nil, f.fail()
}

func (f *tickFailingForge) ListRefs(context.Context, string) ([]string, error) {
	return nil, f.fail()
}

func assertSingleTickEvent(t *testing.T, events *bytes.Buffer, wantVariant, wantDetail string) {
	t.Helper()
	evs, _, err := obs.Read(events)
	if err != nil {
		t.Fatal(err)
	}
	var ticks []obs.Event
	for _, e := range evs {
		if e.Ev == obs.EvTick {
			ticks = append(ticks, e)
		}
	}
	if len(ticks) != 1 || ticks[0].OK || ticks[0].Variant != wantVariant || ticks[0].Detail != wantDetail {
		t.Fatalf("want one %s tick event with detail %q, got %+v", wantVariant, wantDetail, ticks)
	}
}

func TestQueueLoopAndIntegrateLoopRecordTickErrors(t *testing.T) {
	t.Run("queue loop", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := &tickFailingForge{
			Forge:  fake.New("main", time.Now, 0),
			err:    errors.New("forge\n503"),
			cancel: cancel,
		}
		var events, stderr bytes.Buffer
		rec := obs.NewRecorder(f, &events, "live")
		q := mergeq.New(rec, mergeq.Config{Base: "main", BatchSize: 1, Depth: 1})
		loop(ctx, q, rec, time.Millisecond, &stderr)

		if !strings.Contains(stderr.String(), "tick failed") {
			t.Fatalf("expected stderr tick failed, got %q", stderr.String())
		}
		assertSingleTickEvent(t, &events, "live", "forge 503")
	})

	t.Run("integrate loop", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := &tickFailingForge{
			Forge:  fake.New("main", time.Now, 0),
			err:    errors.New("auth\nrevoked"),
			cancel: cancel,
		}
		var events, stderr bytes.Buffer
		defs := []mergeq.Lane{{Name: "lane-0", Base: "main-lane-0"}}
		intRec := obs.NewRecorder(f, &events, "integrate")
		g, err := mergeq.NewIntegrator(intRec, defs, mergeq.IntegratorConfig{Trunk: "main"})
		if err != nil {
			t.Fatal(err)
		}
		integrateLoop(ctx, g, intRec, time.Millisecond, &stderr)

		if !strings.Contains(stderr.String(), "integrate tick failed") {
			t.Fatalf("expected stderr integrate tick failed, got %q", stderr.String())
		}
		assertSingleTickEvent(t, &events, "integrate", "auth revoked")
	})
}
