# Runbook: buzzsaw serve failure modes

Alert rules for these failure modes ship in
[`deploy/buzzsaw-alerts.yaml`](../deploy/buzzsaw-alerts.yaml); each section
below quotes its rule's expression, so an operator without
prometheus-operator can paste it into their own stack. All series come from
the serve `/metrics` endpoint.

## BuzzsawReadyzFailing

```promql
sum(increase(buzzsaw_http_requests_total{route="GET /readyz",code="503"}[10m])) > 0
```

**Symptom.** `GET /readyz` answers 503 for more than 10 minutes: every
counted panel is stale or failing to refresh. The Kubernetes readiness probe
fails with the same answer, so the pod leaves the Service's endpoints and
`HIVE_BUZZSAW_URL` consumers see connection errors instead of panels.

**Diagnosis.** `/readyz` fails from cache state only, once every counted
panel is stale or failing. Counted panels are the `serve --repo` repos when
set (they refresh from startup, are never evicted and are exported before
their first successful refresh), otherwise every panel that has computed at
least once. Read the refresh picture from `/metrics`:

- `buzzsaw_panel_state{repo}` (0 warming, 1 fresh, 2 stale) and
  `buzzsaw_panel_last_success_seconds{repo}` name which repos are stale.
- `buzzsaw_panel_refresh_errors_total{repo}` counts failed refreshes.
- `buzzsaw_github_rate_remaining` near zero points at a spent rate budget
  (see [BuzzsawGitHubRateExhausted](#buzzsawgithubrateexhausted)); an absent
  series means the budget was never observed, not that it is spent.
- The request log lines (`level=ERROR ... status=503`) and the refresh error
  log lines name the failure cause; `kubectl -n <hive-namespace> logs
  deploy/buzzsaw` shows them.

**Remediation.** Fix the named cause: a revoked or expired token means
recreating the `buzzsaw-github` secret and restarting the Deployment; a spent
rate budget means waiting out the reset (the gauge
`buzzsaw_github_rate_reset_seconds` names it) or moving the serve instance to
a less-shared token. Panels recover on the next refresh
(`BUZZSAW_PANEL_REFRESH`, default 10m); readiness follows without a restart.

**Scraping caveat.** While the pod is unready a Prometheus scraping through
the Service loses the target, so this alert holds only when the pods are
scraped directly (see the header comment in
[`deploy/buzzsaw-alerts.yaml`](../deploy/buzzsaw-alerts.yaml)). The kubelet's
readiness probes keep the 503 counter growing either way, because they hit
the pod, not the Service.

## BuzzsawPanelStale

```promql
buzzsaw_panel_state == 2
```

**Symptom.** The labelled repo's panel has been stale or failing to refresh
for more than 15 minutes (longer than one default refresh interval). Its
`/v1/panel` consumers see old data, or an empty warming panel if it never
computed. Other repos may be healthy, so `/readyz` can stay 200.

**Diagnosis.** The panel's `last_error` (`/v1/panel?repo=OWNER/REPO`) and the
`panel refresh failed` log lines name the cause;
`buzzsaw_panel_refresh_errors_total{repo}` shows whether refreshes are still
failing. A flat counter with an old `buzzsaw_panel_last_success_seconds`
means refreshes are too slow for the interval. No
`buzzsaw_panel_last_success_seconds` series for the repo means it has not
computed since startup: check the `--repo` spelling and the token's access to
it.

**Remediation.** Fix the named cause; a spent rate budget is covered under
[BuzzsawGitHubRateExhausted](#buzzsawgithubrateexhausted). For slow
refreshes, lower `BUZZSAW_JOB_BUDGET`, serve fewer repos from one instance or
lengthen `BUZZSAW_PANEL_REFRESH`. The alert clears on the next successful
refresh without a restart.

## BuzzsawGitHubRateExhausted

```promql
(buzzsaw_github_rate_remaining < 100
  and buzzsaw_github_rate_reset_seconds > 600)
or
(buzzsaw_queue_forge_rate_remaining < 100
  and buzzsaw_queue_forge_rate_reset_seconds > 600)
```

**Symptom.** The shared GitHub core rate budget is at or below the rate floor
(`BUZZSAW_RATE_FLOOR`, default 100) for more than 10 minutes with the reset
more than 10 minutes away. Every API call waits for the reset, so panels go
stale and the queue's ticks stall without an error.

**Diagnosis.** The two gauges are measured from response headers and omitted
until a response has carried the rate-limit headers: an absent series means
the budget has not been observed, not that it is spent. A wait longer than 30
seconds logs one line naming the wait and the reset time, so a grep for
`rate` on the log confirms the stall. The second pair of series is
the queue's own budget (a different process and token when `-app-id` is
used), which is why the rule covers both.

**Remediation.** Wait out the reset when it is close; the
`_reset_seconds` gauge names it. Reduce the budget's spend: lower
`BUZZSAW_JOB_BUDGET` (default 300 job fetches per refresh) or serve fewer
repos from one instance. For a budget shared with other automation, move
buzzsaw to its own token. Do not raise the rate floor to make the alert
quieter; the floor protects the budget.

## BuzzsawCacheSaveErrors

```promql
increase(buzzsaw_cache_save_errors_total[30m]) > 0
```

**Symptom.** Disk cache writes have been failing for more than 15 minutes.
Served panels keep working but every request pays a fresh computation, so
latency rises and the rate budget spends faster.

**Diagnosis.** The counter is label-free and counts every failed write; the
log line is rate-limited to one per minute and names the directory
(`--cache-dir`, `/cache` in
[`deploy/buzzsaw-serve.yaml`](../deploy/buzzsaw-serve.yaml)). Check the
volume: the manifest provisions the cache as a `PersistentVolumeClaim`
(`buzzsaw-cache`, 1Gi, ReadWriteOnce) writable through the pod's `fsGroup`,
and the cache itself caps entries at `BUZZSAW_DIR_CACHE_MAX` (default 4096),
so sustained errors mean the volume is full, read-only or lost its `fsGroup`
permissions, not that the entry cap was hit.

**Remediation.** Free or repair the volume. On the shipped manifest the cache
survives pod replacement on the `buzzsaw-cache` claim, including the history
store that lives under `<cache-dir>/history/`; the Deployment's `Recreate`
strategy trades a short outage on rollout for that survival. An operator who
swapped the volume for an `emptyDir` (the manifest's commented alternative)
loses the cache with the pod instead: restarting the pod clears it. If trend
continuity matters, keep the persistent volume (see
[BuzzsawHistoryWriteErrors](#buzzsawhistorywriteerrors)).
Cache contents are disposable; history is not.

## BuzzsawHistoryWriteErrors

```promql
sum by (repo) (increase(buzzsaw_history_write_errors_total[30m])) > 0
```

**Symptom.** Trend-store writes for the labelled repo have been failing for
more than 15 minutes. Its panels serve without the history section, so the
dashboard loses the trend lines.

**Diagnosis.** The store is `<cache-dir>/history/<repo>@<branch>.json`; a
failed write (full or read-only volume) is logged once per refresh and
counted here. A store file discarded at startup because it cannot be read or
parsed is logged once; that loss is visible in the log, not in this counter.

**Remediation.** Free or repair the volume, as for
[BuzzsawCacheSaveErrors](#buzzsawcachesaveerrors). On restart the store
backfills from merged PRs and run data (a 24h window value per hour), so a
short outage costs the buckets in between, not the whole trend; queue and
review stats are backfilled only where derivable. The shipped manifest keeps
the cache dir on the `buzzsaw-cache` claim so the trend survives pod
replacement; on an `emptyDir` volume every pod deletion instead wipes the
store, and the next refresh re-backfills it over the whole retention span
(`BUZZSAW_HISTORY_RETENTION`, default 7d) spending GitHub rate budget.
Throttle samples recorded live are not derivable from GitHub data, so a wipe
loses them permanently.

## BuzzsawServe5xx

```promql
sum by (route) (
  (last_over_time(buzzsaw_http_requests_total{code=~"5..",route!="GET /readyz"}[10m])
    unless present_over_time(buzzsaw_http_requests_total{code=~"5..",route!="GET /readyz"}[10m] offset 10m))
  or increase(buzzsaw_http_requests_total{code=~"5..",route!="GET /readyz"}[10m])
) > 0
```

**Symptom.** A route other than `/readyz` answered 5xx at least once in the
last 10 minutes, held for 5 minutes. The `route` label names the endpoint,
and the hive's consumers (`HIVE_BUZZSAW_URL`) get an error response instead
of a panel or report. `/readyz` is excluded because its 503 is deliberate
and covered by [BuzzsawReadyzFailing](#buzzsawreadyzfailing).

The first 5xx for a route and status code creates a counter at 1. The rule
checks for a series that appeared in the last 10 minutes and was absent
in the preceding 10 minutes. For an existing series, `increase` catches
new errors and lets the alert clear when the counter stays flat.

**Diagnosis.** Run `kubectl -n <hive-namespace> logs deploy/buzzsaw` and
look for `level=ERROR` and `msg=request`. Match the alert's `route` to the
log's `method` and `path`. Each line also gives the `repo`, `status` and
`duration`. Two shapes to tell apart:

- A `status=502` with an `error` field is a failed computation the handler
  reported through `fail`: the cause names the GitHub error (a spent rate
  budget, a revoked token, a vanished repository). On `/v1/unstick`,
  `/v1/loop`, `/v1/measure` and `/v1/diagnose` a cold or TTL-expired request
  waits on GitHub by design, so a forge outage or a rate wait turns into 502s
  here; check `buzzsaw_github_rate_remaining` (see
  [BuzzsawGitHubRateExhausted](#buzzsawgithubrateexhausted)).
- A `status=500` with a `panic` field is a handler panic the instrument
  middleware recovered, recorded as a 500 and re-panicked, so net/http still
  aborted the connection. The field carries the panic value. Look below the
  request line for `http: panic serving` and the stack trace. Note the route
  and the panic value before restarting.

**Remediation.** Fix the named cause; a spent rate budget follows
[BuzzsawGitHubRateExhausted](#buzzsawgithubrateexhausted) and a stale-panel
cause follows [BuzzsawPanelStale](#buzzsawpanelstale). The counter needs no
restart to clear: the alert resolves once no new 5xx lands in the window.
For a `panic` line, capture the log (the stack trace and the panic value)
and file it against the repository, because no remediation on the deployment
side removes a handler bug.

## BuzzsawServeMetricsAbsent

```promql
absent(buzzsaw_panel_state)
```

**Symptom.** Prometheus has had no `buzzsaw_panel_state` sample for 15
minutes. Every other serve rule reads series from the same endpoint, so all
of them are silent whatever state serve is in. The 15 minutes is an estimate
that leaves room for a `Recreate` rollout or a single restart.

**Diagnosis.** Tell a missing process from a missing scrape:

- `kubectl -n <hive-namespace> get deploy,pod -l app=buzzsaw` shows a
  Deployment at 0 replicas, a pending pod or a crash loop. For a crash loop,
  `kubectl logs --previous` names the cause.
- A running pod that answers `/metrics` through
  `kubectl port-forward deploy/buzzsaw 8088:8088` means the collector lost
  the target: check the pod's `prometheus.io` annotations or your
  ServiceMonitor. A Prometheus scraping through the Service also loses the
  target while `/readyz` answers 503, so check
  [BuzzsawReadyzFailing](#buzzsawreadyzfailing) too.
- `/metrics` answering without any `buzzsaw_panel_state` sample means serve
  runs without `--repo`. Pinned repos are exported from startup, as in the
  shipped manifest; without one, the first series appears only after the
  first panel request. Anchor the rule on
  `absent(buzzsaw_process_uptime_seconds{job="<serve scrape job>"})` for such
  a run. It needs the job selector because the queue and the loop export the
  same series.

A pod that crash loops but is scraped for a moment on each restart resets the
15 minutes, so this rule can miss it. Pod restart alerts from your cluster
monitoring cover that case.

**Remediation.** Fix the named cause: scale the Deployment back to 1, repair
the crash (roll back per [`deploy/README.md`](../deploy/README.md) if a new
image caused it) or restore the scrape. The alert clears on the first scrape
that returns the series. If you do not run serve, delete this rule.
