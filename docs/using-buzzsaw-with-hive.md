# Using Buzzsaw with Hive

Buzzsaw reads GitHub only (read-only token scope is enough). Validation run
against `hivecommons/hive`, base branch `v6`, a 24 hour window:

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

`buzzsaw diagnose --format issues` renders each recommendation as an issue (title,
body, `buzzsaw` label, hidden id marker) without creating anything.

## Feeding a Hive dashboard panel (v0.3)

`buzzsaw serve` (default 127.0.0.1:8088) exposes `GET /v1/measure`, `/v1/diagnose`,
`/v1/size` and `/v1/panel`. The panel endpoint returns one document: merges per hour
against the 250k pace line (28.5 avg, 86 peak), minutes and heads per merged PR,
queue p50 and p90, the top five minute sinks per head, and recommendation cards.
A card has `issue_url` when a `buzzsaw` labeled issue with the matching hidden id
marker exists (read only, best effort). The spec is `docs/openapi.json` and the
recommendation schema is `docs/recommendation-schema.json`.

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

## Limits

GitHub caps run search at about 1000 results per query, so use windows small
enough to stay under it, or raise `--max-pages`. PR attribution for runs without
`pull_requests` is a heuristic (head repo and branch within the PR lifetime).
