# Runbook: buzzsaw loop failure modes

Alert rules for these failure modes ship in
[`deploy/buzzsaw-alerts.yaml`](../deploy/buzzsaw-alerts.yaml); each section
below quotes its rule's expression, so an operator without
prometheus-operator can paste it into their own stack. All series come from
the loop's `--metrics-addr` endpoint (port 9103 in
[`deploy/buzzsaw-loop.yaml`](../deploy/buzzsaw-loop.yaml)), whose pod
template carries the standard `prometheus.io` scrape annotations, so an
annotation-based collector scrapes it with no extra setup; a Prometheus
Operator cluster can instead select the `buzzsaw-loop` Service with a
ServiceMonitor on port `metrics`. The same endpoint
serves `GET /healthz` for readiness. It answers 503 until a round succeeds
and whenever the last success is older than three pacing intervals.
The liveness probe `GET /healthz?probe=liveness` allows that interval
from startup for the first success. A stalled loop is restarted, except
while it has suspended applying because its guard state cannot be saved:
the probes answer 200 with the suspension as their reason then, since a
restart would replay the last batch off the stale state file (see
[BuzzsawLoopStale](#buzzsawloopstale)).
See [docs/loop.md](../docs/loop.md) for the loop and its metrics.

## BuzzsawLoopStale

```promql
buzzsaw_loop_last_round_success_seconds > 1200
```

**Symptom.** No round has collected and applied without error for 20
minutes, held for 5. The gauge grows from process start, so a loop that
never succeeds also trips it.

**Diagnosis.** The 1200 second threshold is deliberately below the
`/healthz` bound (three pacing intervals, 1620 seconds at the default 9
minute `--interval`). The liveness probe restarts the pod about 90 seconds
after that bound and a restart resets the gauge, so a threshold at or above
the bound could never page. Alert time is 1200 + 300 = 1500 seconds. If you
set a longer `--interval`, raise the threshold but keep it under three
intervals minus the `for` duration, or the alert is pre-empted again. A
supervised run retries a round that cannot read the forge, so a persistent
failure pages here and then restarts on the liveness probe; the restart
resets the gauge, so the alert resolves and fires again while the cause
lasts. A failure to save the guard state does not exit either: the run
suspends applying and keeps retrying the save, so it pages here without the
liveness probe ever restarting it (the probes answer 200 with the suspension
as their reason, because a restart would replay the last batch off the
stale state file). Then:

- `buzzsaw_loop_rounds_total` rising means rounds run but fail; the failed
  `round` events in the `--events` log carry the error after `cause:`
  (revoked token, forge outage, rate budget) and survive a pod recreation.
  The pod's stderr (`kubectl logs`, adding `--previous` after a restart)
  has the same error live.
- `buzzsaw_loop_state_save_errors_total` rising means the guard state
  cannot be saved (a full, read-only or detached state volume): the loop
  has suspended applying until a save succeeds, so nothing is duplicated
  while the alert fires. Fix the volume; applying then resumes on its own,
  and no restart is needed.
- `buzzsaw_loop_rounds_total` flat means the round is hung.
- `buzzsaw_loop_review_gate_errors_total` rising alone does not stall the
  loop; it only means branch updates are not held.

**Remediation.** Fix the named cause (rotate the `buzzsaw-loop-github`
token, wait out an outage or rate reset). A hung round is cleared by the
liveness restart, or `kubectl rollout restart deploy/buzzsaw-loop`.

## Kill switch engaged

**Symptom.** The pod is in `CrashLoopBackOff` and its stderr says
`loop: kill switch engaged, no action taken`. The loop exits instead of
idling when the switch is set (at startup before the metrics listener starts,
mid-run right after the round that saw it), so `buzzsaw_loop_killed` is never
scrapeable long enough to alert on. The page for this state is
[BuzzsawLoopMetricsAbsent](#buzzsawloopmetricsabsent), once the series have
been gone for 15 minutes.

**Diagnosis.** The switch is `BUZZSAW_LOOP_DISABLE=1`, the file named by
`BUZZSAW_LOOP_KILL_FILE`, or the unstick kill switch. Check the pod env and
whether the file exists on the mounted volume.

**Remediation.** If unplanned, find who set it and why before clearing.
To resume, unset the variable or remove the file; the next restart
(`kubectl rollout restart deploy/buzzsaw-loop`, or the next backoff retry)
starts rounds again. If the pause is deliberate, scale the Deployment to
zero rather than leaving it crash looping, and silence
[BuzzsawLoopMetricsAbsent](#buzzsawloopmetricsabsent) for the duration.

## BuzzsawLoopActionFailures

```promql
sum by (action) (increase(buzzsaw_loop_action_failures_total[30m])) > 0
```

**Symptom.** Applied actions of the labelled kind (`admit`, `readmit`,
`rerun-failed`, `update-branch`, `comment`, `park`) failed in the last 30
minutes, for 30 minutes running.

**Diagnosis.** Each failure is in the round report on stdout and the
`--events` log with the PR and the error (stderr carries only side-effect
warnings on actions that did apply). Common causes: a token lacking write scope for that
action, a protected branch refusing `update-branch`, or a forge outage.
A round whose actions all fail still counts as successful, so
`BuzzsawLoopStale` does not accompany this alert.
`buzzsaw_loop_action_warnings_total` counts side-effect failures on actions
that did apply.

**Remediation.** Fix the permission or wait out the outage; failed actions
are retried on later rounds. No restart needed.

## BuzzsawLoopStateFreshStart

```promql
buzzsaw_loop_state_fresh_start == 1 and buzzsaw_process_uptime_seconds < 86400
```

**Symptom.** The loop started from a missing guard state file, or moved a
corrupt one aside and started empty. Re-admit
budgets, comment and action dedupe, and the ledger were reset, so PRs may
be re-admitted past their budget and diagnosis comments repeated. The
`and` clause limits the alert to the first day, since the gauge stays 1 for
the whole run.

**Diagnosis.** On a first run this is expected. If the start log has the
error line `guard state file is corrupt`, the file existed but did not parse
(often the zero-length or partial file a node crash or power loss leaves);
its `quarantined` field names the `<path>.corrupt-<UTC stamp>` copy, kept
for diagnosis. Otherwise the state file is not on a persistent volume: check
that `--cache-dir` (or `--state`) points at the PVC mount and that the claim
is bound.

**Remediation.** Fix the volume so later restarts keep state. Watch
re-admitted and commented PRs for duplicates until the budgets refill. A
quarantined copy is never read back; once it has been looked at, delete it
from the volume so it does not accumulate.

## BuzzsawLoopEventLogErrors

```promql
increase(buzzsaw_loop_event_log_errors_total[30m]) > 0
```

**Symptom.** Writes to the `--events` history have been failing for more
than 15 minutes. Rounds keep collecting and applying, so
[BuzzsawLoopStale](#buzzsawloopstale) stays quiet and `/healthz` keeps
answering 200; the run is under-recorded while it continues.

**Diagnosis.** A failed write does not stop the run or the log: later events
are still attempted, so the history has a hole, not an end. stderr carries
the first failure and then at most one line a minute, naming the variant and
the error (disk full, volume unmounted). The history lives on the
`buzzsaw-loop-state` claim with the guard state (`--events` is
`/state/events.jsonl` in
[`deploy/buzzsaw-loop.yaml`](../deploy/buzzsaw-loop.yaml)), so the causes
are that volume, not the forge:

- Full: the log rotates at 512 MiB with two old files kept, so a full 2Gi
  claim means the bound was already lost. The dir cache sharing the claim
  (`--cache-dir /state`) carries its own byte budget
  (`BUZZSAW_DIR_CACHE_BYTES`, pinned to 256MiB by the manifest; the process
  default is 512MiB) and enforces it on every save, so suspect the events
  bound first; when
  `buzzsaw_events_rotate_failures_total` climbs alongside, rotation itself
  is failing and the size cap is not being enforced.
- Read-only or unwritable: the PVC mounted root-owned without its `fsGroup`
  (65532) permissions, or the mount is read-only or lost.

**Remediation.** Free, repair or remount the volume; the claim is
ReadWriteOnce, so the old pod must release it before a replacement can
write. Writes recover on their own once the volume accepts them, no restart
needed. The window the failures cover is missing from the history for good:
re-derive what the loop did in it from the forge state (PR comments, labels
and reruns it applied) rather than the event log, and note the gap in any
review that reads it.

## BuzzsawLoopUnreadPRs

```promql
buzzsaw_loop_unread_prs > 0
```

**Symptom.** Every round for the last 30 minutes could not read some PRs in
full, so it acted on nothing for them. Such a round still counts as
successful, so this is the failure mode every other signal misses:
`buzzsaw_loop_last_round_success_seconds` stays fresh, so `BuzzsawLoopStale`
stays quiet; no action was attempted, so `BuzzsawLoopActionFailures` stays
flat; `/healthz` answers 200, so the liveness probe never restarts the pod.
A single dropped round is transient (a slow forge moment); 30 minutes of
them is a spent budget or a persistent read failure.

**Diagnosis.** Every such round logs one WARN line to stderr
(`kubectl logs deploy/buzzsaw-loop`) naming the count and the first cause:
`some PRs could not be read and are not acted on this round`. The cause says
which of the three it is:

- `api call budget exhausted`: the round hit its per-run API call budget
  (`--budget`, default 600, or `BUZZSAW_UNSTICK_BUDGET`) before reading
  every PR. A round with more PRs than the budget covers drops the rest
  every time.
- `rate-limit floor reached (N left)`: the token the loop shares with
  serve and the queue dropped to the rate floor (default 100,
  `BUZZSAW_RATE_FLOOR`), so reads stopped rather than drain it. The loop's
  exposition carries no rate gauge of its own, so
  `BuzzsawGitHubRateExhausted` cannot catch a loop-side spent budget; this
  alert is what does.
- any other text is a failed read (a revoked token, a forge outage). The
  round report on stdout gives each unread PR's own cause in its route
  `reason` (a queued, parked or newly ejected PR shows that state there
  instead), and the WARN line repeats only the first cause. The `--events`
  log does not list unread PRs.

**Remediation.** Wait out the rate reset (the gauge drops to 0 on the next
round that reads every PR), reduce the per-round budget (`--budget`,
default 600, or `BUZZSAW_UNSTICK_BUDGET`) so the loop drains less of the
shared token between resets, or move the loop to a less-shared token
(rotate the `buzzsaw-loop-github` secret to a token nothing else uses).
When the cause is `api call budget exhausted` and the rate budget has room,
the round needs more calls than the budget covers: raise `--budget` so
every PR is read. A failed read named in the WARN line is fixed like
`BuzzsawLoopStale`'s causes: rotate a revoked token or wait out the outage.

## BuzzsawLoopMetricsAbsent

```promql
absent(buzzsaw_loop_last_round_success_seconds)
```

**Symptom.** Prometheus has had no `buzzsaw_loop_last_round_success_seconds`
sample for 15 minutes. The loop exports the series from process start, so
either the loop is not running or nothing scrapes it. Every other loop rule
is silent meanwhile. The 15 minutes is an estimate that leaves room for a
`Recreate` rollout or a single restart.

**Diagnosis.**

- `kubectl -n <hive-namespace> get deploy buzzsaw-loop` showing 0 replicas
  means someone scaled the loop down.
- A crash loop whose stderr names the kill switch is
  [Kill switch engaged](#kill-switch-engaged). Any other crash names its
  cause in `kubectl logs --previous`.
- A crash loop whose stderr reads `loop: state file <path>: state file is
  corrupt: ...` is an unparseable guard state file on an unsupervised run
  (no `--watch` with `--metrics-addr`), or a supervised run whose
  quarantine rename failed (followed by `loop: quarantining the corrupt
  state file: ...`). Otherwise a supervised run moves the file aside and
  starts empty instead. Move the file aside by hand
  (`mv <path> <path>.corrupt-manual`) and restart (after fixing the volume
  permission or mount error if the rename failed); the guards reset as in
  [BuzzsawLoopStateFreshStart](#buzzsawloopstatefreshstart).
- A running pod whose log repeats `metrics listener failed; retrying` cannot
  bind `--metrics-addr`; the error on that line says why.
- A running pod that answers `/metrics` through
  `kubectl port-forward deploy/buzzsaw-loop 9103:9103` means the collector
  lost the target: check the pod's `prometheus.io` annotations or your
  ServiceMonitor.

A pod that crash loops but is scraped for a moment on each restart resets the
15 minutes, so this rule can miss it. Pod restart alerts from your cluster
monitoring cover that case.

**Remediation.** Scale the Deployment back to 1, fix the crash or restore the
scrape; the alert clears on the first scrape that returns the series. For a
deliberate pause, silence the alert in Alertmanager for its duration. If you
do not run the loop, delete this rule from your copy of the alerts file.
