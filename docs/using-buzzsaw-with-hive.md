# Using Buzzsaw with Hive

Buzzsaw reads GitHub (read-only token scope is enough); on the `tekton`
adapter, `measure`, `diagnose` and `serve` can take their PR state from a
Forgejo or Gitea source instead (`--pr-source`, see `docs/forges.md`).
The validation run below used the GitHub backend, against
`hivecommons/hive`, base branch `v6`, a 24 hour window:

```
export GH_TOKEN=$(gh auth token)
buzzsaw measure  --repo hivecommons/hive --since 2026-12-15T12:00:00Z --until 2026-12-16T12:00:00Z --branch v6
buzzsaw diagnose --repo hivecommons/hive --since 2026-12-15T12:00:00Z --until 2026-12-16T12:00:00Z --branch v6
```

## measure (real output, trimmed)

```
heads / runs / jobs                            38 / 921 / 2729
runner minutes per head (mean, p50)            160.9, 169.1
wall minutes (p50, p90)                        14.0, 36.2
queue seconds (p50, p90, max)                  1, 9, 59 (n=2729)
job failure rate, cancel rate                  1.17%, 4.03%
merged PRs                                     14
heads per merged PR (mean)                     2.50
runner minutes per MERGED PR (mean, p50, p90)  387, 400, 858

  69.3  v2 Tests                     (n=1037, p50 1.4 m, p90 7.5 m)
  28.9  v2 CI                        (n=383, p50 2.6 m, p90 6.8 m)
  17.6  Build and Push Docker Image  (n=297, p50 1.6 m, p90 5.6 m)
  11.6  Mutation (advisory)          (n=26, p50 11.1 m, p90 36.2 m)
   9.9  Go Security Analysis         (n=218, p50 0.6 m, p90 5.4 m)
```

## diagnose (real output, trimmed)

```
1. Reduce heads per merged PR (stale-base reruns)  [retry-inflated-heads, size L]
   id bz-6fd1b313ffe1 | saves 80.44 min/head (estimate)
2. Rebalance shards of "test" (v2 Tests)  [shard-imbalance, size M]
   id bz-3a1467d97d64 | wall 5.22 min/head (estimate)
3. Rebalance shards of "docker" (v2 CI)  [shard-imbalance, size M]
   id bz-f97c7fd92b40 | wall 2.46 min/head (estimate)
```

Reading it: Hive's queue wait is near zero, so cost, not capacity, is the lever.
Each merged PR costs about 2.4x a single head. Caveat: the "test" family mixes
differently sized shard groups (dashboard and rest), so the imbalance finding is
partly structural; treat it as a prompt to look, not a verdict. No docs-only
recommendation fired in this window.

## Per change CI time: waiting for a runner versus running

`queue seconds` answers one job's question: how long did that job wait? A
dashboard needs the change's question answered instead: of the time a change
spends in CI, how much was waiting for a runner and how much was work? The
two cannot be derived from each other, because a change's jobs wait and run
in parallel and in several attempts; subtracting a per job median from a
per change total is a guess. `measure` therefore reports the split directly
(`change_ci` in `--json`, the `change CI ...` rows in the table):

- A change is a merged PR. Its CI time is measured on the head that merged
  (with a merge queue, the group head; heads pushed earlier were superseded),
  across every attempt on that head, so a rerun triggered by a first attempt
  that failed for lack of a runner shows that wait.
- Wall time runs from the change's first job queued to its last job
  completed. Of that, blocked waiting is the part during which at least one
  job was queued and none was running, and running is the part during which
  at least one job was running. The two need not sum to the wall: between
  attempts, with nothing queued and nothing running, time is neither.
- Every figure is measured from job timestamps (created, started,
  completed), never estimated. Skipped jobs are not required jobs: they
  never wait for a runner. Where the adapter could not supply a timestamp
  (a run timed at run level because the job fetch budget ran out), that
  change is not counted, so `n` can sit below the merged PR count, and with
  fewer changes than `--min-samples` (default 5, `min_samples` on the
  endpoints) the whole section is left out of the document rather than
  reported as a number built on a smaller sample.

On `/v1/panel`, `min_samples` is one parameter with two effects: it gates
`change_ci` as above, and it is also the minimum observations before each
diagnose rule fires (on `/v1/diagnose` it is only the rule threshold). The
two cannot be set independently, so a dashboard lowering `min_samples` to
surface `change_ci` on a small repository also lowers every rule's firing
threshold; check the panel's recommendation cards for rules that started
firing on the smaller sample.

Worked example, one change, two jobs on one head:

```
job A   queued 10:00, started 10:10, completed 10:40
job B   queued 10:05, started 10:40, completed 10:50
```

Wall time is 10:00 to 10:50, 50 minutes. Running is the union of the two
runs, [10:10, 10:50], 40 minutes. Blocked waiting is the part of the wall
with a job queued and nothing running: [10:00, 10:10], 10 minutes (from
10:10 to 10:40 job B is queued but job A is running, so the change is not
blocked waiting for a runner). The waiting share is 10 of 50, 20 percent.
An operator reading waiting dominate adds runners; reading running dominate
speeds up the pipeline.

The same section is served on `/v1/panel` as `change_ci` (with
`change_ci_defined_as` stating the definition), computed in the same refresh
as the rest of the panel, so a dashboard reading it costs no extra API
calls.

`buzzsaw diagnose --format issues` renders each recommendation as an issue (title,
body, `buzzsaw` label, hidden id marker) without creating anything.

## Heads per PR by cause, batching and the queue verdict

