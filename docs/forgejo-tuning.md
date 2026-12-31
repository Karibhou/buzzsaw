# Forgejo PR-creation tuning

Goal: raise merges per hour on one Postgres-backed Forgejo (Forgejo 11.0.16). Labels follow `docs/reference-architecture.md`: **measured** is a run, **estimate** is not. All runs here are **emulated** CI (12 minute wall, results posted by `tools/queueload`). No real-CI run was done for this study. The manifests in `test/load/` now deploy Forgejo 15, pinned by digest, so the Reproduce commands below run a newer line than the one this study measured.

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

## Buzzsaw-side alternative: one scratch PR per batch (`-git-merge`, measured, emulated)

Forgejo REST has no endpoint to merge two commits or move a ref, so a REST-only queue cannot avoid scratch PRs. `-git-merge` (Forgejo and Gitea, off by default) builds the batch tip with the `git` binary (fetch by sha, `merge-tree --write-tree`, `commit-tree`, push the temp branch), so members cost no scratch branch or PR; only the final fast-forward still uses one scratch PR per batch. It needs `git` on the host running Buzzsaw and push access for the token. A conflict is reported as before; any other git error falls back to the pull request path.

Paired run against `-list-cache 2s` (stock Forgejo 11.0.16, same shape, 3 seeds, 25 min load + 25 min drain, emulated CI):

| Variant | Landed s70/71/72 | Landed/hr during load | POST /pulls p90 (s) | PRs in DB (scratch) |
|---|---|---|---|---|
| `-list-cache 2s` | 521 / 636 / 567 | 248 / 365 / 311 | 26.4 / 14.9 / 20.4 | 2365 (1625) / 2226 (1499) / 2341 (1623) |
| `-list-cache 2s -git-merge` | 636 / 626 / 651 | 393 / 287 / 378 | 2.4 / 4.2 / 4.0 | 983 (212) / 938 (210) / 943 (214) |

Mean landed 575 to 638 (+11%), landed/hr during load 308 to 353 (+15%), PR creations down about 60% and scratch PRs down about 87%, API errors 0 (vs 32/1/11). Gains in landed are modest and not uniform (seed 71 is flat to slightly lower: 636 vs 626), because merging and CI wall time still limit landing; the clear win is creation latency and forge load. The earlier `-list-cache` baseline of 532/601/568 is consistent with this control. Bad PRs landed: 0 in every run.

## Upstream issue draft (not posted)

Title: `NewPullRequest` holds the per-repo issue index lock during git push and compare.

`services/pull/pull.go` `NewPullRequest` allocates the issue index inside the transaction and then runs `PushToBaseRepo` and `GetCompareInfo` before commit, so concurrent PR creation in one repository serialises on git time. Measured on 11.0.16 with 20 concurrent creators: `INSERT INTO issue_index ... ON CONFLICT` mean 8-14 s late in a run. Proposed change (`docs/forgejo-issue-index-lock.patch`): allocate the index with `db.GetNextResourceIndex` before the transaction and do the push and compare before it, removing the ref on failure. Trade-off: failed creations leave a gap in the index numbering (estimate, not vetted upstream). Second issue: `GET /repos/.../pulls` is N+1 in `ToAPIPullRequest` (permission, repo, review count, reviewers, branch commit per PR) and has no base-branch filter (estimate from profile; 55% of CPU with 20 pollers).

## Real CI at the 5M rate (measured, real CI, 1 seed)

Forgejo Actions host-mode runners (4 pods, capacity 30, manifest `test/load/forgejo-tune-runners.yaml`), 120 s build, 20 lanes, B6 D5, 3% bad, rate 1712 (1,816 offered), 30 min load + 20 min drain, seed 70, PVC-backed forge and Postgres, `-list-cache 2s -git-merge`. Compared with the earlier real run (401/hr, 317 landed, 556 good unlanded):

| Metric | Earlier real run | With `-list-cache` + `-git-merge` |
|---|---|---|
| Landed/hr during load | 401 | 1,433 |
| Landed/hr steady | 348 (not drained) | 1,570 |
| Landed total | 317 of 877 good | 875 of 877 good |
| Good unlanded at end | 556 | 1 |
| Bad PRs landed | 0 | 0 |
| Driver create p90 | 17 s (forge POST /pulls) | 15.0 s (forge POST /pulls p90 11.9 s) |
| Avg batch, builds per merge | 2.2, 1.10 | 1.4, 0.86 |

Caveats: one seed and not a paired run (different day, binary and forge deployment; the Forgejo image is the same 11.0.16), so the two flags are not separated from each other or from the PVC. Batches stayed small (the 120 s build lets lanes land every few minutes), so this does not show the 12 minute build case; creation latency stayed high (p90 12 to 15 s). The result sits 16% below the 1,712 peak target during load, so the tier is still not proven. Raw result: `test/load/results/real1712-forgejo-actions-gitmerge-s70.json`.

## Real CI with a real 12 minute build (measured, real CI, 1 seed)

Same setup as above but `-ci-wall 720s` (a 12 minute job per build), 6 runner pods (capacity 30, 180 job slots; one sample mid-load showed 95 running, 2 waiting), 30 min load and a 40 min drain (70 min total, long enough for the queue to finish), seed 70, `-list-cache 2s -git-merge`.

| Metric | 120 s build | 720 s build |
|---|---|---|
| Landed/hr during load | 1,433 | 675 |
| Landed/hr steady (after warm-up) | 1,570 | 844 |
| Landed/hr whole run | 1,040 | 739 |
| Good PRs landed | 875 of 877 | 866 of 877 |
| Bad PRs landed, API errors | 0, 1 | 0, 0 |
| Admit to land p50 / p90 | 175 s / 280 s | 20 min / 36 min |
| Avg batch, builds per merge | 1.4, 0.86 | 2.8, 0.62 |
| Driver create p90, forge POST /pulls p90 | 15.0 s, 11.9 s | 8.7 s, 4.8 s |

Reading: with a real 12 minute build the single forge landed 99 percent of the good PRs offered at 1,816/hr, but only after the load stopped: nothing can land in the first 12 minutes, and the load window is 30 minutes, so the during-load rate (675) is far below the offered rate and a drain was needed. The whole-run rate (739/hr over 70 min) and the steady figure (844/hr) are the honest capacity indications; neither reaches the 1,712 peak target, and a longer load would be needed to measure a sustained peak. One seed, so differences of 10 to 20 percent are noise. Forge-side creation latency was much lower than in the emulated baselines (p90 4.8 s vs 12 to 36 s). Raw result: `test/load/results/real1712-forgejo-actions-gitmerge-720s-s70.json`.

Runner cost (estimate): 6 pods requesting 2 CPU each (12 CPU requested, 24 CPU limit) on the shared `hive-ci` nodes, with no node added; about 95 jobs were running at the sample, under the 20 lanes x depth 5 = 100 build bound plus isolation builds, so 6 pods of 30 slots were enough and not saturated. At a real 12 minute build the jobs here are sleeps, so real compile CPU would need far more runner capacity (estimate, not measured).

## Reproduce

```
test/load/forgejo-tune.sh up NS "70 71 72"
FJENV=... PGARGS=... QEXTRA="-list-cache 2s" test/load/forgejo-tune.sh start NS "70 71 72"
test/load/forgejo-tune.sh fetch NS "70 71 72" OUTDIR
test/load/forgejo-tune.sh down NS
```

Single-run, shared-cluster numbers: treat differences under about 15% as noise.
