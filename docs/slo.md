# Service objectives: the serve API and the merge queue

This page states what an operator should consider healthy versus degraded for Buzzsaw's two user-facing surfaces: the `serve` HTTP API and the merge queue's landing pace. It closes the gap found in #278: the surfaces were instrumented but no document stated an objective, and the unstick runbook told the operator to act on "the pace line" without defining it anywhere. Every objective below is tied to a series or field that already exists, so evaluating all of them needs only a `/metrics` scrape and a `/v1/panel` request. No new instrumentation is required and no existing signal is weakened.

Labels follow [results.md](results.md) (measured, testbed, simulated) and the legend in [reference-architecture.md](reference-architecture.md), which already defines `estimate` as a derived number rather than a run. This page reuses that word for its objectives: an objective is an `estimate`, a target an operator holds a deployment to and may retune per site; a number read from a scrape or a report is `measured` and must carry its window. Every objective below is an estimate.

## Surfaces

- The serve API: `GET /v1/panel`, `GET /v1/unstick` and `GET /v1/loop`, consumed by the hive through `HIVE_BUZZSAW_URL`, plus the supporting endpoints `/healthz`, `/readyz`, `/metrics`, `/openapi.json`, `/v1/measure`, `/v1/diagnose`, `/v1/size` and `/v1/repo-stats` (which reads the learned stage samples from local state only, like `/v1/size`). `/v1/panel` is served from the background-refreshed panel cache (`BUZZSAW_PANEL_REFRESH`, default 10m), so a request to it never waits on GitHub. `/v1/unstick` and `/v1/loop` are served from a memo (`BUZZSAW_UNSTICK_TTL`, default 2m): while an entry is fresh the request returns without touching GitHub, but a cold or TTL-expired request runs the computation synchronously in the handler and waits on GitHub, bounded by the 9-minute request timeout those handlers carry.
- The merge queue: the pace at which labeled PRs land on the base branch, reported by `buzzsaw queue report` and by the scoreboard in `/v1/panel`.

## Objectives

### 1. Panel freshness

Objective (estimate): every configured repo (`BUZZSAW_SERVE_REPO`) serves a fresh panel: `buzzsaw_panel_state{repo}` is 1 (fresh) and `buzzsaw_panel_last_success_seconds{repo}` is under two refresh intervals, at every `/metrics` scrape. Two intervals is the threshold the cache itself uses to mark a panel stale, so the objective holds the deployment to the behaviour the server already defines. `warming` (state 0) after a restart or for a newly requested repo is not a violation; it ends at the first successful refresh.

SLIs: `buzzsaw_panel_state{repo}` (0 warming, 1 fresh, 2 stale) and `buzzsaw_panel_last_success_seconds{repo}`, both from `/metrics`.

