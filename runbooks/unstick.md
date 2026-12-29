# Runbook: buzzsaw unstick loop failure modes

Alert rules for these failure modes ship in
[`deploy/buzzsaw-alerts.yaml`](../deploy/buzzsaw-alerts.yaml); each section
below quotes its rule's expression, so an operator without
prometheus-operator can paste it into their own stack. They cover a
supervised `buzzsaw unstick --apply --loop` run, and all series come from its
`--metrics-addr` endpoint. No deploy manifest ships for unstick, so point your
collector at that address yourself. The readiness probe `GET /healthz`
requires a successful round within three pacing intervals. For liveness,
use `GET /healthz?probe=liveness` to allow that window from startup until
the first successful round. See
[docs/unstick.md](../docs/unstick.md) for the command and its metrics.

An unstick run differs from the [loop](loop.md) in how long it lives, which
limits what these alerts can see:

- A round that fails to collect or apply ends the process with exit 1.
- A run also ends, with exit 0, once no further batch is planned, or after
  100 rounds. A small backlog can finish after one round.
- Every start resets the counters and gauges, and whatever the last round
  recorded is lost if no scrape lands before the exit. The round report on
  stdout and the `--events` log keep it.

Keep restart alerts from your cluster monitoring on the supervisor as well:
a run that fails soon after each start and is scraped in between trips none of
the rules below.

## BuzzsawUnstickStale

```promql
buzzsaw_unstick_last_round_success_seconds > 1200
```

**Symptom.** No round has collected and applied without error for 20
minutes, held for 5. The gauge grows from process start.

**Diagnosis.** A failed round ends the process, so a live run past the bound
is usually hung in a round. The 1200 second threshold is deliberately below
the `/healthz` bound (three pacing intervals, 1620 seconds at the default 9
minute `--interval`): a liveness restart resets the gauge, so a threshold at
or above the bound could never page. Alert time is 1200 + 300 = 1500 seconds.
If you set a longer `--interval` (or `BUZZSAW_UNSTICK_INTERVAL`), raise the
threshold but keep it under three intervals minus the `for` duration, or the
alert is pre-empted again. Then read the run's stderr for the last thing it
logged, such as a long rate-limit wait.

**Remediation.** Wait out a rate reset or a forge outage. A hung round is
cleared by the liveness restart, or by restarting the run under its
supervisor.

## Kill switch engaged

