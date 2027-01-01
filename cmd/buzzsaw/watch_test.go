package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	bzloop "github.com/hivecommons/buzzsaw/internal/loop"
	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

// fixedWatchClock returns a clock pinned to start that tests can advance.
func fixedWatchClock(start time.Time) (func() time.Time, func(time.Duration)) {
	current := start
	return func() time.Time { return current }, func(d time.Duration) { current = current.Add(d) }
}

// mixedRound is one round of apply results shared by the metrics and events
// tests: an applied admission with a side-effect warning and a failed comment.
func mixedRound() []unstick.ApplyResult {
	return []unstick.ApplyResult{
		{PR: 1, Action: "admit", Status: unstick.StatusApplied, Warnings: []string{"removing buzzsaw/needs-author label: 404"}},
		{PR: 2, Action: "comment", Status: unstick.StatusError, Detail: "403"},
	}
}

// TestWatchMetricsExposition records rounds the way loop and unstick do and
// checks the exposition: counters by action, the closed label set, the
// review-gate family only where a gate exists, and the last-success age as a
// liveness signal.
func TestWatchMetricsExposition(t *testing.T) {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		prefix     string
		actions    []string
		reviewGate bool
		record     func(m *watchMetrics)
		want       []string
		notWant    []string
	}{
		{
			name:       "loop families after a productive and a failed round",
			prefix:     "buzzsaw_loop_",
			actions:    bzloop.DefaultAllow,
			reviewGate: true,
			record: func(m *watchMetrics) {
				m.round(mixedRound(), false, true)
				m.reviewGateError()
				m.round(nil, true, false)
				m.reviewGateError()
			},
			want: []string{
				"buzzsaw_loop_rounds_total 2",
				`buzzsaw_loop_actions_applied_total{action="admit"} 1`,
				`buzzsaw_loop_action_failures_total{action="comment"} 1`,
				`buzzsaw_loop_action_warnings_total{action="admit"} 1`,
				// the closed action set is stated even at zero, so scrapes stay stable
				`buzzsaw_loop_actions_applied_total{action="park"} 0`,
				`buzzsaw_loop_actions_applied_total{action="readmit"} 0`,
				"buzzsaw_loop_review_gate_errors_total 2",
				"buzzsaw_loop_killed 1",
				// the successful round was 90s before the failed one
				"buzzsaw_loop_last_round_success_seconds 90",
			},
		},
		{
			name:    "unstick has no review-gate family",
			prefix:  "buzzsaw_unstick_",
			actions: []string{unstick.ActMerge, unstick.ActRerunFailed, unstick.ActUpdateBranch},
			record: func(m *watchMetrics) {
				m.round([]unstick.ApplyResult{{PR: 3, Action: unstick.ActRerunFailed, Status: unstick.StatusApplied}}, false, true)
			},
			want: []string{
				"buzzsaw_unstick_rounds_total 1",
				`buzzsaw_unstick_actions_applied_total{action="rerun-failed"} 1`,
				`buzzsaw_unstick_actions_applied_total{action="merge"} 0`,
				"buzzsaw_unstick_killed 0",
				"buzzsaw_unstick_unread_prs 0",
			},
			notWant: []string{"review_gate_errors_total"},
		},
		{
			name:       "an action outside the closed list is still labeled",
			prefix:     "buzzsaw_loop_",
			actions:    []string{"admit"},
			reviewGate: true,
			record: func(m *watchMetrics) {
				m.round([]unstick.ApplyResult{{PR: 4, Action: "park", Status: unstick.StatusApplied}}, false, true)
			},
			want: []string{
				`buzzsaw_loop_actions_applied_total{action="admit"} 0`,
				`buzzsaw_loop_actions_applied_total{action="park"} 1`,
			},
		},
		{
			name:       "unread PRs report the last round only",
			prefix:     "buzzsaw_loop_",
			actions:    []string{"admit"},
			reviewGate: true,
			record: func(m *watchMetrics) {
				l := &watchLog{metrics: m, events: &watchEvents{variant: "loop"}}
				l.unread(7, "boom", io.Discard)
				l.unread(3, "boom", io.Discard)
			},
			want: []string{"buzzsaw_loop_unread_prs 3"},
		},
		{
			name:       "recorded state size is exposed",
			prefix:     "buzzsaw_loop_",
			actions:    []string{"admit"},
			reviewGate: true,
			record: func(m *watchMetrics) {
				m.recordState(12, 5, 2048)
			},
			want: []string{
				"buzzsaw_loop_state_entries 12",
				"buzzsaw_loop_state_ledger_entries 5",
				"buzzsaw_loop_state_file_bytes 2048",
			},
		},
		{
			name:       "a run that started from a missing state file reports it",
			prefix:     "buzzsaw_loop_",
			actions:    []string{"admit"},
			reviewGate: true,
			record: func(m *watchMetrics) {
				m.recordStateFresh()
			},
			want: []string{
				"buzzsaw_loop_state_fresh_start 1",
			},
		},
		{
			name:       "failed state saves are counted, retries included",
			prefix:     "buzzsaw_loop_",
			actions:    []string{"admit"},
			reviewGate: true,
			record: func(m *watchMetrics) {
				m.recordState(3, 1, 512)
				m.stateSaveError()
				m.stateSaveError()
			},
			want: []string{
				"buzzsaw_loop_state_save_errors_total 2",
			},
		},
		{
			name:    "no state gauges until a size is recorded",
			prefix:  "buzzsaw_unstick_",
			actions: []string{"merge"},
			record:  func(m *watchMetrics) {},
			notWant: []string{"state_entries", "state_file_bytes", "state_fresh_start", "state_save_errors_total"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newWatchMetrics(tc.prefix, tc.actions, tc.reviewGate)
			clock, advance := fixedWatchClock(start)
			m.now = clock
			m.start = start
			tc.record(m)
			advance(90 * time.Second)
			var b strings.Builder
			m.writePrometheus(&b)
			got := b.String()
			for _, w := range tc.want {
				if !strings.Contains(got, w+"\n") {
					t.Errorf("missing %q in exposition:\n%s", w, got)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(got, w) {
					t.Errorf("unexpected %q in exposition:\n%s", w, got)
				}
			}
			// each family is stated exactly once, the shape the Prometheus text parser accepts
			for _, fam := range []string{"rounds_total", "event_log_errors_total", "actions_applied_total", "action_failures_total",
				"action_warnings_total", "killed", "last_round_success_seconds"} {
				if n := strings.Count(got, "# HELP "+tc.prefix+fam); n != 1 {
					t.Errorf("# HELP %s%s stated %d times, want 1:\n%s", tc.prefix, fam, n, got)
				}
			}
		})
	}
}

