# Results: what is measured and what is not

This page separates three kinds of number and never mixes them.

- **measured**: read from GitHub or the cluster, with the window and source stated.
- **testbed**: measured on a synthetic repository (`hivecommons/queue-testbed`), not on Hive.
- **simulated**: output of a model or replay. Not evidence of what Hive will do.

The goal behind the numbers is Hive's 250k merged PRs per year: 28.5 per hour on average and 86 per hour at peak (3x peak factor). Nothing here claims 1M or 5M merges per year; no experiment was run near those rates.

## Baseline on hivecommons/hive v6 (before)

Source: `GET /v1/panel?repo=hivecommons/hive&branch=v6`, Buzzsaw `sha-12bdfad`, window 2026-12-16T02:51Z to 2026-12-17T02:51Z (24h).

| Metric | Value | Kind |
|---|---|---|
| Merged PRs | 152 | measured |
| Merges per hour | 6.33 (22% of the 28.5 average pace, 7% of the 86 peak) | measured |
| Gap to pace | 22.2 per hour to average, 79.7 per hour to peak | derived from the above |
| Heads (builds) per merged PR | 2.68 | measured (129 of 152 merged PRs had runs, coverage 0.849; per-PR averages cover that subset) |
| Runner minutes per merged PR | mean 261, p50 191, p90 570 | measured, same subset |
| Queue wait for runners | p50 0 s, p90 19 s | measured |
| Busiest hour | 24 merges (a separate 24h replay, 148 merges, 6.2 per hour) | measured |

Reading: v6 is nowhere near rate-limited by merge mechanics at this volume. PR supply (4.5 to 15 PRs opened per hour in the organic samples) is below the 28.5 per hour needed, so merge machinery alone cannot reach the goal.

## After: not yet measurable

A before and after comparison needs the loop and queue to be running on v6. As of this writing:

