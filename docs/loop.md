# buzzsaw loop

`buzzsaw loop` closes the circuit between `unstick` (docs/unstick.md) and the merge queue (docs/design-merge-queue.md). It is deterministic Go with no agents. It reuses the unstick classifier and executor and the queue label contract; the queue core is unchanged.

```
            ready / fixed / infra cleared
   unstick ---------------------------------> queue admit (label)
      ^                                            |
      |   ejected: infra vs real failure,          |
      +------- recommended action, comment, <------+
               label, re-admit when fixed
```

## Usage

```sh
buzzsaw loop --repo OWNER/REPO --profile hive            # dry run, read only
buzzsaw loop --repo OWNER/REPO --profile hive --apply --ack-owner hive    # allowlisted writes, one paced batch
buzzsaw loop --repo OWNER/REPO --profile hive --apply --ack-owner hive --watch
```

Dry run is the default and never writes to the forge or to the state file. `--apply` runs step 0 of the paced plan only; `--watch` repeats it every interval until nothing more is planned. With `--metrics-addr` the run is treated as supervised: it keeps watching while idle, and retries after one interval when a round cannot read the forge or save its guard state, so `/healthz` and `/metrics` stay up and show the failure. It ends on a signal, the kill switch or a failure to write the report. The loop never merges. The queue owns merging.

The loop needs a forge adapter that can label PRs, and only GitHub has one so far, as for `unstick` (see the forge matrix in the README). Other forges are rejected at flag validation with the gap named, and the merge queue still serves them.

The `hive` profile is governed: it names `hive` as the governor that owns red and merge management (see "Ownership" in docs/unstick.md). `--apply` on a governed profile must acknowledge that governor by name with `--ack-owner hive`, or every unstick-side action is skipped; see the ownership acknowledgement bullet under Safety.

## Routing

The queue label defaults to `queue` (`--queue-label`) and the ejection label to `queue/failed` (`--failed-label`), both from the queue policy. A PR is ejected when it carries the failed label.

| PR state | Loop action | Direction |
|---|---|---|
| open, merge ready | `admit` (source `ready`, or `fixed` if the loop touched it earlier) | to-queue |
| open, infra stale or stale branch | `rerun-failed` or `update-branch`, once per head | unstick |
| ejected, first sighting | `observe`: record head and time, start cool-down | to-unstick |
| ejected, merge ready | `readmit` (source `green-alone` or `fixed`) | to-queue |
| ejected, infra stale or stale branch | `rerun-failed` or `update-branch` | to-unstick |
| ejected, pending, unknown or base broken | `wait` | to-unstick |
| ejected, real failure, conflict | `comment` plus `buzzsaw/needs-author`, once per class and head | to-unstick |
| ejected, readmits reached the cap | `park`: label `buzzsaw/loop-parked`, comment once | to-unstick |
| queued (queue label, no failed label) | none | in-queue |
| needs-human, hold, or parked | skipped | unstick |

The loop admits by adding the one queue label, and treats any PR that carries it, without the failed label, as `in-queue`. That label therefore has to be one `queue run` admits on:

- `queue run -label NAME` (no label profile or admit list): run the loop with `--queue-label NAME`.
- `queue run -admit-any-labels` or `-label-profile hive`: the loop's label must be in the any-of list, which replaces `-label`. The `hive` profile lists only the Hive stage labels, so add `-admit-any-labels stage/010-actionable,stage/020-claimed,queue` to keep those two and admit the loop's default label.
- `queue run -admit-labels`: a PR needs every listed label, and this list replaces both `-label` and the any-of list. The loop adds only one, so it can admit a PR on its own only when the list is that single label.

Otherwise the loop's label does not admit the PR, yet later rounds still report it as `in-queue`. `queue run` has no flag for the ejection label, so leave `--failed-label` at `queue/failed`.

Re-admission adds the queue label first and then removes the failed label. If the second call fails the PR still carries the failed label, so it is never admitted by accident.

Removing the `buzzsaw/needs-author` label and posting the re-admit comment are side effects of a re-admission: if one fails, the re-admission still reports `applied`, and the failure is recorded in that action's `warnings` list in the round report and logged as one timestamped stderr line instead of being discarded.

## Guards

| Guard | Default | Env |
|---|---|---|
| Max re-admits per PR | 2 | `BUZZSAW_LOOP_MAX_READMITS` (`--max-readmits`); a value that is not a positive integer keeps the default and logs one WARN line |
| Cool-down after an ejection or touch | 30m | `BUZZSAW_LOOP_COOLDOWN` (`--cooldown`); a value that is not a positive Go duration keeps the default and logs one WARN line |
| Parking | after the cap | a human removing `buzzsaw/loop-parked` resets the count |
| One comment per class and head | always | none |
| One rerun or update per head | always | none |

The cool-down applies to an unchanged head. A new head from the author skips it, because that is a real fix. Together these stop ping-pong: a PR that keeps failing in batch is re-admitted at most the cap number of times, then parked for a human.

## Safety