// TestWatchMetricsHealthz checks the /healthz probe's verdict against the
// clock: healthy while the last fully successful round is within the bound,
// 503 with a reason once it is older, and healthy again after the next
// successful round, so a supervisor sees a run whose rounds hang or fail
// every time without the process having to die first. A run that suspended
// applying because its guard state cannot be saved answers healthy with the
// suspension as its reason on both probes, whatever the gauge says, since a
// restart would replay the last batch off the stale state file.
func TestWatchMetricsHealthz(t *testing.T) {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	interval := 9 * time.Minute
	cases := []struct {
		name           string
		age            time.Duration // clock advance since start
		initialSuccess bool
		// rounds are the ok flags of rounds recorded after the advance, so a
		// case can leave the signal stale or refresh it.
		rounds []bool
		// suspended marks the run as having stopped applying because the
		// guard state cannot be saved: both probes stay healthy, since a
		// restart would replay the last batch off the stale state file.
		suspended bool
		// unsuspend lifts the suspension before probing, so a case can prove
		// the bound comes back with it.
		unsuspend bool
		ok        bool
		liveness  bool
	}{
		{name: "cold start", age: 10 * time.Second},
		{name: "failed first round", age: 10 * time.Second, rounds: []bool{false}},
		{name: "first round succeeds", rounds: []bool{true}, ok: true},
		{name: "startup grace", age: watchHealthBound(interval), liveness: true, ok: true},
		{name: "startup grace expired", age: watchHealthBound(interval) + time.Second, liveness: true},
		{name: "last success one interval ago", age: interval, initialSuccess: true, rounds: []bool{false}, ok: true},
		{name: "last success just inside the bound", age: watchHealthBound(interval), initialSuccess: true, ok: true},
		{name: "last success past the bound", age: watchHealthBound(interval) + time.Second, initialSuccess: true},
		{name: "failed rounds do not refresh the signal", age: watchHealthBound(interval) + time.Second,
			rounds: []bool{false, false}, ok: false},
		{name: "a successful round recovers the probe", age: watchHealthBound(interval) + time.Second,
			rounds: []bool{false, true}, ok: true},
		{name: "suspension keeps a never-successful run healthy", rounds: []bool{false}, suspended: true, ok: true},
		{name: "suspension keeps a stale run healthy", age: watchHealthBound(interval) + time.Second,
			initialSuccess: true, rounds: []bool{false, false}, suspended: true, ok: true},
		{name: "suspension lifted restores the bound", age: watchHealthBound(interval) + time.Second,
			initialSuccess: true, rounds: []bool{false, false}, suspended: true, unsuspend: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newWatchMetrics("buzzsaw_loop_", bzloop.DefaultAllow, true)
			clock, advance := fixedWatchClock(start)
			m.now = clock
			m.start = start
			if tc.initialSuccess {
				m.round(nil, false, true)
			}
			advance(tc.age)
			for _, ok := range tc.rounds {
				m.round(nil, false, ok)
			}
			if tc.suspended {
				m.setApplySuspended(true)
			}
			if tc.unsuspend {
				m.setApplySuspended(false)
			}
			ok, detail := m.healthz(watchHealthBound(interval))(tc.liveness)
			if ok != tc.ok {
				t.Fatalf("healthz = %t (%q), want %t", ok, detail, tc.ok)
			}
			if ok && detail != "ok" && !strings.Contains(detail, "suspended") {
				t.Fatalf("unexpected healthy detail %q", detail)
			}
			if !ok && !strings.Contains(detail, "bound") && !strings.Contains(detail, "first successful round") {
				t.Fatalf("unexpected unhealthy detail %q", detail)
			}
		})
	}
}