- `buzzsaw loop` is merged (PRs 61 and later) but `--apply` has not been run against Hive, so the unstick ledger is empty and `scoreboard.rescued_by_unstick` is null, not zero.
- No live batch has been recorded. On 2026-12-16 the queue was deployed at 0 replicas with no PR labeled `queue`. `deploy/buzzsaw-queue.yaml`, added later, sets `replicas: 1`; the live deployment has not been re-checked here. Hive CI no longer blocks one: since 2026-12-17 (hivecommons/hive#24743), `v2-ci` and `v2-tests` on `v6` also run on pushes to the queue's `buzzsaw/queue/**` branches.

So there is no "after" number. When it exists it will be read from the same `scoreboard` fields (merges per hour overall, 1h and 6h, builds per merge, minutes to merge p50 and p90, queue admitted versus direct merges) over an equal window, and added here with its window and the count of PRs behind it. A few days of data at the current volume is needed before a difference is more than noise. The steps toward the first after number, and the owner decision the writing steps wait on, are tracked in [#439](https://github.com/hivecommons/buzzsaw/issues/439).

## Queue evidence so far

| Claim | Number | Kind |
|---|---|---|
| Builds per merge, batch of 6, merge times replayed from v6 | 0.66 | simulated (replay of real merge times) |
| Builds per merge in shadow, 7 PRs | 0.83 at B=6, 1.5 at B=1 | measured but tiny sample, observe only |
| Throughput at about 5% injected failure | 21.9 per hour whole run, 35 to 44 per hour in the last 1 to 1.5 hours | testbed, synthetic PRs, throttled by API 403s |
| Correctness | 78 of 78 good PRs merged, 4 of 4 bad PRs ejected, 0 bad merged | testbed |
| Throughput by failure rate | 80 per hour at 1%, about 50 at 3%, stall at 5% | simulated |
| Native GitHub queue at group size 1 | about 20 per hour | simulated |

The testbed at 5% failure did not stall where the simulation said it would, so the simulation is pessimistic at that point; neither number is a Hive measurement.

## Queue tier load tests on a forge testbed (#70)

Everything in this section is **testbed**, measured on 2026-12-17. It is not Hive and it is not real CI.

What ran: the real `buzzsaw queue run` binary (this commit) against a real Forgejo 11 (`codeberg.org/forgejo/forgejo:11`) in the `hive-ci` LKE cluster, namespace `buzzsaw-load70`, no node added (manifests in `test/load/`). The driver is `tools/queueload`. It creates synthetic one-file PRs through the Forgejo API at Poisson arrivals, labels them `queue`, and plays CI: it posts a commit status a fixed wall time after a temporary branch settles, red when the branch holds a `bad/` file. PRs from `bad/` are the post-CI failures. Nothing touched GitHub or the Hive repo. Each run used a fresh repository. Landed counts are checked against files on the landing branches (every run: landed equals good files, 0 bad files landed). One seed (70) per configuration, so differences of a few percent are noise. The manifests in `test/load/` now deploy Forgejo 15, pinned by digest, so the Reproduce steps at the end of this section run a newer line than the one these numbers were measured on.

Two testbeds: Forgejo on SQLite with a 12 CPU limit (4 CPU in one run), and Forgejo on PostgreSQL 16 with a 12 CPU limit. The runner pod had up to 8 CPU. The cluster was shared with other workloads. The integration lane was not run, so lane branches never reached a trunk: "landed" means landed on a lane branch.

The offered rate is real. The build is not: a real Hive build is 12 minutes (the sizing model's figure), so two build walls were used.

### 1 minute emulated build (stresses the forge and the queue's API use, not the pipeline depth)

With a 1 minute build, 342 PRs per hour is about 5.7 arrivals per build wall (about 17 for a 12 minute build at 86 per hour), so these runs mostly show API cost; batches stay near 1 and failure sensitivity is not representative.

| Run | Offered | Landed | Landed per hour during load | Builds per merge | p50 / p90 admit to land |
|---|---|---|---|---|---|
| one lane B8 D11, SQLite 4 CPU, 1% bad, 10 min | 57 PRs, 342/hr | 57 of 57 | 297 | 0.58 | 74 s / 80 s |
| 4 lanes, SQLite, 0 / 1 / 3 / 5% bad, 20 min | 117 PRs, 342/hr | 117 / 117 / 115 / 111 | 334 / 334 / 328 / 316 | 0.96 / 0.93 / 0.96 / 1.03 | about 73 s / 77 s at every rate |
| 20 lanes (`5m`), SQLite 4 CPU, 1% bad, 10 min | 318 PRs, 1,781/hr | 279 of 309 good by 21 min | 728 | 0.71 | 212 s / 401 s |
| 20 lanes (`5m`), SQLite 12 CPU, 1% bad, 10 min | 318 PRs, 1,781/hr | 309 of 309 good by 19 min | 1,187 | 0.81 | 112 s / 215 s |
| 20 lanes (`5m`), PostgreSQL 12 CPU, 1% bad, 10 min | 318 PRs, 1,781/hr | 309 of 309 good by 18 min | 1,225 | 0.91 | 100 s / 174 s |

Reading: 342 per hour is absorbed with a 1 minute build, batches average about 1 PR so a failure costs one red build and one ejection with nothing behind it. 1,712 per hour is offered (1,781 achieved) but not landed as fast: 728 per hour on 4 CPU, about 1,190 to 1,230 per hour on 12 CPU, with 97 to 107 good PRs still unlanded when load stopped. The Forgejo container was CPU throttled in 45% of scheduler periods at 4 CPU (cgroup `cpu.stat`), PR creation took p50 24 s at 4 CPU, 8 s at 12 CPU on SQLite and 5 s on PostgreSQL, and forge API p90 latencies were seconds. So the ceiling seen here is the forge host, roughly 1,200 to 1,400 merges per hour per Forgejo on this hardware, not queue logic. Postgres moved it only a little (steady-state 1,386 against 1,366 per hour).

### 12 minute emulated build, 40 minutes of load, 25 minutes of drain (30 for the last row)

Landed counts include the first 12 minutes of every run in which nothing can land, so "per hour during load" understates a steady state; compare it with the backlog columns.

| Run | Offered | Landed | Landed per hour during load / whole run | Builds per merge | Red builds | Discarded builds | p50 / p90 admit to land | Good PRs unlanded at end |
|---|---|---|---|---|---|---|---|---|
| `1m` one lane B8 D11, 1% bad | 243 PRs (5 bad), 342/hr | 168 | 199 / 155 | 0.37 | 2 | not recorded | 16 min / 21 min | 70 |
| `1m-lanes` 4 lanes B6 D5, 1% bad | 243 (5 bad) | 207 | 143 / 190 | 0.54 | 4 | 39 of 113 cancelled | 18 min / 26 min | 31 |
| `1m-lanes`, 3% bad | 243 (8 bad) | 134 | 147 / 124 | 0.98 | 7 | not recorded | 18 min / 28 min | 101 |
| `1m-lanes`, 6% bad | 243 (17 bad) | 65 | 73 / 59 | 2.15 | 15 | not recorded | 21 min / 56 min | 161 |
| `5m` 20 lanes, PostgreSQL, 1% bad, 30 min load | 908 (13 bad), 1,816/hr | 510 | 357 / 502 | 0.69 | 24 | not recorded | 26 min / 37 min | 317 |

Reading:

- None of these configurations drained its backlog with a 12 minute build, including 342 per hour at 1% failures. The measured landing rate was 55% (one lane) and 56% (4 lanes) of the offered rate over the whole run, before bad PRs are subtracted.
- The configurations' capacity, B times D times lanes divided by build time, is 440 per hour for `1m` and 600 per hour for `1m-lanes`. Measured whole-run landing was 155 and 190 per hour. The difference is visible in the logs: in the 4 lane 1% run 39 of 113 builds were cancelled because their inputs changed, and batches were not full (average 6.3 of 8 for one lane, 3.8 of 6 for 4 lanes).
- Failure rate is the dominant input. With 4 lanes at 342 per hour, landed good PRs fell from 207 to 134 to 65 as post-CI failures went from 1% to 3% to 6%, and builds per merge rose from 0.54 to 0.98 to 2.15. At 3% only 1 of 8 bad PRs had been ejected after 65 minutes, with 7 red builds spent: isolating a bad PR in a batch of up to 6 takes about three rebuild rounds of a full build each, which at 12 minutes is more than half an hour per bad PR per lane. This is much worse than the simulation's "keeps up at 1%".
- With a 1 minute build the same lanes showed no sensitivity (landed 117 to 111 of 117 at 0 to 5%) because batches held one PR and each bad PR cost one red build. Failure sensitivity only appears when arrivals per build wall exceed the batch size, which is why the 12 minute runs are the ones to trust for it.
- Bisect cost, measured: 5% failures with 1-PR batches, 1.0 red builds per ejected PR (6 of 6). In the 12 minute runs ejection was too slow to compute a clean red-builds-per-ejection ratio (1 ejection at 3%, 5 at 6%).
- The `5m` run on PostgreSQL with a 12 minute build logged 267 queue tick errors (`HTTP 404 GetPullRequestByIndex` from the scratch pull request the Forgejo adapter creates for each merge) and 68 PR creations that exceeded the driver's 60 s timeout. The queue retried and no bad PR landed, but this is a real failure mode under load that the conformance suite does not cover.

### Batch pressure at the 250k shape (86 per hour, 3x the 250k average), 12 minute build, 90 minutes of load, 30 minutes of drain

Testbed, measured, SQLite Forgejo, one lane, `250k` preset (B6 D5), two runs side by side on one forge, seed 70. At 86 per hour about 17 PRs arrive per build wall, so batches really fill (average batch 3.7 to 4.1). API errors: 0 in both runs; 0 bad files landed in both.

| Run | Offered | Bad drawn | Landed | Landed per hour (during load / whole run) | Builds per merge | Red builds | Bad PRs ejected | p50 / p90 admit to land | Good PRs unlanded at end |
|---|---|---|---|---|---|---|---|---|---|
| 3% bad | 131 PRs (87/hr) | 2 | 99 | 64 / 49 | 0.54 | 4 | 1 | 17 min / 21 min | 30 |
| 5% bad | 131 PRs (87/hr) | 7 | 14 | 8 / 6 | 3.71 | 8 | 2 | 68 min / 79 min | 110 |

Reading: the queue did not keep up with 86 per hour at either rate, and the gap is a failure-rate effect. With 2 bad PRs in 131 the lane landed 99 of 129 good PRs; with 7 bad it landed 14. In both runs each ejection cost about 4 red builds (red builds per ejected: 4), and with a 12 minute build each red build blocks the lane behind it, so bad-PR isolation, not build capacity, set the rate. Builds per merge went up to 3.7 because almost all builds were wasted on batches holding a bad PR. The simulation's "80 merges per hour at 1% bad, 0.24 builds per merge" for this shape was not reproduced at 3% or 5%. Two bad PRs and seven bad PRs are small samples from one seed, so the size of the gap between the two runs is not a stable estimate; the direction (steep loss as failures rise) matches the 342 per hour runs above. One lane was used; 4 lanes at 342 per hour (3% and 6% rows above) show the same pattern.

### After: failure isolation off the critical path (`-isolate-failures`), before and after

Cause of the collapse above: a red batch discarded every stacked batch behind it, and sequential halving repeated that discard at each level (about 4 red builds per ejected PR). Change: with `-isolate-failures -bisect-fanout 3 -max-bisect-builds 5`, the members of a red batch leave the pool and are bisected by isolation builds on the base tip, in parallel with the pool that keeps batching and landing. Isolation builds never land; only stacked pool batches fast-forward the base, so a landing is still a commit CI tested. A PR that is red alone is ejected and its head SHA is remembered, so the same head is not batched again; a new head gets a fresh chance. The flags are opt-in; tier presets are unchanged. Review gate behaviour is unchanged (suspects released from isolation rejoin the pool and still pass the review check).

All rows below are **testbed**: real `buzzsaw queue run`, Forgejo 11 on SQLite in the `hive-ci` cluster, emulated 12 minute CI, 3 seeds (70, 71, 72). Each seed ran a baseline (the old behaviour, same binary) and an isolate run on the same arrival and bad-PR sequence on its own repository, so the pairs are comparable. Sums over the 3 seeds; "landed per hour" is during load, mean with min to max over seeds. Bad PRs landed: 0 in all 36 runs (`bad_files_on_landing_branches`), and 0 queue tick errors with 404 in the 86 per hour runs.

86 per hour, one lane, `250k` preset (B6 D5), 215 minutes of load, 40 minutes of drain, 298 to 340 PRs per seed:

| Bad | Mode | Landed (3 seeds) | Landed per hour | Builds per merge (mean) | Bad drawn / ejected | Good PRs unlanded at end |
|---|---|---|---|---|---|---|
| 3% | before | 502 of 967 | 38.9 (33 to 46) | 0.68 | 27 / 12 | 438 |
| 3% | after | 886 of 967 | 72.6 (66 to 77) | 0.47 | 27 / 23 | 54 |
| 5% | before | 361 of 967 | 27.1 (19 to 36) | 0.94 | 51 / 14 | 555 |
| 5% | after | 823 of 967 | 61.0 (53 to 69) | 0.65 | 51 / 40 | 93 |

342 per hour, `1m-lanes` (4 lanes, B6 D5), 60 minutes of load, 35 minutes of drain, 340 to 376 PRs per seed:

| Bad | Mode | Landed (3 seeds) | Landed per hour | Builds per merge (mean) | Bad drawn / ejected | Good PRs unlanded at end |
|---|---|---|---|---|---|---|
| 1% | before | 814 of 1082 | 191 (144 to 240) | 0.75 | 13 / 7 | 255 |
| 1% | after | 1001 of 1082 | 205 (200 to 209) | 0.55 | 13 / 7 | 68 |
| 3% | before | 581 of 1082 | 113 (67 to 173) | 1.01 | 27 / 11 | 474 |
| 3% | after | 980 of 1082 | 194 (172 to 210) | 0.57 | 27 / 19 | 75 |
| 6% | before | 445 of 1082 | 74 (67 to 82) | 1.44 | 63 / 19 | 574 |
| 6% | after | 714 of 1082 | 141 (131 to 160) | 1.11 | 63 / 29 | 305 |

Reading:

- The change roughly doubles landing at 3% to 6% bad and removes most of the seed spread at 1% and 3%. At 86 per hour it lands 61 to 73 per hour against 27 to 39, still below the 86 offered; the aggregate backlog at the end of a 215 minute run is 54 (3%) and 93 (5%) good PRs, against 438 and 555 before. Per seed, 3% landed everything in 2 of 3 seeds (seeds 71 and 72) and left 54 in seed 70; 5% left 0, 10 and 83.
- At 342 per hour with 4 lanes it lands 194 to 205 per hour at 1% and 3%, but not the 342 offered, and it does not keep up at 6% (141 per hour, 305 good PRs unlanded). A 342 per hour offered stream was not drained in any run, before or after.
- Ejected is lower than bad drawn because bad PRs still queued or in isolation when the run ended are not counted. The harness's good-PR-unlanded counts include PRs queued behind them.
- Builds per merge here counts all queue builds, including isolation builds and cancelled builds, over landed PRs, so it falls when more PRs land. It is not a cost-per-ejection figure.
- Simulated (deterministic fake forge, 12 minute build, 3 hours at 86 per hour, `TestIsolateFailuresSimulation`): old 50.3 per hour at 3% and 20.8 per hour at 5% with a 68 PR backlog, new 72.6 and 64.8 with no backlog. The testbed at 5% (61.0) is in the same range; the testbed old-behaviour numbers are lower than the simulated ones.
- The Forgejo 404 retry (#98) did not fix the real forge: on PostgreSQL Forgejo with 20 lanes (testbed, 1,816 per hour, 30 minutes of load) the old binary logged 329 and the retry binary 321 `GetPullRequestByIndex` 404 tick errors. The cause and fix are in the next section (#90, #104).

### Forgejo scratch pull request 404 (#90), root cause and re-measurement (testbed: Forgejo on PostgreSQL, 20 lanes, emulated 12 minute CI)

Root cause: a `POST /pulls` that timed out client side under load returned status 0, which the adapter read as success, so it merged pull request number 0 and the host answered `404 GetPullRequestByIndex` however often it retried. It was not an eventual consistency window, a merged or closed race, or an index or pagination bug. Since #104 a failed create is returned as an error and retried on the next tick, a 2xx without a number is looked up by head and base, and a 409 reuses the open scratch pull request.

Three seeds (70, 71, 72), one Forgejo and PostgreSQL pair per seed, `-lanes 20 -batch 6 -depth 5`, 3% bad (1% in the stress rows).

| Shape | Binary | PRs offered (per seed) | 404 tick errors per seed | Bad PRs landed |
|---|---|---|---|---|
| 1,712 per hour, 25 minutes of load | before (#98 retry) | 771, 728, 729 | 124, 141, 119 | 0 |
| 1,712 per hour, 25 minutes of load | fix commit | 771, 728, 729 | 0, 0, 0 | 0 |
| 1,712 per hour, 25 minutes of load | merged main (#104) | 771, 728, 729 | 0, 0, 0 | 0 |
| 342 per hour, 65 minutes of load | before and fix | 397, 399, 369 | 0 and 0 in every seed | 0 |
| 86 per hour, 220 minutes of load | before and fix | 346, 335, 305 | 0 and 0 in every seed | 0 |

- Reading: the 404s only appear when the forge is overloaded enough for PR creates to time out (60 s driver timeout), so 342 and 86 per hour with 20 lanes did not reproduce them even before the fix; the 1,712 per hour rows are the discriminating test. 404 ticks went from 119 to 141 per seed to 0.
- Bounded remainder: the fix binary still logged 43 to 127 tick errors per run of the form `Post .../pulls: context deadline exceeded`. These are the same overload timeouts, now reported honestly and retried instead of turning into a 404. They are forge capacity (about 1,200 merges per hour per Forgejo), not queue logic.
- Landed counts at the 1,712 per hour shape are overload dependent and noisy (130 to 172 per run across binaries and seeds), so they are not a throughput comparison.
- Testbed caveat: the three forges ran four concurrent repositories each for the 342 and 86 per hour rows, which caused some 401 and 500 answers from PostgreSQL connection exhaustion (`cannot assign requested address`) in both binaries; none of them were 404.

### 342 per hour, 4 lanes, longer runs and the integration lane (testbed: Forgejo 11, SQLite, emulated 12 minute CI)

Three seeds at 3% bad, 90 minutes of load, 30 minutes of drain, `-isolate-failures -bisect-fanout 3 -max-bisect-builds 5` (`test/load/results/m-long3pct-s74..76.json`):

| Seed | Offered / bad | Landed on lanes | During load, per hour | Steady, per hour | Builds per merge | Ejected | Bad merged | Good PRs unlanded |
|---|---|---|---|---|---|---|---|---|
| 74 | 493 / 20 | 369 | 158.6 | 185.0 | 0.91 | 11 | 0 | 104 |
| 75 | 532 / 11 | 458 | 219.4 | 259.3 | 0.59 | 10 | 0 | 63 |
| 76 | 477 / 14 | 411 | 183.4 | 216.0 | 0.77 | 9 | 0 | 52 |

Mean 187 per hour during load (range 159 to 219). The seed spread is wide and follows how many bad PRs were drawn (11 to 20). Zero bad merges, zero API errors. The longer run did not change the conclusion: 342 per hour at 3% bad is not sustained.

Diagnosis from a 1% run with the event log (testbed, 30 minutes of load): per-lane capacity B6 x D5 / 12 minutes is 150 per hour, 600 for 4 lanes, above the 342 offered, so the clean-traffic ceiling is not the limit. Landing is lumpy, in 12 minute waves, and nothing lands in the first 12 minutes, which depresses 30 to 60 minute figures (199 during load against 249 steady at 1%). Short batches flushed after the 5 second max wait fill the first depth slots with 1 PR builds (28 of 66 builds). At 3% to 6% the loss is failure handling per lane (each lane sees about 85 per hour, the same shape as the single lane series). A simulated B/D sweep (3 hours at 86 per hour, 5% bad, isolation) found no B/D shape or adaptive batch that beats B6 D5 (63.8 to 66.8 per hour against 64.8), so tier presets are unchanged.

Integration lane (testbed, `-integrate`, 25 minutes of load, 1% bad, 4 lanes): after two harness fixes in this change (the harness passed `-integrate` only without `-tier`, and the CI emulator ignored `buzzsaw/integrate/*` branches) the integration lane worked end to end: it built lane tips, built combined trunk candidates, and fast-forwarded trunk, about 12 minutes per cycle, with 3 early `integrate tick: HTTP 404` errors. Trunk reached 150 commits against lane branches at 69 to 81 each. Two problems remain unresolved: lane invalidations rose with integration on (2 to 8 per lane against 0 to 4 without), and that run ended with 1 good PR still unlanded after an hour of draining, so no result file was written. The integration lane is therefore not verified at 342 per hour. The harness counts landings on lane branches, not trunk. Both problems are since traced to one cause and fixed in the Forgejo adapter (estimate, from unit tests against a stalled mock host, not a testbed rerun): a merge refusal that outlived the retry budget while the host was still computing mergeability was read as a conflict, which ejected the good PR, or as a moved base, which dropped and rebuilt the pipeline. The adapter now reads the pull request's own mergeability verdict before deciding, so an unknown verdict keeps the PR admitted and the batch in flight. The testbed rerun is #70's.

### What 342 and 1,712 per hour need (from these runs)

- Offered load of 342 and 1,712 per hour was generated for real. A drained 342 per hour was not demonstrated with a 12 minute build in any tested shape (best: 205 per hour landed at 1% with isolation), and 1,712 per hour was not landed at the offered rate in any run. These tiers are not verified.
- Forge: one Forgejo at 12 CPU topped out near 1,200 to 1,400 landed per hour with a 1 minute build. 1,712 needs a bigger or sharded forge host, or the work spread over several forge instances; this is derived from throttling and latency, not from a run on larger hardware.
- CI capacity (derived, estimate): at the measured 0.54 to 0.69 builds per merge, 342 per hour is about 188 builds per hour, about 37 concurrent 12 minute builds, and 1,712 per hour is about 1,180 builds per hour, about 235 concurrent builds. That is on top of the PR-level CI.
- Queue shape: failure isolation (above) recovered much of the loss at 3% to 6% bad, but 342 per hour still needs more: at 4 lanes of B6 D5 with a 12 minute build the measured ceiling is about 205 per hour, so it needs more lanes or depth and CI capacity, tested the same way. Not tried: parallel bisect and adaptive batch on the testbed, the integration lane, more depth.
- Failure rate: with isolation, 1% to 3% post-CI failures landed about 57% to 60% of 342 per hour (4 lanes) and 84% of 86 per hour at 3% (one lane); 5% landed 71% of 86 per hour and 6% landed 41% of 342 per hour. Without it, 3% and above collapse.
- Not measured here: real CI (builds were emulated), a GitHub backend, the integration lane, runs longer than about 4.3 hours, API calls per merge.

Reproduce: `kubectl apply -f test/load/queueload.yaml`, create a user and token in the Forgejo pod, copy `buzzsaw` and `queueload` (linux amd64, `go build ./cmd/buzzsaw ./tools/queueload`) to the runner pod, then for example `FORGEJO_TOKEN=... queueload -api http://forgejo:3000/api/v1 -buzzsaw ./buzzsaw -rate 342 -gen 40m -drain 25m -ci-wall 12m -bad 0.01 -tier 1m-lanes`. Per-run JSON is in `test/load/results/`. Delete with `kubectl delete namespace buzzsaw-load70`.

## Scoreboard fields: what each one means

- `merges_per_hr`, `last_1h_per_hr`, `last_6h_per_hr`, `peak_hour_merges`: from merged PR timestamps on the base branch (measured).
- `builds_per_merge`: head commits built per merged PR. It counts pushes and rebases, not workflow runs.
- `minutes_to_merge`: PR opened to merged. It includes human wait, so it is lead time, not CI time.
- `merge_paths`: queue-admitted PRs are those carrying the "Merged by buzzsaw queue" comment; everything else is counted direct. Null if the search failed.
- `rescued_by_unstick`: distinct merged PRs in the loop ledger (a rerun or branch update was applied). Null until `buzzsaw loop --apply` has saved state.

## Known limits

- GitHub caps listings and search at 1000 results; run listings are bisected by time window and merged PRs come from the update-sorted pulls listing, which does not hit the cap at this volume.
- On this tenancy the PAT shows an org-scoped rate bucket far below 5000 that all agents share; a cold panel computation can take many minutes or stall until the reset. The panel cache directory is now on the persistent volume so a redeploy does not start cold again.
- Capacity is a separate ceiling: the OKE pool is capped near 47 nodes by an OCI daily instance-creation limit (about 58% of the nodes the 86 per hour peak needs). That is tracked in the 250k notes, not fixed by Buzzsaw.
