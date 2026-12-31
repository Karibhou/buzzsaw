# Runbook: buzzsaw queue failure modes

Alert rules for these failure modes ship in
[`deploy/buzzsaw-alerts.yaml`](../deploy/buzzsaw-alerts.yaml); each section
below quotes its rule's expression, so an operator without
prometheus-operator can paste it into their own stack. All series come from
the queue's `-metrics-addr` endpoint (port 9102 in
[`deploy/buzzsaw-queue.yaml`](../deploy/buzzsaw-queue.yaml)), whose pod
template carries the standard `prometheus.io` scrape annotations, so an
annotation-based collector scrapes it with no extra setup, except the
merge-pace rule at the end, whose compared series come from the serve
`/metrics` endpoint; its section says so. Every lane's
sample carries a `lane` label (an unlabelled queue running alone emits
none, and the same expressions still match). The same endpoint also serves
`GET /healthz` for readiness. It answers 503 until every lane (including
the integration lane with `-integrate`) has a successful tick within the
last three poll intervals. The liveness probe `GET /healthz?probe=liveness`
allows that same window from startup for the first tick. A queue that
keeps failing or hangs eventually fails both probes. Set `-metrics-addr`
for any supervised queue run, since the probe target exists only there. See
[docs/design-merge-queue.md](../docs/design-merge-queue.md) for the queue
design and [docs/review-readiness.md](../docs/review-readiness.md) for the
review gate.

## BuzzsawQueueTickErrors

```promql
increase(buzzsaw_queue_tick_errors_total[30m]) > 0
or
increase(buzzsaw_queue_integrate_tick_errors_total[30m]) > 0
```

**Symptom.** Reconcile ticks for the labelled lane have been returning errors
for more than 15 minutes: forge, auth, network or CI dispatch failures. PRs
stop progressing while the errors continue. A firing series with no `lane`
label under `-integrate` is the integration lane: lanes keep landing on their
own branches while nothing reaches the trunk. Its failures log as
`integrate tick failed`.

**Diagnosis.** The `-events` audit log records failed ticks as `tick` events
(rate-limited to one per minute per lane, including the `integrate` variant,
with `ok` absent and the one-line cause in `detail`) and survives pod
recreations. Every failing tick is also logged live to stderr at error
severity (leveled `key=value` lines; `BUZZSAW_LOG_LEVEL` sets the verbosity),
naming the lane and the error, so the cause tells the four failures apart: a
revoked token or bad credentials, a forge outage, a network failure, or a CI
dispatch failure. Adjacent counters narrow it down:

- `buzzsaw_queue_review_gate_errors_total` counts ticks where the review gate
  could not be read and the queue failed open; those are hive-side dashboard
  token problems, not forge problems, and they do not stall the queue.
- `buzzsaw_queue_trigger_errors_total` counts CI dispatches that failed; the
  temp branch is deleted and the batch rebuilt on a later tick, so a few are
  tolerable, a steady climb is not.
- `buzzsaw_queue_tick_panics_total{lane}` counts recovered panics in a
  lane's tick: a bug, not a forge failure, and not counted in
  `tick_errors_total`. An intermittent panic never ages the last-success
  gauge, so this counter is the only series that shows it. Report it with
  the stack from the log.