// TestWatchHealthInterval checks the resolution order behind the /healthz
// bound: the flag, then the environment, then the default, resolved through
// unstick.ResolveInterval so the probe window and the round pacing cannot
// drift apart.
func TestWatchHealthInterval(t *testing.T) {
	cases := []struct {
		name    string
		flagged time.Duration
		env     string
		want    time.Duration
	}{
		{name: "flag wins over the environment", flagged: 5 * time.Minute, env: "2m", want: 5 * time.Minute},
		{name: "environment fills a zero flag", flagged: 0, env: "2m", want: 2 * time.Minute},
		{name: "default when neither sets one", flagged: 0, want: unstick.DefaultInterval()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env == "" {
				t.Setenv(unstick.IntervalEnv, "")
			} else {
				t.Setenv(unstick.IntervalEnv, tc.env)
			}
			if got := watchHealthInterval(tc.flagged); got != tc.want {
				t.Fatalf("watchHealthInterval(%v) = %v, want %v", tc.flagged, got, tc.want)
			}
		})
	}
	if got := watchHealthBound(9 * time.Minute); got != 27*time.Minute {
		t.Fatalf("watchHealthBound(9m) = %v, want 27m", got)
	}
}

// TestWatchEventsRound checks the event log: one round event plus one event
// per apply result, in the queue's event schema so obs.Read parses it.
func TestWatchEventsRound(t *testing.T) {
	cases := []struct {
		name    string
		results []unstick.ApplyResult
		killed  bool
		ok      bool
	}{
		{
			name:    "applied with a warning, failed, and a killed round",
			results: mixedRound(),
			killed:  true,
			ok:      false,
		},
		{
			name:    "round that failed before apply",
			results: nil,
			ok:      false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.jsonl")
			e, closeFn, _, err := openWatchEvents(path, "loop", io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			fixed := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
			e.now = func() time.Time { return fixed }
			e.round(tc.results, tc.killed, tc.ok, nil)
			closeFn()

			fh, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer fh.Close()
			evs, _, err := obs.Read(fh)
			if err != nil {
				t.Fatal(err)
			}
			want := 1 + len(tc.results)
			if len(evs) != want {
				t.Fatalf("got %d events, want %d: %+v", len(evs), want, evs)
			}
			round := evs[0]
			if round.Ev != evRound || round.Variant != "loop" || round.T != fixed || round.OK != tc.ok {
				t.Errorf("round event = %+v", round)
			}
			if !strings.Contains(round.Detail, fmt.Sprintf("applied=%d", len(tc.results))) {
				t.Errorf("round detail = %q", round.Detail)
			}
			for i, r := range tc.results {
				ev := evs[i+1]
				if ev.Ev != evAction || ev.PR != r.PR || ev.Variant != "loop" {
					t.Errorf("action event %d = %+v, want pr %d", i+1, ev, r.PR)
				}
				if ev.OK != (r.Status == unstick.StatusApplied) {
					t.Errorf("action event %d ok = %v for status %s", i+1, ev.OK, r.Status)
				}
				if !strings.Contains(ev.Detail, r.Action+" "+r.Status) {
					t.Errorf("action event %d detail = %q, want it to name %s %s", i+1, ev.Detail, r.Action, r.Status)
				}
			}
		})
	}
}

