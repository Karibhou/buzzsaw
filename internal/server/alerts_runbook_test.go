package server

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestAlertRunbookAnchors guards that every alert in
// deploy/buzzsaw-alerts.yaml links to a runbook page that exists and has a
// heading whose GitHub anchor matches the link, so a page never lands on a
// missing section.
func TestAlertRunbookAnchors(t *testing.T) {
	b, err := os.ReadFile("../../deploy/buzzsaw-alerts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var rule struct {
		Spec struct {
			Groups []struct {
				Name  string `yaml:"name"`
				Rules []struct {
					Alert       string            `yaml:"alert"`
					Annotations map[string]string `yaml:"annotations"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(b, &rule); err != nil {
		t.Fatal(err)
	}
	const urlPrefix = "https://github.com/hivecommons/buzzsaw/blob/main/runbooks/"
	wantLoop := map[string]bool{
		"BuzzsawLoopStale":          false,
		"BuzzsawLoopActionFailures": false, "BuzzsawLoopStateFreshStart": false,
		"BuzzsawLoopUnreadPRs": false,
	}
	heading := regexp.MustCompile(`(?m)^## (.+)$`)
	for _, g := range rule.Spec.Groups {
		for _, r := range g.Rules {
			if _, ok := wantLoop[r.Alert]; ok {
				wantLoop[r.Alert] = true
			}
			u := r.Annotations["runbook_url"]
			if !strings.HasPrefix(u, urlPrefix) {
				t.Errorf("%s: runbook_url %q lacks prefix %q", r.Alert, u, urlPrefix)
				continue
			}
			page, anchor, ok := strings.Cut(strings.TrimPrefix(u, urlPrefix), "#")
			if !ok || anchor != strings.ToLower(r.Alert) {
				t.Errorf("%s: runbook_url anchor %q, want %q", r.Alert, anchor, strings.ToLower(r.Alert))
				continue
			}
			md, err := os.ReadFile(filepath.Join("../../runbooks", page))
			if err != nil {
				t.Errorf("%s: %v", r.Alert, err)
				continue
			}
			found := false
			for _, m := range heading.FindAllStringSubmatch(string(md), -1) {
				if strings.ToLower(strings.TrimSpace(m[1])) == anchor {
					found = true
				}
			}
			if !found {
				t.Errorf("%s: %s has no heading for #%s", r.Alert, page, anchor)
			}
		}
	}
	for a, seen := range wantLoop {
		if !seen {
			t.Errorf("alert %s missing from deploy/buzzsaw-alerts.yaml", a)
		}
	}
}

// TestQueueAlertsCoverIntegrationLane guards that every alert on the lanes'
// tick health also watches the integration lane, whose series carry their own
// names: without them a failing integration lane pages nobody.
func TestQueueAlertsCoverIntegrationLane(t *testing.T) {
	for _, path := range []string{"../../deploy/buzzsaw-alerts.yaml", "../../runbooks/queue.md"} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"increase(buzzsaw_queue_integrate_tick_errors_total[30m]) > 0",
			"buzzsaw_queue_integrate_last_tick_success_seconds > 1800",
		} {
			if !strings.Contains(string(b), want) {
				t.Errorf("%s: missing %q", path, want)
			}
		}
	}
}

// TestSoleSignalAlerts guards the rules for failures no other signal reports:
// one stale repo among fresh ones, which /readyz does not show; a queue
// merging without its review check, which ticks and /healthz do not show;
// a queue wedged under the shipped liveness probe, which restarts it
// after roughly 3 minutes and resets the stuck gauge before its 30 minute
// bound can page, so only a count of past-bound samples across restarts
// (with the 90 second /healthz bound, three times the default -poll 30s)
// reports it; a 5xx or handler panic on a user-facing route, which the
// instrument middleware records into buzzsaw_http_requests_total (a panic
// as a 500) but no other alert selects, so serve SLO objective 4
// (docs/slo.md) pages nobody without this rule; the serialization-only
// routes (/v1/panel, /v1/size) serving slower than objective 3's 1 second
// mean, which no GitHub-side signal shows: the panels stay fresh, /readyz
// stays 200 and the 5xx counter stays flat, so a serve-side regression (a
// growing panel payload, cache lock contention or serialization cost)
// degrades the dashboard's responsiveness with every alert green; a merge
// rate below the site's pace line while the queue holds admitted PRs, serve
// SLO objective 5's degraded state, which lands PRs too, so the stall, tick
// and error alerts all stay green; event log
// writes failing
// on a full or unwritable volume, which ticks and rounds keep succeeding
// through, so every other alert and the health endpoints stay green while
// the audit trail silently stops; merge notice comments on landed PRs
// failing to post, which the queue lands through (the base branch already
// moved, so the failure never rolls the landing back), so landed_total
// keeps rising and every queue alert stays green while each merged PR
// carries no trace of how or why it merged; a loop acting on no PRs because it
// cannot read them, which still succeeds every round, so
// last_round_success_seconds, /healthz and the action counters all stay
// green; best-effort panel enrichment lookups and capacity issue filings
// failing, which the panel serves fresh through (state 1, /readyz 200)
// while its scoreboard, coverage, issue links, review timings or the forge
// filing go missing, so serve SLO objective 6 (docs/slo.md) pages nobody
// without these rules; GitHub App token mints failing inside the renewal
// window, which the queue serves through on the cached token with ticks and
// /healthz green until it expires; an integration lane tick that panics and
// is recovered, which unwinds past the error recording so the tick error
// rule stays flat for it while the loop's retry keeps the stuck gauges,
// /healthz and every other signal green; and a component whose whole exposition is gone,
// which leaves every other rule in its group empty.
func TestSoleSignalAlerts(t *testing.T) {
	for _, tc := range []struct{ runbook, expr string }{
		{"serve.md", "buzzsaw_panel_state == 2"},
		{"serve.md", `sum by (route) (
  (last_over_time(buzzsaw_http_requests_total{code=~"5..",route!="GET /readyz"}[10m])
    unless present_over_time(buzzsaw_http_requests_total{code=~"5..",route!="GET /readyz"}[10m] offset 10m))
  or increase(buzzsaw_http_requests_total{code=~"5..",route!="GET /readyz"}[10m])
) > 0`},
		{"serve.md", `rate(buzzsaw_http_request_duration_seconds_sum{route=~"GET /v1/(panel|size)"}[10m])
  / rate(buzzsaw_http_request_duration_seconds_count{route=~"GET /v1/(panel|size)"}[10m]) > 1`},
		{"serve.md", "absent(buzzsaw_panel_state)"},
		{"queue.md", "absent(buzzsaw_queue_last_tick_success_seconds)"},
		{"loop.md", "absent(buzzsaw_loop_last_round_success_seconds)"},
		{"queue.md", "increase(buzzsaw_queue_review_gate_errors_total[5m]) > 0"},
		{"queue.md", "buzzsaw_queue_integrate_skipped_lanes > 0"},
		{"queue.md", "increase(buzzsaw_queue_integrate_tick_panics_total[30m]) > 0"},
		{"queue.md", "count_over_time((buzzsaw_queue_last_tick_success_seconds > 90)[1h:30s]) >= 10"},
		{"queue.md", "count_over_time((buzzsaw_queue_integrate_last_tick_success_seconds > 90)[1h:30s]) >= 10"},
		{"queue.md", `(buzzsaw_panel_merges_per_hr < buzzsaw_panel_pace_avg_per_hr)
and on() (max(buzzsaw_queue_queued) > 0)`},
		{"queue.md", "increase(buzzsaw_queue_event_log_errors_total[30m]) > 0"},
		{"queue.md", "sum by (lane) (increase(buzzsaw_queue_land_comment_errors_total[30m])) > 0"},
		{"queue.md", `increase(buzzsaw_token_mints_total{result="error"}[30m]) > 0`},
		{"loop.md", "increase(buzzsaw_loop_event_log_errors_total[30m]) > 0"},
		{"loop.md", "buzzsaw_loop_unread_prs > 0"},
		{"serve.md", `sum by (repo, source) (
  (last_over_time(buzzsaw_panel_enrich_failures_total[30m])
    unless present_over_time(buzzsaw_panel_enrich_failures_total[30m] offset 30m))
  or increase(buzzsaw_panel_enrich_failures_total[30m])
) > 0`},
		{"serve.md", "sum by (repo) (increase(buzzsaw_capacity_filing_errors_total[30m])) > 0"},
		{"unstick.md", "buzzsaw_unstick_last_round_success_seconds > 1200"},
		{"unstick.md", "sum by (action) (increase(buzzsaw_unstick_action_failures_total[30m])) > 0"},
		{"unstick.md", "increase(buzzsaw_unstick_event_log_errors_total[30m]) > 0"},
		{"unstick.md", "buzzsaw_unstick_unread_prs > 0"},
		{"unstick.md", "absent(buzzsaw_unstick_last_round_success_seconds)"},
	} {
		for _, path := range []string{"../../deploy/buzzsaw-alerts.yaml", "../../runbooks/" + tc.runbook} {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// YAML indents multiline expressions further than the runbook.
			if !strings.Contains(strings.Join(strings.Fields(string(b)), " "), strings.Join(strings.Fields(tc.expr), " ")) {
				t.Errorf("%s: missing %q", path, tc.expr)
			}
		}
	}
}

// TestMetricsAbsentAlertsOutlastRollout guards the hold on the absent() rules.
// A Recreate rollout or a single restart takes the series away for a few
// minutes, so a rule without the hold would page on every deploy.
func TestMetricsAbsentAlertsOutlastRollout(t *testing.T) {
	b, err := os.ReadFile("../../deploy/buzzsaw-alerts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, component := range []string{"Serve", "Queue", "Loop", "Unstick"} {
		rule := regexp.MustCompile(`- alert: Buzzsaw` + component + `MetricsAbsent\n +expr: absent\(\w+\)\n +for: 15m\n`)
		if !rule.Match(b) {
			t.Errorf("Buzzsaw%sMetricsAbsent is missing, or is not a bare absent() held for 15m", component)
		}
	}
}
