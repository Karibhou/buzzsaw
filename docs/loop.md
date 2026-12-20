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
buzzsaw loop --repo OWNER/REPO --profile hive --apply    # allowlisted writes, one paced batch
buzzsaw loop --repo OWNER/REPO --profile hive --apply --watch
```

Dry run is the default and never writes to the forge or to the state file. `--apply` runs step 0 of the paced plan only; `--watch` repeats it every interval. The loop never merges. The queue owns merging.

## Routing

The queue label is `queue`, the ejection label is `queue/failed` (from the queue policy). A PR is ejected when it carries the failed label.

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

Re-admission adds the queue label first and then removes the failed label. If the second call fails the PR still carries the failed label, so it is never admitted by accident.

Removing the `buzzsaw/needs-author` label and posting the re-admit comment are side effects of a re-admission: if one fails, the re-admission still reports `applied`, and the failure is recorded in that action's `warnings` list in the round report and logged as one timestamped stderr line instead of being discarded.

## Guards

| Guard | Default | Env |
|---|---|---|
| Max re-admits per PR | 2 | `BUZZSAW_LOOP_MAX_READMITS` (`--max-readmits`) |
| Cool-down after an ejection or touch | 30m | `BUZZSAW_LOOP_COOLDOWN` (`--cooldown`) |
| Parking | after the cap | a human removing `buzzsaw/loop-parked` resets the count |
| One comment per class and head | always | none |
| One rerun or update per head | always | none |

The cool-down applies to an unchanged head. A new head from the author skips it, because that is a real fix. Together these stop ping-pong: a PR that keeps failing in batch is re-admitted at most the cap number of times, then parked for a human.

## Safety

- Kill switch: `BUZZSAW_LOOP_DISABLE=1`, a file named by `BUZZSAW_LOOP_KILL_FILE`, or the unstick kill switch. It is checked before every write.
- Allowlist: `--allow` (default `admit,readmit,rerun-failed,update-branch,comment,park`). Every action is checked against it before it runs. The rules profile must also allow `rerun-failed` and `update-branch` for the unstick executor.
- Admit and re-admit are revalidated against fresh PR state immediately before the write.
- Pacing reuses the unstick batch size, interval and budget (`--batch`, `--interval`, `--budget`).
- REST only. The open PR list is fetched once and shared with the classifier. The rate limit floor of unstick applies.
- Stage 3 of the queue is not enabled by this command. Using `--apply` on a live repository is a separate, deliberate decision.

## State

Guard state lives in a JSON file (`--state`, `BUZZSAW_LOOP_STATE`, default under the user cache directory). Per PR it keeps re-admit count, last admit time, ejection head and time, touch head and time, comment keys, the parked flag and the append-only ledger. Only `--apply` saves it.

## GET /v1/loop

`buzzsaw serve` exposes `GET /v1/loop` for the panel. It is always a dry run and read only, and returns 501 when no backend is configured. It accepts the same query parameters as `GET /v1/unstick` and returns `LoopReport` (see `docs/openapi.json`):

- `summary`: `open`, `in_queue`, `ejected`, `to_queue`, `to_unstick`, `admit`, `readmit`, `unstick_actions`, `comment`, `parked`, `waiting`, plus `directions` and `actions` maps.
- `routes`: per PR `pr`, `direction`, `class`, `action`, `source`, `reason`, `readmits`, `not_before`, `parked`.
- `guards`: settings plus the `parked` and `cooling` PR numbers.
- `ledger`: append-only list of `{pr, action, head, at}`, one entry per applied `rerun-failed` or `update-branch`, so a later merge can be credited to unstick. Empty until `--apply` has run.
- `plan`, `budget`: the paced unstick plan and the API budget used.