- `buzzsaw_queue_integrate_tick_panics_total` (with `-integrate`) counts
  recovered panics in the integration lane's tick: a bug, not a forge
  failure. A panic unwinds past the error recording, so it never reaches
  this alert's counters; it has its own rule, see
  [BuzzsawQueueIntegrateTickPanics](#buzzsawqueueintegratetickpanics).

**Remediation.** Fix the named cause: rotate the token or App credentials,
wait out or fix the forge outage, repair the network. The queue retries on
its own every poll interval (default 30 seconds); no restart is needed. For
a dispatch failure, check the CI listener's health before restarting
anything.

## BuzzsawQueueIntegrateTickPanics

```promql
increase(buzzsaw_queue_integrate_tick_panics_total[30m]) > 0
```

**Symptom.** With `-integrate`, the integration lane's tick has panicked and
been recovered in the last 30 minutes. A panic is a buzzsaw bug, not a forge
failure, and it leaves every other signal green by construction: it unwinds
past the error recording, so it never reaches
`buzzsaw_queue_integrate_tick_errors_total` and
[BuzzsawQueueTickErrors](#buzzsawqueuetickerrors) stays flat for it; the
loop recovers the panic, logs it and retries the tick, and the next tick
usually succeeds, so `buzzsaw_queue_integrate_last_tick_success_seconds`
keeps refreshing and [BuzzsawQueueStuck](#buzzsawqueuestuck),
[BuzzsawQueueStuckAcrossRestarts](#buzzsawqueuestuckacrossrestarts) and
`/healthz` stay green while the counter climbs. Which lane tips sat
unmerged depends on which ticks panicked: a tip only the panicked tick was
carrying stays on its `BASE-lane-i` branch while everything reads healthy.
The series is label-free, so the scrape target (the queue's `-metrics-addr`
endpoint) says which run owns it.

**Diagnosis.** stderr logs `integrate tick panicked` at error severity with
the panic value and the stack, and the stack is the evidence a bug report
needs. Read, in order:

- The stack and the lines before it name the tick's action that panicked
  (an orphan cleanup, a build start or a build check).
- `buzzsaw_queue_integrate_tick_errors_total` climbing alongside means the
  lane is failing its ticks outright too; diagnose it as
  [BuzzsawQueueTickErrors](#buzzsawqueuetickerrors) first, since a forge
  outage can panic a tick through an unhandled nil, but the error lines
  name the cause.
- The counter's climb rate against the poll interval (default 30 seconds)
  says how much integration work is being lost: a panic on every tick means
  nothing reaches the trunk at all, and
  [BuzzsawQueueLaneNotIntegrating](#buzzsawqueuelanenotintegrating) or
  [BuzzsawQueueMergesStalled](#buzzsawqueuemergesstalled) eventually fires
  alongside.

**Remediation.** Report the bug with the stack from the log. No restart is
needed: the loop recovers each panic and retries, and once the bug is fixed
the lane integrates the tips waiting on their lane branches again. If lane
tips must reach the trunk before the fix lands, push the trunk into the
lane branch or merge the tip by hand as
[BuzzsawQueueLaneNotIntegrating](#buzzsawqueuelanenotintegrating)
describes; do not scale the queue down for this, which stops every lane.

## BuzzsawQueueStuck

```promql
buzzsaw_queue_last_tick_success_seconds > 1800
or
buzzsaw_queue_integrate_last_tick_success_seconds > 1800
```

**Symptom.** No tick has returned without an error for 30 minutes. An idle
queue keeps this gauge near the poll interval (default 30 seconds); a stuck
one grows it without bound, which is why the design doc says to alert on it.

**Diagnosis.** The gauge rises while every tick fails, and the two big
no-error stall modes are a spent rate budget and a revoked App token. In
order:

- `buzzsaw_queue_forge_rate_remaining` at or near zero with a distant
  `buzzsaw_queue_forge_rate_reset_seconds` means every API call is waiting
  for the reset, up to 15 minutes each, with no tick error. A wait longer
  than 30 seconds logs one line naming the wait and the reset time.
- `buzzsaw_queue_tick_errors_total` growing at the same time means the stall
  is an erroring forge, not a rate wait; see
  [BuzzsawQueueTickErrors](#buzzsawqueuetickerrors).
- Neither moving means the process itself is wedged or stopped: check that
  the queue process is running and scraping, and that the metrics endpoint
  is not serving a stale target.

The 1800 second threshold is an estimate (60 poll intervals); tune it to the
poll interval your run uses. After three poll intervals without a
successful tick, both probes return 503. The readiness probe removes the
pod from service and the liveness probe triggers a restart, typically
within minutes of the gauge starting to climb.

**Remediation.** Wait out a close reset, or move the queue to a less-shared
token when the budget is spent by other automation. Rotate a revoked App
token (`-app-id` credentials) and restart the run; the queue re-admits open
PRs from the forge state. Do not raise the poll interval to make the gauge
quieter.

## BuzzsawQueueStuckAcrossRestarts

```promql
count_over_time((buzzsaw_queue_last_tick_success_seconds > 90)[1h:30s]) >= 10
or
count_over_time((buzzsaw_queue_integrate_last_tick_success_seconds > 90)[1h:30s]) >= 10
```

**Symptom.** The queue has spent at least ten 30 second samples (5 minutes
of evaluated time) past the `/healthz` bound inside the last hour, spread
over any number of restarts. Under the shipped
[`deploy/buzzsaw-queue.yaml`](../deploy/buzzsaw-queue.yaml) liveness probe
this is the alert that pages for a wedged queue: `/healthz` answers 503
after 3 poll intervals without a successful tick (90 seconds at the default
`-poll 30s`), the kubelet restarts the container after roughly 3 minutes at
the default probe settings, and `buzzsaw_queue_last_tick_success_seconds`
counts from process start when no tick has succeeded, so every restart
resets it and [BuzzsawQueueStuck](#buzzsawqueuestuck) never reaches its 30
minute bound. This rule counts the past-bound samples instead of the gauge
value, so the restart loop cannot hide the stall.

**Diagnosis.** The 90 second bound is 3 times the default `-poll 30s`, the
same multiple `/healthz` uses; a run with a longer `-poll` needs 3 times
its own interval, or a healthy idle queue (gauge near the poll interval)
trips the rule. The count uses a 30 second subquery step and a 1 hour
window, so it survives both the pod downtime between restarts and the
target being absent from scrape results while the pod is down. Confirm the
restart loop first: a rising restart count on the pod
(`kubectl get pod -l app=buzzsaw-queue`) and `/healthz` answering 503 while
the pod is up. Then diagnose the stall itself exactly as
[BuzzsawQueueStuck](#buzzsawqueuestuck) does: a spent rate budget, a revoked
App token, or a hung process. A steady gauge near the poll interval and one
short excursion past the bound fire neither this rule nor
BuzzsawQueueStuck.

**Remediation.** Fix the underlying stall with the
[BuzzsawQueueStuck](#buzzsawqueuestuck) remediation: wait out a close rate
reset, move to a less-shared token, or rotate the App credentials. The
restarts stop on their own once a tick succeeds again; there is nothing to
restart by hand. The alert itself can keep firing for up to an hour after
recovery, until the past-bound samples leave the window. If the run uses a
longer `-poll`, recompute the bound as 3 times that interval before reading
this alert as a stall.

## BuzzsawQueueLaneNotIntegrating

```promql
buzzsaw_queue_integrate_skipped_lanes > 0
```

**Symptom.** With `-integrate`, at least one lane tip has conflicted or failed
CI on its own, and that lane has not reached the trunk for 30 minutes. PRs the
lane merged are on `BASE-lane-i` but not on the trunk. The other lanes keep
integrating and ticks still succeed, so no other alert fires.

**Diagnosis.** stderr logs `integration skips lane until it moves` at warn
severity with the lane, the tip and the cause (a merge conflict with the
trunk, or the failed build's detail), once for each tip given up on.

**Remediation.** Push a fix or a revert to the named lane branch, or merge the
trunk into it to resolve a conflict. A skipped tip is not retried until the
lane moves; if the failure was a CI flake, restarting the queue retries it.
The gauge falls once the lane reaches the trunk.

## BuzzsawQueueReviewGateFailingOpen

```promql
increase(buzzsaw_queue_review_gate_errors_total[5m]) > 0
```

**Symptom.** The labelled lane has been unable to read the review gate for 15
minutes. The queue fails open, so it batches PRs without checking their
required reviews. Ticks still succeed, so neither the tick alerts nor
`/healthz` notices. A single failed read clears from the 5 minute window
before the alert can fire. Only queues run with `-hive-url` have a gate.

**Diagnosis.** stderr logs `review gate unreadable, queue failed open` at warn
severity with the lane and the cause, at most once a minute: a missing or
invalid dashboard token, hive down, or a timeout. The "Gate fail-open" column
of `buzzsaw queue report -events queue.jsonl` counts the outage's gate events.

**Remediation.** Restore the dashboard token or hive; the gate is read again
on the next tick with no restart. If PRs must not land unreviewed meanwhile,
stop the queue (`kubectl scale deploy/buzzsaw-queue --replicas=0`). Then check
the PRs that landed during the outage for their required reviews.

## BuzzsawQueueMergesStalled

```promql
buzzsaw_queue_queued > 0
and on(lane) (increase(buzzsaw_queue_landed_total[6h]) == 0)
```

**Symptom.** The labelled lane holds admitted, unheld PRs
(`buzzsaw_queue_queued`) while nothing has landed for 6 hours.

**Diagnosis.** Review waits are the benign cause and the first thing to rule
out: with `--hive-url` the queue waits for reviews without ejecting, so a
lane whose PRs all wait for reviewers lands nothing by design. Read, in
order:

- `buzzsaw_queue_review_pending` and `buzzsaw_queue_review_throttled`:
  PRs waiting for reviews, and the subset held back by reviewer headroom.
  `buzzsaw_queue_review_oldest_wait_seconds` names how long the oldest has
  waited.
- `buzzsaw_queue_red_batches_total`, `buzzsaw_queue_bisects_total` and
  `buzzsaw_queue_ejected_total` moving means CI is red and the queue is
  working through it; the red PRs, not the queue, need attention.
- With `-integrate`, `buzzsaw_queue_integrate_conflicts_total` climbing
  means lanes whose changes overlap conflict at integration; those PRs need
  a rebase or routing change, not a queue fix.
- `buzzsaw_queue_event_log_errors_total` non-zero means the run's audit
  trail has a hole in it and `queue report` under-reports; see
  [BuzzsawQueueEventLogErrors](#buzzsawqueueeventlogerrors) for the volume
  repair and the re-derivation.

Then summarise the lane directly: `buzzsaw queue report -events queue.jsonl`
folds the event log into per-lane columns, including the "Gate fail-open"
column for review gate outages.

The 6 hour window is an estimate; a lane that lands large batches slowly may
need a longer one. If reviews are the cause, this alert is information, not
an outage: add reviewers or lower the admission rate instead of restarting
the queue.

**Remediation.** Review waits: assign reviews (the review gauges fall as
heads are reviewed). Red CI: fix or eject the failing PRs. Integration
conflicts: rebase the conflicting lane's PRs. A queue that is genuinely
wedged shows up as [BuzzsawQueueStuck](#buzzsawqueuestuck) first; use that
runbook before touching this one.

## BuzzsawMergePaceBelowLine

```promql
(buzzsaw_panel_merges_per_hr < buzzsaw_panel_pace_avg_per_hr)
and on() (max(buzzsaw_queue_queued) > 0)
```

**Symptom.** The labelled repo's window merge rate has been below the site's
pace line for 30 minutes while the queue holds admitted PRs: the degraded
state serve SLO objective 5 ([docs/slo.md](../docs/slo.md)) defines.
Unlike [BuzzsawQueueMergesStalled](#buzzsawqueuemergesstalled), which needs
a lane holding PRs with zero landings for 6 hours, this rule fires while PRs
are still landing, just below the line, so the stall, tick and error alerts
all stay green. The two compared series come from the serve `/metrics`
endpoint, the one exception in this runbook: `buzzsaw_panel_merges_per_hr`
is the window rate the panel computed and `buzzsaw_panel_pace_avg_per_hr`
the pace line its `pace` object carries (28.5 per hour on average for the
default 250k profile, 86 at peak). The gate reads this endpoint's
`buzzsaw_queue_queued`, collapsed over lanes by `max()` and joined with
`on()` because the rate carries a `repo` label and the gate a `lane` label,
with none in common.

**Diagnosis.** Read the scoreboard first:
`GET /v1/panel?repo=OWNER/REPO` carries `last_1h_per_hr` and `last_6h_per_hr`
(the trailing rates, which move faster than the window average the rule
reads), `pct_of_avg_pace` (the rule's comparison as a percentage) and
`gap_to_avg_per_hr` (how far below the line, in merges per hour). Then tell
the three causes apart:

- Review waits: `buzzsaw_queue_review_pending` and
  `buzzsaw_queue_review_throttled` name PRs waiting for reviewers, and
  `buzzsaw_queue_review_oldest_wait_seconds` how long the oldest has waited.
  A lane whose PRs all wait for reviews lands below the line by design.
- A stuck batch or lane: landings slowed by red CI, integration conflicts or
  a spent rate budget surface as
  [BuzzsawQueueMergesStalled](#buzzsawqueuemergesstalled) or
  [BuzzsawQueueLaneNotIntegrating](#buzzsawqueuelanenotintegrating); use
  those runbooks, this alert only says the rate is low.
- Supply below the line: the window rate cannot exceed the rate PRs are
  opened at. Objective 5's caveat measures Hive itself below the line for
  exactly this reason (6.33 merges per hour against 28.5, with PR supply
  below it; see [docs/slo.md](../docs/slo.md)). Compare `last_1h_per_hr`
  against recent PR opens; when supply is the cause, this alert is
  information about the target, not an outage.

`buzzsaw queue report -events queue.jsonl` summarises the landing pace per
lane (merges per hour, admit to land p50 and p90) alongside. The 30 minute
hold rides out review waits and batch cadence, mirroring
[BuzzsawQueueMergesStalled](#buzzsawqueuemergesstalled)'s hold, and the pace
line itself is an estimate, the profile constant the panel carries.

**Remediation.** Review waits: assign reviews, and the review gauges fall as
heads are reviewed. A stuck batch or lane: follow the
[BuzzsawQueueMergesStalled](#buzzsawqueuemergesstalled) or
[BuzzsawQueueLaneNotIntegrating](#buzzsawqueuelanenotintegrating)
remediation. Supply below the line: nothing to fix on the queue, which
cannot merge more than senders offer.

**No-queue shape.** With the queue at 0 replicas (the deployment shape
objective 5's caveat documents, where merges proceed outside the queue), the
gate series does not exist and this rule cannot fire. The pace gauges are
exported regardless, so a site in that shape can write its own gate (for
example on open PR supply) against them; no exported series yet captures
mergeable PRs waiting outside the queue, which is why the shipped rule stops
at the queue-offered shape.

## BuzzsawQueueEventLogErrors

```promql
increase(buzzsaw_queue_event_log_errors_total[30m]) > 0
```

**Symptom.** Writes to the `-events` audit trail have been failing for more
than 15 minutes. Ticks keep succeeding by design, so no tick alert fires and
`/healthz` keeps answering 200; the run is recorded nowhere while the
counter climbs, and `queue report` under-reports it. The gap surfaces here
rather than in an incident review.

**Diagnosis.** A failed write does not stop the run or the log: later events
are still attempted, so the trail has a hole, not an end. stderr carries the
first failure and then at most one line a minute
(`<variant> events: <error>`), naming the error. The causes are the events
volume, not the forge:

- Full: compare `buzzsaw_queue_event_log_bytes_total`'s growth against the
  2Gi `buzzsaw-queue-events` claim. Rotation bounds the log to 1536 MiB
  (512 MiB per file, two old files kept), so a full claim means the bound
  was already lost.
- `buzzsaw_events_rotate_failures_total` climbing alongside means rotation
  itself is failing, so the size cap is not being enforced and the log grows
  past it; a write failure often follows.
- Read-only or unwritable: the PVC mounted root-owned without its `fsGroup`
  (65532) permissions, or the mount is read-only.

**Remediation.** Free, repair or remount the volume; the claim is
ReadWriteOnce, so the old pod must release it before a replacement can
write. Writes recover on their own once the volume accepts them, no restart
needed. The window the failures cover is missing from the trail for good:
re-derive what landed in it from the forge state (merged PRs, their labels
and check runs) rather than `queue report`, and note the gap in any
incident review that reads the trail.

## BuzzsawQueueLandCommentErrors

```promql
sum by (lane) (increase(buzzsaw_queue_land_comment_errors_total[30m])) > 0
```

**Symptom.** Merge notice comments on landed PRs have been failing to post
for more than 15 minutes. A landing is a fast-forward of the base branch,
not a PR merge, so the "Merged by buzzsaw queue in <sha>." comment is the
only trace the queue leaves on a PR; while this counter climbs, PRs keep
landing (`buzzsaw_queue_landed_total` rises), ticks keep succeeding and
`/healthz` keeps answering 200, so every other queue alert stays green and
each merged PR from the window carries no record of how or why it merged.

**Diagnosis.** A failed notice does not roll the landing back: the base
branch already moved, so the failure is only counted and logged. stderr
carries one line per lost notice at error severity
(`<variant> merge notice on PR #<number>: <error>`), the event log records
a `comment` event with ok false next to the land event of its batch, and
`queue report` folds the window into its "Comments lost" column, so all
three name the affected PRs. The causes are the comment write itself, not
the merge:

- Token scope: the queue's token lost the pull-request comment write
  permission (a permissions change on the bot or GitHub App behind
  `-app-key-file`). Every landing on every lane loses its notice while
  merges keep succeeding.
- Forge side: the comment API failing (an outage, or a rate limit; a
  spent budget also shows in `buzzsaw_queue_forge_rate_remaining` and
  pages as [BuzzsawGitHubRateExhausted](serve.md#buzzsawgithubrateexhausted)
  before it reaches here).

**Remediation.** Restore the token's comment write scope, or wait out the
forge outage; notices recover on their own on the next landings, no
restart needed. The PRs merged inside the window keep no notice for good:
the event log's failed `comment` events and the "Comments lost" column of
`queue report` name them, so post the notice on each by hand (the batch's
land event carries the short sha) or note the gap in review when the
merge's provenance matters.

## BuzzsawEventLogRotateFailures

```promql
increase(buzzsaw_events_rotate_failures_total[30m]) > 0
```

**Symptom.** Rotating or pruning the `-events` audit trail has been failing
for more than 15 minutes. Writes keep succeeding in the current file, so
[BuzzsawQueueEventLogErrors](#buzzsawqueueeventlogerrors), the tick and
round alerts and `/healthz` all stay green while the
`-events-rotate-bytes` and `-events-rotate-keep` caps go unenforced and the
log grows past its 1536 MiB bound (512 MiB per file, two old files kept).

**Diagnosis.** The series is label-free and carries no command prefix (one
process has one event log, whichever command opened it), so this one rule
covers the queue, the loop and unstick. Find the owner by checking which
`-metrics-addr` endpoint carries the climbing series: `:9102` is the queue,
`:9103` the loop or unstick. stderr names the error (at most one line a
minute). The causes are on the events volume:

- Permissions: the PVC mounted root-owned without its `fsGroup` (65532), so
  the process can append to the open file but not create or rename siblings.
- A read-only mount of the directory, or a rename target that conflicts
  with an existing path.
- Growth: compare `buzzsaw_queue_event_log_bytes_total`'s growth against the
  2Gi claim to estimate how long until the volume is full.

**Remediation.** Repair the volume or its permissions; rotation recovers on
the next write that crosses the cap, no restart needed. Do this before the
volume fills: the loop's events file shares the 2Gi `buzzsaw-loop-state`
claim with the guard state, so a full volume there can stop guard-state
persistence and force the from-scratch rebuild described under
[BuzzsawLoopStateFreshStart](loop.md#buzzsawloopstatefreshstart). Once rotation works, remove any surplus old files by
hand if space is short.

## BuzzsawTokenMintFailures

```promql
increase(buzzsaw_token_mints_total{result="error"}[30m]) > 0
```

**Symptom.** A queue authenticating as a GitHub App (`-app-key-file`) has
failed to mint an installation token at least once in the last 30 minutes,
held for 15 minutes. The series is written only once a token has been
requested, so a queue on a plain token secret never carries it. Two shapes
reach this rule:

- A transient failure (mint endpoint 5xx, network timeout) inside the
  10 minute renewal window. The queue serves the still-valid cached token,
  so ticks keep succeeding, `/healthz` answers 200 and every other queue
  alert stays green. If the mints keep failing, the cached token expires and
  [BuzzsawQueueTickErrors](#buzzsawqueuetickerrors) follows with nothing in
  it pointing at the auth path.
- A credential break: GitHub answered 401, 403 or 404 on an installation
  endpoint (rotated or wrong App key, suspended or uninstalled
  installation). Ticks fail at once, so the tick error alert fires too; this
  rule is what says the cause is the App credentials rather than a flaky
  forge.

**Diagnosis.** stderr carries `ghapp: installation token mint failed:
<error>` on the first failure of a run of failures and
`ghapp: installation token mint recovered` once a mint succeeds again, so
the log names the error and tells you whether the run has ended. Then read
the adjacent series on the same `:9102` endpoint:

- `buzzsaw_token_expiry_seconds` is the time left on the cached token
  (measured at exposition, negative when none is cached). A positive value
  that keeps falling while the error counter climbs is the transient shape:
  the queue is serving on borrowed time, and the value is how much is left.
  A negative value means no valid token is cached and ticks are failing.
- `buzzsaw_token_mints_total{result="ok"}` rising again after the errors
  means the endpoint recovered on its own.
- An error naming `credential rejected` is the credential shape; retrying
  will not fix it.

**Remediation.** For a credential break, fix the App side: check the App's
installation on the repository is present and not suspended, and that the
key mounted at `-app-key-file` (the `buzzsaw-queue-app-key` secret in
[`deploy/buzzsaw-queue.yaml`](../deploy/buzzsaw-queue.yaml)) is a current
private key of the App id the queue is given. After rotating the key,
update the secret and restart the pod so it reads the new file. For a
transient failure, check GitHub status and the pod's egress; the queue
retries the mint on every tick and recovers on its own, no restart needed.
Act before `buzzsaw_token_expiry_seconds` reaches zero, after which ticks
fail until a mint succeeds.

## BuzzsawQueueMetricsAbsent

```promql
absent(buzzsaw_queue_last_tick_success_seconds)
```

**Symptom.** Prometheus has had no `buzzsaw_queue_last_tick_success_seconds`
sample for 15 minutes. The queue exports the series from process start, with
or without lanes, so either the queue is not running or nothing scrapes it.
Every other queue rule is silent meanwhile, including
[BuzzsawQueueStuckAcrossRestarts](#buzzsawqueuestuckacrossrestarts), which
needs samples from between restarts. The 15 minutes is an estimate that
leaves room for a `Recreate` rollout or a single restart.

**Diagnosis.** Rule out a deliberate pause first:

- `kubectl -n <namespace> get deploy buzzsaw-queue` showing 0 replicas means
  someone scaled the queue down, which is the documented way to pause it
  ("Stop or pause the queue" in
  [`deploy/README.md`](../deploy/README.md)).
- A pod that is pending or in a crash loop names its cause in
  `kubectl describe pod` or `kubectl logs --previous`.
- A running pod whose log repeats `metrics listener failed; retrying` cannot
  bind `-metrics-addr`; the error on that line says why.
- A running pod that answers `/metrics` through
  `kubectl port-forward deploy/buzzsaw-queue 9102:9102` means the collector
  lost the target: check the pod's `prometheus.io` annotations or your scrape
  job.

A pod that crash loops but is scraped for a moment on each restart resets the
15 minutes, so this rule can miss it. Pod restart alerts from your cluster
monitoring cover that case.

**Remediation.** For a deliberate pause, silence this alert in Alertmanager
for as long as the pause should last, so it pages again if the queue is not
brought back. Otherwise scale the Deployment back to 1, repair the crash or
restore the scrape; the alert clears on the first scrape that returns the
series. A site that keeps the queue at 0 replicas, or does not run it, should
delete this rule from its copy of the alerts file rather than hold a
permanent silence.