When any PR in the window merged, `diagnose` adds a `heads_attribution` section
(table and JSON) that decomposes the extra heads a merged PR needed:

| cause | what it means | how it is told apart |
| --- | --- | --- |
| `stale_base` | merge from base or rebase with no new work | head commit subject starts with `Merge branch`/`Merge remote-tracking branch`, or equals the previous head's subject |
| `push_battery` | a new head within `BUZZSAW_PUSH_BATTERY_MINUTES` (default 15, one `WARN` per invalid value) of the previous one | creation gap |
| `new_commits` | genuinely new work | everything else |
| `merge_group` | a merge queue temp head | run event `merge_group` |
| `event_duplicate` | the same workflow ran twice on one head at attempt 1 (labeled, synchronize, pull_request_target) | run level, counted in runs not heads |
| `rerun` | attempt 2 or later on the same head | run level |

Every cause carries measured minutes and its share of all extra minutes. Two
estimates follow. The batching simulation runs the full suite at most once per
`BUZZSAW_BATCH_WINDOW_MINUTES` (default 180, one `WARN` per invalid value) per PR:
the first head in a window runs at once, later heads wait for the window to
close and only the last one runs; it reports heads skipped, minutes saved per
PR and the feedback latency that costs. The queue comparison turns the merge
rate and p50 CI wall into
landings per CI wall and estimates runner minutes per merged PR today, with a
native merge queue (stale-base heads vanish, one authoritative run per PR is
added) and with a buzzsaw queue (the authoritative run is shared by the PRs that
land within one CI wall). Both queue estimates include the batching window
saving, since batching pushes needs no queue, and the verdict compares them with
today plus that same saving, so batching alone never selects a queue. The
verdict is `buzzsaw_queue` when more than one PR lands per CI wall and sharing
the authoritative run beats both today and the native queue by at least 5%,
`native_queue_suffices` when stale-base heads cost more than the added run, and
`no_queue_needed` when the extra heads are new commits, push batteries or
reruns rather than a moving base. The
`retry-inflated-heads` recommendation carries the same breakdown as metrics and
states the verdict in its proposed change.

Both windows take positive whole minutes. An unset variable keeps the default
silently. For each rejected value, Buzzsaw keeps the default and logs one
`WARN` line per process naming the variable, the rejected value and the
default in minutes.

## Feeding a Hive dashboard panel

`buzzsaw serve` (default 127.0.0.1:8088) exposes seven read-only v1 endpoints:
`GET /v1/measure`, `/v1/diagnose`, `/v1/size`, `/v1/panel`, `/v1/repo-stats`,
`/v1/unstick` and `/v1/loop`, plus `GET /healthz`, `GET /readyz`, `GET /metrics`
and `GET /openapi.json`.

`/v1/unstick` serves the same document as `buzzsaw unstick` (never with
`--apply`; the endpoint cannot write, see `docs/unstick.md`) and `/v1/loop`
serves the loop report the panel uses (always a dry run, 501 when no loop
backend is configured, see `docs/loop.md`). Both are memoised for
`BUZZSAW_UNSTICK_TTL` (default 2m), and both take the same query parameters:
`repo` (required), `base` (default `main`) and `profile` (default `default`).

The panel endpoint returns one document: merges per hour
against the 250k pace line (28.5 avg, 86 peak), minutes and heads per merged PR,
queue p50 and p90, the per change CI wait/run split (`change_ci`), the top five
minute sinks per head, and recommendation cards.
A card has `issue_url` when a `buzzsaw` labeled issue with the matching hidden id
marker exists (read only, best effort). The authoritative endpoint spec is
`docs/openapi.json` and the recommendation schema is
`docs/recommendation-schema.json`.

The `scoreboard` object is the impact view, derived from merged PR timestamps
(measured, not from runs): merge rate overall, last 1h and last 6h, busiest hour,
percent of and gap to the 28.5 and 86 per hour pace, builds per merge (head commits
built per merged PR), PR opened to merged minutes (includes human wait),
`merge_paths` (queue admitted vs direct; queue admission is detected by the
"Merged by buzzsaw queue" PR comment, and the field is null if that search fails)
and `rescued_by_unstick` (merged PRs the loop applied rerun-failed or update-branch to, read from the loop ledger in the cache directory; null with a reason until `buzzsaw loop --apply` has saved state;
it is never guessed).

Hive reads `/v1/panel` through its own backend and caches the result; see the Hive
docs for the opt-in setting. Example:

```
buzzsaw serve &
curl 'http://127.0.0.1:8088/v1/panel?repo=hivecommons/hive&branch=v6'
```

## Learned stage durations per repository

`GET /v1/repo-stats` answers for every configured repository how long a change
usually spends in each stage (`checks`, `review_wait`, `in_review`), learned
from per-change samples over a rolling window (default 7 days), so a hive can
send new work to the repositories that have room and hold back the full ones,
and say why in one sentence ("checks take 34 minutes"). Reading it never calls
the forge: the samples are recorded by the panel refresh at no extra API call
and persist under `<cachedir>/repostats/`. A repository below the minimum
sample count says so with its samples and no durations, and one whose refresh
fails keeps its last figures with their `as_of` and an error. See
`docs/repo-stats.md` for the fields, the stage definitions and the
`BUZZSAW_REPO_STATS_*` settings.

```
buzzsaw serve --repo hivecommons/hive &
curl 'http://127.0.0.1:8088/v1/repo-stats'
```

## Limits

GitHub caps run search at about 1000 results per query, so use windows small
enough to stay under it, or raise `--max-pages`. PR attribution for runs without
`pull_requests` is a heuristic (head repo and branch within the PR lifetime).