Degraded: state 2 at any scrape. A stale panel means either a failed refresh (see `buzzsaw_panel_refresh_errors_total{repo}` and the panel's `last_error`) or a refresh path too slow for its interval.

### 2. Readiness

Objective (estimate): `/readyz` answers 200 at every probe once the first refresh of each configured repo has completed. There is no budgeted allowance of 503s: a single 503 means every counted panel is stale or failing to refresh (for example a revoked token or a spent rate limit), which is an incident to investigate, not traffic to absorb.

SLI: `buzzsaw_http_requests_total{route="GET /readyz",code="503"}` from `/metrics` (the route label is the registered pattern with its method prefix). The probe reads cache state only, so checking it never spends GitHub rate limit.

### 3. Cached endpoint latency

Objective (estimate): `/v1/panel` answers with a mean latency under 1 second. It is served from the background-refreshed panel cache on every request, so its latency is serialization, not GitHub. The 1 second is a starting target, not a measurement: read your own `rate(buzzsaw_http_request_duration_seconds_sum{route="GET /v1/panel"}) / rate(buzzsaw_http_request_duration_seconds_count{route="GET /v1/panel"})` over an hour and tighten the number to what the deployment actually shows.

SLIs: `buzzsaw_http_request_duration_seconds_sum{route}` and `buzzsaw_http_request_duration_seconds_count{route}` from `/metrics`; the route label is the registered pattern with its method prefix, so the `/v1/panel` series is `route="GET /v1/panel"`.

`/v1/unstick` and `/v1/loop` serve a memoised result while it is fresh (`BUZZSAW_UNSTICK_TTL`, default 2m), and such requests are serialization-only too. But a cold or TTL-expired request runs the computation synchronously in the handler and waits on GitHub by design, bounded by the 9-minute request timeout, and the duration series does not label a memo hit against a compute, so a mean over the whole route includes those multi-minute waits and the 1-second objective above does not apply to these two routes as scraped. To tell a by-design wait from degradation while it happens, `buzzsaw_unstick_inflight` and `buzzsaw_loop_inflight` (with `buzzsaw_unstick_oldest_inflight_seconds` and `buzzsaw_loop_oldest_inflight_seconds`) show a computation in flight. Like the computing endpoints, they carry a correctness contract ([openapi.json](openapi.json)), not a latency objective.

The computing endpoints `/v1/measure` and `/v1/diagnose` wait on GitHub on every request, bounded by the 9 minute request timeout, so they carry a correctness contract ([openapi.json](openapi.json)), not a latency objective. `/v1/size` is not one of them: it computes locally from the query parameters (the capacity model in `internal/size`, with no GitHub call and no request timeout), so like `/v1/panel` its latency is serialization and the 1 second objective applies to `route="GET /v1/size"` too.

### 4. API error rate

Objective (estimate): no 5xx response on any route except `/readyz`'s deliberate 503. Handler panics are counted as 500s, so a panic is a violation.

SLI: `buzzsaw_http_requests_total{route,code}` from `/metrics`; every sample matching `code=~"5.."` outside `/readyz` counts.

### 5. Merge queue landing pace (the pace line)

The pace line is the target merges per hour for the site's profile. For the default 250k merges per year profile it is 28.5 per hour on average and 86 per hour at peak (3x peak factor), the constants the panel carries in its `pace` object. This is the line [hive-runbook-unstick.md](hive-runbook-unstick.md) tells the operator to act on when merges per hour fall below it.

Objective (estimate): when work is offered (PRs labeled `queue` are admitted, or mergeable PRs are waiting), the trailing merge rate is at or above the pace line. Below the line the queue is degraded even when it is otherwise healthy: panels fresh, no errors, no ejections. When no work is offered the objective does not bind; the queue cannot merge what nobody sends.

The queue-offered shape of this objective pages through `BuzzsawMergePaceBelowLine` in `deploy/buzzsaw-alerts.yaml` (a warning held 30 minutes; runbook in [runbooks/queue.md](../runbooks/queue.md)). The rule gates on `buzzsaw_queue_queued > 0`, the offered-work signal the queue exports, so it does not fire where no queue runs; the no-queue shape documented in the caveat below has no gate series yet, and the pace gauges below are exported there too, so a site can write its own gate against them.

SLIs (all measured):
- `buzzsaw_panel_merges_per_hr{repo}` from `/metrics`, the window merge rate the panel computed.
- `buzzsaw_panel_pace_avg_per_hr{repo}` and `buzzsaw_panel_pace_peak_per_hr{repo}` from `/metrics`, the pace line the panel's `pace` object carries, so a rule compares rate to pace with no hardcoded site constant.
- The scoreboard in `/v1/panel`: `last_1h_per_hr`, `last_6h_per_hr`, `pct_of_avg_pace` and `gap_to_avg_per_hr`, derived from merged PR timestamps.
- `buzzsaw queue report` over the event log: merges per hour, builds per merge, and admit to land p50 and p90 for the queue's own landing pace.

Caveat (measured): Hive's current volume is below the pace line because PR supply is below it (6.33 merges per hour against 28.5, with 4.5 to 15 PRs opened per hour; see [results.md](results.md)), and the queue is deployed at 0 replicas. Until the queue runs, this objective is a target to hold, not a claim about current behaviour.

### 6. Refresh path health (supporting)

These series do not face users directly, but each names a degradation that reaches a user-facing surface later.

Objective (estimate): while panels are fresh, these counters are flat between scrapes:
- `buzzsaw_panel_refresh_errors_total{repo}` and `buzzsaw_panel_refresh_panics_total`: a failed or panicked refresh eventually turns a panel stale.
- `buzzsaw_history_write_errors_total{repo}`: each failed write leaves the panel without its trend series.
- `buzzsaw_panel_enrich_failures_total{repo,source}`: each failed lookup leaves the panel serving without that data (a fine-grained token or a mistyped `BUZZSAW_HIVE_URL`).
- `buzzsaw_capacity_filing_errors_total{repo}`: each failed filing leaves a capacity shortfall unreported.

Also `buzzsaw_github_rate_remaining` above `BUZZSAW_RATE_FLOOR` (default 100): a budget under the floor throttles every refresh and surfaces as staleness.

## Reading the objectives

Every objective evaluates from a single `/metrics` scrape (freshness, readiness, latency, error rate, pace, refresh health) plus the `/v1/panel` scoreboard, so a dashboard can render healthy versus degraded with no new instrumentation. Where an objective and the underlying series disagree with what you observe, trust the series and file the discrepancy: the objective is an estimate, the series is measured.