- Kill switch: `BUZZSAW_LOOP_DISABLE=1`, a file named by `BUZZSAW_LOOP_KILL_FILE`, or the unstick kill switch. It is checked before every write.
- Ownership acknowledgement: a profile that names a governor with `ownership` (the `hive` profile names `hive`) needs that governor acknowledged by name before `--apply` will run its unstick-side actions: `--ack-owner NAME`, or `BUZZSAW_UNSTICK_ACK_OWNER=NAME`. Without the acknowledgement `rerun-failed` and `update-branch` are refused by the unstick executor and come back as `skipped` with detail `ownership not acknowledged, no action taken`, once per action in the round report; there is no error at startup. The queue-side actions (`admit`, `readmit`, `comment`, `park`) are executed by the loop's host and still apply. The acknowledgement is deliberate and explicit, the same shape as the kill switch (docs/unstick.md).
- Allowlist: `--allow` (default `admit,readmit,rerun-failed,update-branch,comment,park`). Every action is checked against it before it runs. The rules profile must also allow `rerun-failed` and `update-branch` for the unstick executor.
- Admit and re-admit are revalidated against fresh PR state immediately before the write.
- Pacing reuses the unstick batch size, interval and budget (`--batch`, `--interval`, `--budget`).
- REST only. The open PR list is fetched once and shared with the classifier. The rate limit floor of unstick applies.
- Stage 3 of the queue is not enabled by this command. Using `--apply` on a live repository is a separate, deliberate decision.

## State

Guard state lives in a JSON file (`--state`, `BUZZSAW_LOOP_STATE`, default under the user cache directory). Per PR it keeps re-admit count, last admit time, ejection head and time, touch head and time, comment keys, the parked flag and the append-only ledger. Only `--apply` saves it.

The state file is the only thing that makes the guards hold across restarts, so on a supervised `--apply --watch` run it must live on storage that survives the process: name a file on a persistent volume with `--state` or `BUZZSAW_LOOP_STATE`, or point `--cache-dir` at one. The default, the user cache directory, sits inside the container filesystem in a container run and is lost with the pod. A restart that loses the file starts from an empty state, which resets, per PR:

- the re-admit budget, so a PR that already spent it gets a full new budget before it is parked again;
- the comment and action dedupe, so the same diagnosis comment and the same unstick action (for example update-branch) are repeated on the same head;
- the ledger, so later merges can no longer be credited to unstick actions.

Only parking partially survives a lost file, because the park label lives on the forge too. A missing state file on an `--apply` run is therefore visible rather than silent: the loop logs one warning at start naming the path, and `buzzsaw_loop_state_fresh_start` reports 1 on `/metrics` for the rest of the run, so an operator can tell a state-losing restart (the file was there yesterday) from a first run (it never was). `deploy/buzzsaw-loop.yaml` is the supervised-run contract: a Deployment with `restartPolicy: Always`, readiness at `/healthz` and liveness at `/healthz?probe=liveness` on `--metrics-addr`, and the state file on a PersistentVolumeClaim.

A state file that exists but does not parse, such as the zero-length or partial file a host crash can leave, no longer crash-loops a supervised run. Exiting on it would restart the pod into the same file and fail the same way on every restart, so a supervised run (`--watch` with `--metrics-addr`) moves the file aside to `<path>.corrupt-<UTC stamp>`, keeping its content for diagnosis, logs one error line naming both paths, and starts from an empty state with `buzzsaw_loop_state_fresh_start` at 1, the same guard reset a lost file causes. An unsupervised run (a dry run, a one-shot `--apply`, or a watch without a metrics address) still exits 1 and leaves the file where it is. Saves sync the temp file before the rename and the directory after it, so a host crash leaves the old file or the new one rather than a truncated one.

A failed save no longer exits the run. The batch has already reached the forge when the save runs, so the guards that deduplicate it exist only in memory at that moment: exiting would restart the pod into the stale file, replay the batch and fail the same way again, once per restart for as long as the volume stays unwritable. A supervised run (`--watch` with `--metrics-addr`) stays alive instead, keeps its in-memory guards and suspends applying: later rounds collect and report but skip the writes, retrying only the save, and applying resumes once one succeeds. Every failed save, retries included, is counted in `buzzsaw_loop_state_save_errors_total`, each failing round still ages `last_round_success_seconds` so `BuzzsawLoopStale` fires, and both probes answer 200 with the suspension as their reason, because a liveness restart is exactly the replay the suspension prevents. An unsupervised run still exits 1: a one-shot `--apply` whose state cannot be saved must not report success.

## Observability

`--watch --apply` with the default interval can run for hours, and the per-round JSON report on stdout is a snapshot: nothing aggregates rounds over time. Two flags close that gap, both reusing the queue's machinery:

