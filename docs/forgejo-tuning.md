# Forgejo PR-creation tuning

Goal: raise merges per hour on one Postgres-backed Forgejo (Forgejo 11.0.16). Labels follow `docs/reference-architecture.md`: **measured** is a run, **estimate** is not. All runs here are **emulated** CI (12 minute wall, results posted by `tools/queueload`). No real-CI run was done for this study.

## Testbed

One namespace per variant, one forge + Postgres 16 + runner pod per seed (70, 71, 72), PVC for forge data and for Postgres (the earlier testbed had no volume). Forge 12 CPU / 8 GiB, Postgres 8 CPU / 6 GiB (`fsync=off`, `max_connections=200`, `pg_stat_statements`, forge pprof on). Shape: 20 lanes, 1,712/hr offered, B6 D5, 3% bad, 25 min load + 25 min drain. Variants ran concurrently on the same shared cluster (noisy: seeds differ by 10-30%, so only gains consistent across all three seeds are claimed). Tooling: `test/load/forgejo-tune.sh` and `forgejo-tune.yaml`.

Offered load realised about 730-770/hr in these runs (the driver is throttled by the forge), not the full 1,712/hr. Bad PRs landed: 0 in every run.

## Findings (all measured)

1. **Buzzsaw lists all open PRs once per lane.** Forgejo `GET /pulls` has no base-branch filter, so each of 20 lanes paged every open PR per tick. `GET /pulls` was 55% of forge CPU (4.08 cores busy) and about 36% of CPU was new Postgres connections (Forgejo default `MAX_IDLE_CONNS=2`).
2. **Forgejo holds the per-repo `issue_index` row lock across git work.** `services/pull.NewPullRequest` does `PushToBaseRepo` and `GetCompareInfo` inside the DB transaction that already took the `issue_index` lock, so every PR creation in a repo serialises on git push time. In `pg_stat_statements` the top statement was `INSERT INTO issue_index ... ON CONFLICT`, mean 190-220 ms early and 8-14 s late in a run.
3. **About 69% of PR creations are Buzzsaw scratch PRs.** Postgres `issue` table: 710 driver PRs vs 1,561 scratch PRs (2.2 per driver PR); second run 740 vs 1,683. Each merge also costs `UPDATE repository` calls (size, updated_unix, num_closed_pulls; about 7,000 in one run).

## Results

Landed after load + drain, and landed/hr during the 25 min load. POST /pulls p90 in seconds.

| Variant | Landed s70/71/72 | Landed/hr during load | POST /pulls p90 |
|---|---|---|---|
| Baseline (stock forge, stock Buzzsaw), round 1 | 445 / 587 / 548 | 234 / 226 / 222 | 29.2 / 28.1 / 29.2 |
| `-list-cache 2s` (PR #118), round 1 | 532 / 601 / 568 | 357 / 262 / 292 | 23.9 / 20.6 / 27.2 |
| `MAX_IDLE_CONNS=100` only, round 1 | 509 / 535 / 535 | 252 / 221 / 234 | 22.1 / 24.2 / 23.6 |
| list-cache + stock-built forge, round 2 | 542 / 624 / 611 | 268 / 232 / 297 | 25.0 / 22.9 / 20.4 |
| list-cache + patched forge (index lock), round 2 | 398 / 478 / 441 | 267 / 239 / 110 | 8.1 / 7.4 / 7.3 (forge API p90 4.6 s vs 22.7 s) |
| list-cache + patched forge + `MAX_IDLE_CONNS=100` | 463 / 551 / 290 | 202 / 232 / 136 | 8.1 / 6.3 / 6.8 |

Mid-load pprof (seed 70, 45 s): baseline 4.08 cores, `ListPullRequests` 55%; with `-list-cache` 1.15 cores, 8%.

What this shows:

- **Gain: `-list-cache`.** Forge CPU down about 3.5x and landed/hr during load up about 35% (consistent across seeds, 262-357 vs 222-234). Total landed over load + drain only +7% (round 1) because the drain was already catching up and the lock (finding 2) still caps creates. Default stays off pending more evidence.
- **Gain: the index-lock patch fixes the symptom it targets.** POST /pulls p90 fell about 3-5x (22.7 s to 4.6 s forge-side) and `issue_index` left the top of `pg_stat_statements`. It improved latency, **not throughput**: landed was lower than the stock-built control in all three seeds (398/478/441 vs 542/624/611). Likely cause (estimate, not isolated): with creation unblocked, more scratch PRs and branch/contents calls hit the forge at once (POST /branches and /contents p90 rose from 0.8 to 1.2 s), and merges, not creates, are then the limit. Landing rate is not proven to be raised by this patch, so no row was added to `reference-architecture.md`.
- **Non-gain: `MAX_IDLE_CONNS=100` alone.** Noise-level (-5% to +0%); it only trimmed p90 a bit. With the patch it showed no consistent gain either (seed 72 was a bad outlier with 150 API errors).
- Patched-forge profile (one short run): about 1.5 cores of 12 busy, 30% in syscalls (git process spawn), 15% auth token lookup in DB. The forge is latency bound on git and Postgres round trips, not CPU bound.

Not tested (no data, so no claim): indexer/webhook/notification toggles, Postgres memory tuning, queue worker counts, tmpfs vs PVC, CPU limits, multi-repo layout. The PVC runs match the earlier no-volume results, so volume choice did not show up as a regression.

## Buzzsaw-side alternative: one scratch PR per batch (estimate, not run)

Forgejo REST has no endpoint to merge two commits or move a ref, so a REST-only queue cannot avoid scratch PRs; avoiding them needs git-protocol push access (merge locally, push the branch, set a commit status). Since scratch PRs are about 69% of creations (measured, finding 3) and each costs an `issue_index` lock, a git push per batch would cut PR creations by roughly half or more (estimate) and remove the index-lock queue seen above. It is not small or safe (new credential and push path), so it was not implemented.

## Upstream issue draft (not posted)

Title: `NewPullRequest` holds the per-repo issue index lock during git push and compare.

`services/pull/pull.go` `NewPullRequest` allocates the issue index inside the transaction and then runs `PushToBaseRepo` and `GetCompareInfo` before commit, so concurrent PR creation in one repository serialises on git time. Measured on 11.0.16 with 20 concurrent creators: `INSERT INTO issue_index ... ON CONFLICT` mean 8-14 s late in a run. Proposed change (`docs/forgejo-issue-index-lock.patch`): allocate the index with `db.GetNextResourceIndex` before the transaction and do the push and compare before it, removing the ref on failure. Trade-off: failed creations leave a gap in the index numbering (estimate, not vetted upstream). Second issue: `GET /repos/.../pulls` is N+1 in `ToAPIPullRequest` (permission, repo, review count, reviewers, branch commit per PR) and has no base-branch filter (estimate from profile; 55% of CPU with 20 pollers).

## Reproduce

```
test/load/forgejo-tune.sh up NS "70 71 72"
FJENV=... PGARGS=... QEXTRA="-list-cache 2s" test/load/forgejo-tune.sh start NS "70 71 72"
test/load/forgejo-tune.sh fetch NS "70 71 72" OUTDIR
test/load/forgejo-tune.sh down NS
```

Single-run, shared-cluster numbers: treat differences under about 15% as noise.