// loopGitHub serves two green, unqueued PRs over the REST paths the loop
// reads, and accepts every write without changing what it serves, so a
// --watch run keeps planning the same two admissions each round.
type loopGitHub struct{}

func (loopGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-RateLimit-Remaining", "4000")
	if r.Method != http.MethodGet {
		w.Write([]byte(`[]`))
		return
	}
	pr := func(n int, head string) string {
		return fmt.Sprintf(`{"number":%d,"title":"pr %d","state":"open","user":{"login":"dev","type":"User"},`+
			`"labels":[],"head":{"sha":%q,"repo":{"full_name":"o/r"}},"base":{"repo":{"full_name":"o/r"}},"mergeable_state":"clean"}`, n, n, head)
	}
	switch p := strings.TrimPrefix(r.URL.Path, "/repos/o/r"); {
	case p == "/git/ref/heads/main":
		io.WriteString(w, `{"object":{"sha":"base0"}}`)
	case p == "/pulls":
		io.WriteString(w, "["+pr(1, "h1")+","+pr(2, "h2")+"]")
	case p == "/pulls/1":
		io.WriteString(w, pr(1, "h1"))
	case p == "/pulls/2":
		io.WriteString(w, pr(2, "h2"))
	case strings.HasPrefix(p, "/commits/"):
		// one check-runs and one status read per head, all green
		if strings.HasSuffix(p, "/check-runs") {
			io.WriteString(w, `{"check_runs":[
				{"name":"build","status":"completed","conclusion":"success","details_url":""},
				{"name":"test","status":"completed","conclusion":"success","details_url":""},
				{"name":"lint","status":"completed","conclusion":"success","details_url":""},
				{"name":"PR Type","status":"completed","conclusion":"success","details_url":""}]}`)
		} else {
			io.WriteString(w, `{"statuses":[]}`)
		}
	default:
		io.WriteString(w, `[]`)
	}
}