**Symptom.** The run exits with
`unstick: kill switch engaged, no action taken`, and a supervisor that
restarts it sees it fail again at startup, before the metrics listener
starts. `buzzsaw_unstick_killed` is therefore not a reliable signal to alert
on. The page for this state is
[BuzzsawUnstickMetricsAbsent](#buzzsawunstickmetricsabsent), once the series
have been gone for 15 minutes.

**Diagnosis.** The switch is `BUZZSAW_UNSTICK_DISABLE=1` or the file named by
`BUZZSAW_UNSTICK_KILL_FILE`. Check the run's environment and whether the file
exists.

**Remediation.** If unplanned, find who set it and why before clearing. To
resume, unset the variable or remove the file and start the run. If the pause
is deliberate, stop the supervisor rather than leaving the run failing, and
silence [BuzzsawUnstickMetricsAbsent](#buzzsawunstickmetricsabsent) for the
duration.

## BuzzsawUnstickActionFailures

```promql
sum by (action) (increase(buzzsaw_unstick_action_failures_total[30m])) > 0
```

**Symptom.** Applied actions of the labelled kind (`merge`, `rerun-failed`,
`update-branch`) failed in the last 30 minutes, for 30 minutes running.

**Diagnosis.** Each failure is in the round report on stdout (`applied`, with
status `error`) and the `--events` log with the PR and the error. Common
causes: a token lacking write or merge rights for that action, a protected
branch refusing it, or a forge outage. A `merge` refused because the head
moved or the PR is no longer merge-ready also counts; on its own that is a
race with a push, not a fault. A round whose actions all fail still counts as
successful, so `BuzzsawUnstickStale` does not accompany this alert.

**Remediation.** Fix the permission or wait out the outage; a later round
plans the PR again if it still qualifies. No restart needed.

## BuzzsawUnstickUnreadPRs

```promql
buzzsaw_unstick_unread_prs > 0
```

**Symptom.** Every round for the last 30 minutes could not read some PRs in
full, so it acted on nothing for them. Such a round still counts as
successful: `BuzzsawUnstickStale` stays quiet, no action was attempted so
`BuzzsawUnstickActionFailures` stays flat, and `/healthz` answers 200.

**Diagnosis.** Every such round logs one `WARN` line to stderr naming the
count and the first cause:
`some PRs could not be read and are not acted on this round`. The cause says
which of the three it is:

- `unstick: API call budget exhausted`: the round hit its API call budget
  (`--budget`, default 600, or `BUZZSAW_UNSTICK_BUDGET`) before reading every
  PR. A backlog that needs more calls than the budget drops PRs every round.
- `unstick: API rate-limit floor reached`: the token dropped to the rate
  floor (default 100, `BUZZSAW_RATE_FLOOR`), so reads stopped rather than
  drain it. The report's `budget.stopped` gives the calls left. The run's
  exposition carries no rate gauge, so this alert is what reports it.
- any other text is a failed read (a revoked token, a forge outage). The
  round report on stdout gives each unread PR's own cause in its `reason`.
  The `--events` log does not list unread PRs.

A restart that leaves the series absent or at 0 for a scrape restarts the 30
minutes, so a run that finishes quickly each time may not reach them; watch
for the `WARN` line in its log.

**Remediation.** Wait out the rate reset (the gauge drops to 0 on the next
round that reads every PR), lower `--budget` so the run drains less of a
shared token between resets, or give it a token nothing else uses. When the
cause is the call budget and the rate limit has room, raise `--budget`. A
failed read is fixed at its source: rotate a revoked token or wait out the
outage.

## BuzzsawUnstickEventLogErrors

```promql
increase(buzzsaw_unstick_event_log_errors_total[30m]) > 0
```

**Symptom.** Writes to the `--events` history have been failing for more than
15 minutes. Rounds keep collecting and applying, so
[BuzzsawUnstickStale](#buzzsawunstickstale) stays quiet and `/healthz` keeps
answering 200; the run is under-recorded while it continues.

**Diagnosis.** A failed write does not stop the run or the log: later events
are still attempted, so the history has a hole, not an end. stderr carries
the first failure and then at most one line a minute, naming the variant and
the error. Check the volume holding the `--events` file:

- Full: the log rotates at 512 MiB with two old files kept. When
  `buzzsaw_events_rotate_failures_total` climbs alongside, rotation itself is
  failing and the size cap is not being enforced.
- Read-only or unwritable: wrong ownership or permissions for the user the
  run uses, or the mount is read-only or lost.

**Remediation.** Free, repair or remount the volume. Writes recover on their
own once it accepts them, no restart needed. The window the failures cover is
missing from the history for good: re-derive what the run did in it from the
forge state (merges, updated branches and reruns), and note the gap in any
review that reads the log.

## BuzzsawUnstickMetricsAbsent

```promql
absent(buzzsaw_unstick_last_round_success_seconds)
```

**Symptom.** Prometheus has had no
`buzzsaw_unstick_last_round_success_seconds` sample for 15 minutes. The run
exports the series from process start, so either it is not running or nothing
scrapes it. Every other unstick rule is silent meanwhile.

**Diagnosis.**

- The run finished: exit 0 means no further batch was planned or it reached
  100 rounds. This rule suits only a run its supervisor starts again.
- The run keeps failing: its stderr names the cause (revoked token, forge
  outage, a missing `--ack-owner` for a governed profile, or the
  [kill switch](#kill-switch-engaged)).
- The process is up but its log repeats `metrics listener failed; retrying`:
  it cannot bind `--metrics-addr`; the error on that line says why.
- The process is up and answers `/metrics` directly: the collector lost the
  target, so check the scrape configuration.

**Remediation.** Start the run, fix the failure or restore the scrape; the
alert clears on the first scrape that returns the series. For a deliberate
pause, silence the alert in Alertmanager for its duration. If you run no
supervised unstick loop, including when you run `--loop` by hand until it
finishes, delete this rule from your copy of the alerts file.
