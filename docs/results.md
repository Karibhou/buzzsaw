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
- The queue is deployed at 0 replicas with no PR labeled `queue`. Hive CI does not run on the queue's `buzzsaw/queue/*` branches (v2-ci and v2-tests trigger on push only for v5, v6 and v7), so a live batch would never get its required checks. That needs a Hive workflow change first.

So there is no "after" number. When it exists it will be read from the same `scoreboard` fields (merges per hour overall, 1h and 6h, builds per merge, minutes to merge p50 and p90, queue admitted versus direct merges) over an equal window, and added here with its window and the count of PRs behind it. A few days of data at the current volume is needed before a difference is more than noise.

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