// TestRunLoopServesMetricsAndEvents runs the watch loop against a fake GitHub
// with -metrics-addr and -events, scrapes the endpoint mid-run, then engages
// the kill switch and checks the event log the run leaves behind.
func TestRunLoopServesMetricsAndEvents(t *testing.T) {
	dir := t.TempDir()
	killFile := filepath.Join(dir, "kill")
	t.Setenv(bzloop.KillFileEnv, killFile)
	// ghforge refuses to open without a token; the fake GitHub never checks it.
	t.Setenv("GH_TOKEN", "test-token")

	ts := httptest.NewServer(loopGitHub{})
	defer ts.Close()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()

	events := filepath.Join(dir, "events.jsonl")
	stderr := newSyncBuffer()
	done := make(chan int, 1)
	go func() {
		done <- runLoop([]string{"-repo", "o/r", "-api-url", ts.URL, "-profile", "hive", "-ack-owner", "hive",
			"-apply", "-watch", "-batch", "1", "-interval", "100ms", "-no-cache",
			"-state", filepath.Join(dir, "state.json"), "-metrics-addr", addr, "-events", events},
			io.Discard, stderr)
	}()

	deadline := time.Now().Add(10 * time.Second)
	scrape := func() string {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	applied := regexp.MustCompile(`buzzsaw_loop_actions_applied_total\{action="admit"\} ([1-9]\d*)`)
	var body string
	for {
		body = scrape()
		if applied.FindStringSubmatch(body) != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("metrics endpoint never showed an applied admission; last body:\n%s\nstderr:\n%s", body, stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(body, "# HELP buzzsaw_loop_rounds_total Watch rounds completed") {
		t.Errorf("missing rounds_total family in:\n%s", body)
	}
	if n := strings.Count(body, "# HELP buzzsaw_loop_"); n != 14 {
		t.Errorf("loop families stated %d times, want 14:\n%s", n, body)
	}
	if !strings.Contains(body, "buzzsaw_loop_killed 0") {
		t.Errorf("kill switch reported engaged in:\n%s", body)
	}
	// the run started from a missing state file with -apply, so the reset it
	// would silently cause is stated instead: one gauge on the exposition
	if !strings.Contains(body, "buzzsaw_loop_state_fresh_start 1") {
		t.Errorf("a run that started from a missing state file must report state_fresh_start in:\n%s", body)
	}

	// the same listener serves the probe: a run whose rounds keep succeeding
	// answers 200, the signal a supervisor points its liveness check at
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("healthz probe failed: %v", err)
	}
	hb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(hb) != "ok\n" {
		t.Fatalf("/healthz = %d %q, want 200 %q", resp.StatusCode, hb, "ok\n")
	}

	// the kill switch ends the run, so the test leaves no goroutine behind
	if err := os.WriteFile(killFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("watch run did not stop after the kill switch; stderr:\n%s", stderr.String())
	}

	// the same missing state file warned once at start, the log line an
	// operator reads to tell a state-losing restart from a first run
	if !strings.Contains(stderr.String(), "guard state file is missing") {
		t.Errorf("a mutating run that starts from a missing state file must warn on stderr:\n%s", stderr.String())
	}

	b, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	log := string(b)
	if !strings.Contains(log, `"ev":"round"`) || !strings.Contains(log, `"ev":"action"`) {
		t.Errorf("event log is missing round or action events:\n%s", log)
	}
	if !strings.Contains(log, `"variant":"loop"`) {
		t.Errorf("event log is missing the loop variant:\n%s", log)
	}
}

// idleLoopGitHub is a repository with no open pull requests, so every round
// plans nothing.
type idleLoopGitHub struct{}

func (idleLoopGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-RateLimit-Remaining", "4000")
	switch {
	case strings.HasSuffix(r.URL.Path, "/git/ref/heads/main"):
		io.WriteString(w, `{"object":{"sha":"base0"}}`)
	case strings.HasSuffix(r.URL.Path, "/check-runs"):
		io.WriteString(w, `{"total_count":0,"check_runs":[]}`)
	case strings.HasSuffix(r.URL.Path, "/status"):
		io.WriteString(w, `{"total_count":0,"statuses":[]}`)
	default:
		io.WriteString(w, `[]`)
	}
}

// loopApplyArgs is a mutating hive-profile run against apiURL with a fresh
// state file, plus extra flags.
func loopApplyArgs(t *testing.T, apiURL string, extra ...string) []string {
	return append([]string{"-repo", "o/r", "-api-url", apiURL, "-profile", "hive", "-ack-owner", "hive",
		"-apply", "-interval", "100ms", "-no-cache", "-state", filepath.Join(t.TempDir(), "state.json")}, extra...)
}

// loopExit runs the loop in the background; its exit code arrives on the
// returned channel.
func loopExit(args []string, stderr io.Writer) <-chan int {
	done := make(chan int, 1)
	go func() { done <- runLoop(args, io.Discard, stderr) }()
	return done
}

// requireExitOne fails unless the run behind done exits 1.
func requireExitOne(t *testing.T, done <-chan int, stderr *syncBuffer) {
	t.Helper()
	select {
	case code := <-done:
		if code != 1 {
			t.Fatalf("exit %d, want 1; stderr:\n%s", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("run did not exit; stderr:\n%s", stderr.String())
	}
}

// waitRounds blocks until the event log holds n round events, failing the
// test if the run behind done exits or the wait times out first.
func waitRounds(t *testing.T, done <-chan int, events string, n int, stderr *syncBuffer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(events)
		if strings.Count(string(b), `"ev":"round"`) >= n {
			return
		}
		select {
		case code := <-done:
			t.Fatalf("supervised watch exited %d before round %d; stderr:\n%s", code, n, stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no round %d; stderr:\n%s", n, stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// requireSecondRound drives a supervised watch against forge until it logs a
// second round, then stops it with the kill switch.
func requireSecondRound(t *testing.T, forge http.Handler) {
	t.Helper()
	dir := t.TempDir()
	killFile := filepath.Join(dir, "kill")
	t.Setenv(bzloop.KillFileEnv, killFile)
	t.Setenv("GH_TOKEN", "test-token")
	ts := httptest.NewServer(forge)
	t.Cleanup(ts.Close)

	events := filepath.Join(dir, "events.jsonl")
	stderr := newSyncBuffer()
	done := loopExit(loopApplyArgs(t, ts.URL, "-watch", "-metrics-addr", "127.0.0.1:0", "-events", events), stderr)
	waitRounds(t, done, events, 2, stderr)

	if err := os.WriteFile(killFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	requireExitOne(t, done, stderr)
}

// revokedTokenForge answers every request the way a revoked token does.
func revokedTokenForge(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
}

// TestRunLoopSupervisedKeepsWatchingWhenIdle proves a run with -metrics-addr
// does not exit when a round plans nothing: a second round completes.
func TestRunLoopSupervisedKeepsWatchingWhenIdle(t *testing.T) {
	requireSecondRound(t, idleLoopGitHub{})
}

// TestRunLoopSupervisedRetriesFailedRounds proves a run with -metrics-addr
// outlives a round that cannot read the forge: exiting would restart the
// last-success gauge before BuzzsawLoopStale could fire.
func TestRunLoopSupervisedRetriesFailedRounds(t *testing.T) {
	requireSecondRound(t, http.HandlerFunc(revokedTokenForge))
}

// TestRunLoopUnsupervisedExitsOnFailedRound keeps the retry to supervised
// runs: without both -watch and -metrics-addr a failed round still exits 1.
func TestRunLoopUnsupervisedExitsOnFailedRound(t *testing.T) {
	t.Setenv(bzloop.KillFileEnv, "")
	t.Setenv("GH_TOKEN", "test-token")
	ts := httptest.NewServer(http.HandlerFunc(revokedTokenForge))
	defer ts.Close()

	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{"one round", nil},
		{"watch without metrics address", []string{"-watch"}},
		{"metrics address without watch", []string{"-metrics-addr", "127.0.0.1:0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := newSyncBuffer()
			requireExitOne(t, loopExit(loopApplyArgs(t, ts.URL, tc.extra...), stderr), stderr)
		})
	}
}

// countingLoopGitHub counts the mutating requests the loop makes. While the
// guard state cannot be saved, applying is suspended, so the one batch that
// was already applied must stay the only one.
type countingLoopGitHub struct {
	loopGitHub
	mu     sync.Mutex
	writes int
}

func (c *countingLoopGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		c.mu.Lock()
		c.writes++
		c.mu.Unlock()
	}
	c.loopGitHub.ServeHTTP(w, r)
}

func (c *countingLoopGitHub) writeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes
}

// unwritableStatePath returns a state path whose load starts fresh (the file
// is missing) but whose every save fails: the temp file the atomic save
// writes is a directory, so the write fails for as long as the run lasts,
// the way a full, read-only or detached state volume does.
func unwritableStatePath(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "state.json")
	if err := os.Mkdir(p+".tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestRunLoopSupervisedSuspendsApplyWhenStateSaveFails proves the fix for the
// restart-reapply cycle: a supervised run whose guard state cannot be saved
// applies one batch once, then stops applying while it keeps watching and
// retrying the save, instead of exiting into a restart that replays the
// batch off the stale state file. The probes answer healthy with the
// suspension as their reason, because a liveness restart is that replay.
func TestRunLoopSupervisedSuspendsApplyWhenStateSaveFails(t *testing.T) {
	dir := t.TempDir()
	killFile := filepath.Join(dir, "kill")
	t.Setenv(bzloop.KillFileEnv, killFile)
	t.Setenv("GH_TOKEN", "test-token")

	state := unwritableStatePath(t)
	forge := &countingLoopGitHub{}
	ts := httptest.NewServer(forge)
	t.Cleanup(ts.Close)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()

	events := filepath.Join(dir, "events.jsonl")
	stderr := newSyncBuffer()
	done := loopExit([]string{"-repo", "o/r", "-api-url", ts.URL, "-profile", "hive", "-ack-owner", "hive",
		"-apply", "-watch", "-batch", "1", "-interval", "100ms", "-no-cache",
		"-state", state, "-metrics-addr", addr, "-events", events}, stderr)

	// a third round proves the run survived its first failed save and kept
	// watching, which exiting used to take away
	waitRounds(t, done, events, 3, stderr)

	// the batch the first round applied is still the only forge write: later
	// rounds collect and report, but applying stays off until a save succeeds
	if got := forge.writeCount(); got != 1 {
		t.Errorf("forge writes = %d, want 1: applying must not repeat while the state cannot be saved", got)
	}
	if !strings.Contains(stderr.String(), "applying is suspended") {
		t.Errorf("a run that suspends applying must say so on stderr:\n%s", stderr.String())
	}
	log, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "saving state") {
		t.Errorf("the failed saves are missing from the round events:\n%s", log)
	}

	// the failing saves are counted, so the state volume is tellable from a
	// healthy one on /metrics, and the probe names the suspension
	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	mb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !regexp.MustCompile(`buzzsaw_loop_state_save_errors_total [1-9]\d*`).Match(mb) {
		t.Errorf("failed state saves are not counted on /metrics:\n%s", mb)
	}
	hresp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	hb, _ := io.ReadAll(hresp.Body)
	hresp.Body.Close()
	if hresp.StatusCode != http.StatusOK || !strings.Contains(string(hb), "suspended") {
		t.Errorf("/healthz = %d %q, want 200 naming the suspension", hresp.StatusCode, hb)
	}

	if err := os.WriteFile(killFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	requireExitOne(t, done, stderr)
}

// TestRunLoopExitsOnStateSaveFailure keeps the exit for unsupervised runs: a
// one-shot, or a watch without a metrics address, whose state cannot be
// saved reports failure instead of silently losing its guards.
func TestRunLoopExitsOnStateSaveFailure(t *testing.T) {
	t.Setenv(bzloop.KillFileEnv, "")
	t.Setenv("GH_TOKEN", "test-token")
	ts := httptest.NewServer(loopGitHub{})
	t.Cleanup(ts.Close)

	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{"one round", nil},
		{"watch without metrics address", []string{"-watch"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := newSyncBuffer()
			args := append([]string{"-repo", "o/r", "-api-url", ts.URL, "-profile", "hive", "-ack-owner", "hive",
				"-apply", "-interval", "100ms", "-no-cache", "-state", unwritableStatePath(t)}, tc.extra...)
			requireExitOne(t, loopExit(args, stderr), stderr)
			if !strings.Contains(stderr.String(), "saving state") {
				t.Errorf("the failed save must be named on stderr:\n%s", stderr.String())
			}
		})
	}
}

// corruptStatePath returns a state path holding the zero-length file a host
// crash between the data write and the rename can leave.
func corruptStatePath(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestRunLoopSupervisedQuarantinesCorruptState proves the fix for the crash
// loop of #591: a supervised run whose state file does not parse moves it
// aside, starts empty, keeps watching, and states the guard reset on
// /metrics the way a missing file does.
func TestRunLoopSupervisedQuarantinesCorruptState(t *testing.T) {
	dir := t.TempDir()
	killFile := filepath.Join(dir, "kill")
	t.Setenv(bzloop.KillFileEnv, killFile)
	t.Setenv("GH_TOKEN", "test-token")
	ts := httptest.NewServer(idleLoopGitHub{})
	t.Cleanup(ts.Close)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()

	state := corruptStatePath(t)
	events := filepath.Join(dir, "events.jsonl")
	stderr := newSyncBuffer()
	done := loopExit([]string{"-repo", "o/r", "-api-url", ts.URL, "-profile", "hive", "-ack-owner", "hive",
		"-apply", "-watch", "-interval", "100ms", "-no-cache",
		"-state", state, "-metrics-addr", addr, "-events", events}, stderr)
	waitRounds(t, done, events, 2, stderr)

	quarantined, err := filepath.Glob(state + ".corrupt-*")
	if err != nil || len(quarantined) != 1 {
		t.Fatalf("quarantined files = %v (%v), want exactly one", quarantined, err)
	}
	if !strings.Contains(stderr.String(), "guard state file is corrupt") || !strings.Contains(stderr.String(), quarantined[0]) {
		t.Errorf("the quarantine must be logged with its new name:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "guard state file is missing") {
		t.Errorf("a quarantined file must not also warn that the file is missing:\n%s", stderr.String())
	}
	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	mb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(mb), "buzzsaw_loop_state_fresh_start 1") {
		t.Errorf("a quarantined state must report state_fresh_start in:\n%s", mb)
	}

	if err := os.WriteFile(killFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	requireExitOne(t, done, stderr)
	// the rounds saved a valid state over the quarantined one
	if _, err := bzloop.LoadState(state); err != nil {
		t.Errorf("state after the run does not load: %v", err)
	}
}

// TestRunLoopUnsupervisedExitsOnCorruptState keeps the exit for runs no
// supervisor restarts: they report the corrupt file and leave it in place.
func TestRunLoopUnsupervisedExitsOnCorruptState(t *testing.T) {
	t.Setenv(bzloop.KillFileEnv, "")
	t.Setenv("GH_TOKEN", "test-token")
	ts := httptest.NewServer(idleLoopGitHub{})
	t.Cleanup(ts.Close)

	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{"dry run", nil},
		{"one round", []string{"-apply"}},
		{"watch without metrics address", []string{"-apply", "-watch"}},
		{"metrics address without watch", []string{"-apply", "-metrics-addr", "127.0.0.1:0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := corruptStatePath(t)
			stderr := newSyncBuffer()
			args := append([]string{"-repo", "o/r", "-api-url", ts.URL, "-profile", "hive", "-ack-owner", "hive",
				"-interval", "100ms", "-no-cache", "-state", state}, tc.extra...)
			requireExitOne(t, loopExit(args, stderr), stderr)
			if !strings.Contains(stderr.String(), state) {
				t.Errorf("the corrupt file must be named on stderr:\n%s", stderr.String())
			}
			if q, _ := filepath.Glob(state + ".corrupt-*"); len(q) != 0 {
				t.Errorf("an unsupervised run must not move the file aside, got %v", q)
			}
		})
	}
}

// TestRunWarnsAboutUnreadPRs spends the API budget before any PR is read: the
// run still exits 0, so the warning is what says nothing was examined.
func TestRunWarnsAboutUnreadPRs(t *testing.T) {
	t.Setenv("GH_TOKEN", "test-token")
	ts := httptest.NewServer(loopGitHub{})
	defer ts.Close()
	for name, run := range map[string]func([]string, io.Writer, io.Writer) int{"loop": runLoop, "unstick": runUnstick} {
		t.Run(name, func(t *testing.T) {
			stderr := newSyncBuffer()
			code := run([]string{"-repo", "o/r", "-api-url", ts.URL, "-budget", "3", "-no-cache"}, io.Discard, stderr)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
			for _, want := range []string{"level=WARN", "command=" + name, "unread_prs=2", "budget"} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr is missing %q:\n%s", want, stderr.String())
				}
			}
		})
	}
}

func TestWatchEventsRoundCause(t *testing.T) {
	cases := []struct {
		name  string
		cause error
		want  string
	}{
		{"no cause on success", nil, "applied=0 failed=0 killed=false"},
		{"cause appended", errors.New("collect: 401 bad credentials"), "applied=0 failed=0 killed=false; cause: collect: 401 bad credentials"},
		{"multi-line cause folded to one line", errors.New("a\n\tb  c"), "applied=0 failed=0 killed=false; cause: a b c"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.jsonl")
			e, closeFn, _, err := openWatchEvents(path, "loop", io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			e.round(nil, false, tc.cause == nil, tc.cause)
			closeFn()
			fh, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer fh.Close()
			evs, _, err := obs.Read(fh)
			if err != nil || len(evs) != 1 {
				t.Fatalf("events = %+v, err %v", evs, err)
			}
			if evs[0].Detail != tc.want {
				t.Errorf("detail = %q, want %q", evs[0].Detail, tc.want)
			}
		})
	}
}