- `--metrics-addr ADDR` serves Prometheus metrics at `/metrics` while the loop runs (the same helper `buzzsaw queue` uses, retried with backoff when the port is busy). The exposition is prefixed `buzzsaw_loop_`:
  - `rounds_total` (counter): rounds completed, including failed ones.
  - `event_log_errors_total` (counter): writes to the `--events` log that failed; the durable history stopped, so the run is under-recorded while its rounds continue.
  - `actions_applied_total{action}` and `action_failures_total{action}` (counters): apply results by action. The label set is the closed action list (`admit`, `readmit`, `rerun-failed`, `update-branch`, `comment`, `park`), stated once with zeros so scrapes stay stable.
  - `action_warnings_total{action}` (counter): side-effect failures on applied actions, the failures the round report records as warnings.
  - `review_gate_errors_total` (counter): rounds where the review gate could not be read and branch updates were not held.
  - `state_entries`, `state_ledger_entries` and `state_file_bytes` (gauges): the persisted guard state's footprint after the last round, so unbounded growth is visible before the file becomes a problem.
  - `state_fresh_start` (gauge): 1 when the run started from a missing guard state file, or from an empty one after moving a corrupt file aside, so a restart that reset the re-admit budgets, the comment and action dedupe, and the ledger is distinguishable from a first run; stated only on a run that started empty (see State).
  - `state_save_errors_total` (counter): guard state saves that failed, retries while applying is suspended included; the loop applied its batch but could not persist the guards that deduplicate it, so it stopped applying until a save succeeds (see State).
  - `unread_prs` (gauge): PRs the last round could not read in full (API budget, rate floor or a failed read). They are not acted on, yet the round still counts as successful for `last_round_success_seconds` and `/healthz`; each such round also logs one `WARN` line with the count and the first cause.
  - `killed` (gauge): the kill switch at the last round.
  - `last_round_success_seconds` (gauge, measured at exposition): seconds since the last round that collected and applied without error; it grows from start, so a stalled or thrashing loop is distinguishable from a productive one from outside the process.
- `--events FILE` appends the governor's history as JSON lines in the queue's event schema (`internal/mergeq/obs`, variant `loop`; field-level reference: [event-log.md](event-log.md)): one `round` event per round and one `action` event per apply result, so the history survives the process the way the queue's does. `-` writes to stdout. The file is bounded like the queue's: it rotates at 512 MiB (two old files kept), the same defaults `buzzsaw queue run` ships. A rotation that fails leaves writing in the old file and is counted in `buzzsaw_events_rotate_failures_total` on `/metrics`, with one stderr line a minute at most naming the error. A write that fails (disk full, volume unmounted) does not stop the run or the log: later events are still attempted, each failure is counted in `buzzsaw_loop_event_log_errors_total` on `/metrics`, and the first failure plus at most one a minute go to stderr naming the variant and the error.

The `--metrics-addr` listener serves `GET /healthz` for readiness. It returns 503 until a round collects and applies without error. After a success it returns 200 for three pacing intervals (`--interval`), then 503 with the age and bound if no later round has succeeded. Failed and hung rounds leave the age growing. A run that suspended applying because its guard state cannot be saved answers 200 with the suspension as the reason on both probes instead (see State): restarting it would replay the last batch off the stale state file, so the probes must not order a restart, while `BuzzsawLoopStale` still pages on the failing rounds.

For liveness, use `GET /healthz?probe=liveness`. This probe allows the same three intervals from startup for the first successful round. Both probes use the age exposed by `buzzsaw_loop_last_round_success_seconds` after that first success. Pass `--metrics-addr` on any supervised `--watch --apply` run, so the probe target always exists.

`buzzsaw unstick --apply --loop` takes the same two flags with the same shape, prefixed `buzzsaw_unstick_` (it reads no review gate, so there is no review-gate family, and its action label set is the executor's: `merge`, `rerun-failed`, `update-branch`), and serves the same readiness and liveness probes with its bound derived from its own `--interval`.

Both expositions also carry the Go runtime and build gauges every buzzsaw `/metrics` endpoint shares (see the README): `buzzsaw_go_goroutines`, `buzzsaw_go_heap_alloc_bytes`, `buzzsaw_process_uptime_seconds` and `buzzsaw_build_info{version}`, label-free except the closed one-value version label and measured at exposition, so process health and the running build are scrapeable from a watch loop the way they are from serve.

## GET /v1/loop

`buzzsaw serve` exposes `GET /v1/loop` for the panel. It is always a dry run and read only, and returns 501 when no backend is configured. It accepts the same query parameters as `GET /v1/unstick` and returns `LoopReport` (see `docs/openapi.json`):

- `summary`: `open`, `in_queue`, `ejected`, `to_queue`, `to_unstick`, `admit`, `readmit`, `unstick_actions`, `comment`, `parked`, `waiting`, plus `directions` and `actions` maps.
- `routes`: per PR `pr`, `direction`, `class`, `action`, `source`, `reason`, `readmits`, `not_before`, `parked`.
- `guards`: settings plus the `parked` and `cooling` PR numbers.
- `ledger`: append-only list of `{pr, action, head, at}`, one entry per applied `rerun-failed` or `update-branch`, so a later merge can be credited to unstick. Empty until `--apply` has run.
- `plan`, `budget`: the paced unstick plan and the API budget used.
