# Reference architecture: 250k, 1M and 5M merges per year

Every number is labelled:

- **real**: measured against real CI runners (Forgejo Actions host-mode runners on LKE). The job is a clone plus a fixed sleep, so scheduling and status reporting are real and the build work is not.
- **emulated**: measured with the real `buzzsaw queue run` binary and a real Forgejo, but the CI result is a status posted by `tools/queueload` after a fixed wall time (12 minutes unless noted).
- **estimate**: derived from `docs/sizing-model.md` or from measured latencies, not run.

Nothing here was run on GitHub Actions or Tekton. The adapters and triggers are tested against mocks (`docs/ci-triggers.md`); only Forgejo was loaded.

## Load shapes

| Tier | Merges per year | Average per hour | Peak per hour (3x) |
|---|---|---|---|
| 250k | 250,000 | 28.5 | 86 |
| 1M | 1,000,000 | 114 | 342 |
| 5M | 5,000,000 | 571 | 1,712 |

## Common components

1. Forge (GitHub, or Forgejo/Gitea as the testbed) holding PRs, labels, commit statuses.
2. `buzzsaw queue run`, one process per repository and base branch. It is stateless between ticks; lane routing is by PR number, so it can be restarted at any time.
3. CI that starts on push to `buzzsaw/queue/**` and reports a status on the temp commit (`docs/ci-triggers.md`): GitHub Actions (`noop` or `github-actions` trigger), Tekton Pipelines as Code (`noop`) or a Tekton EventListener (`tekton` trigger), Forgejo Actions.
4. Runner pool: Actions Runner Controller on Kubernetes for GitHub Actions, Tekton TaskRuns on the same cluster, or `forgejo-runner` for the testbed.
5. Required check: one aggregate job named with `-required-checks`.
6. Failure handling flags for every tier: `-isolate-failures -bisect-fanout 3 -max-bisect-builds 5`.

## Tier 250k (86 per hour peak)

| Item | Design |
|---|---|
| Queue | 1 lane per base branch, B6 D5 (`250k` preset), or 2 lanes for headroom |
| Forge and DB | One forge instance. Testbed Forgejo needed no tuning at this rate. |
| Runners | estimate: 138 concurrent runners (sizing model), about 69 nodes at 2 runners per node |
| Failure handling | isolation on; a bad PR is bisected off the critical path and its head SHA is not retried |
| Cost | estimate: runner-hours = 138 runners x 24 h x 365 for the owned pool at 100 percent; actual use follows load |

## Tier 1M (342 per hour peak)

| Item | Design |
|---|---|
| Queue | 8 lanes, B6 D5, isolation on. 4 lanes did not drain 342 per hour (see evidence). |
| Forge and DB | One Forgejo with PostgreSQL 16 (12 CPU forge, 8 CPU DB, fsync off in the testbed only) absorbed 342 per hour without errors. |
| Runners | estimate: 422 concurrent runners, about 211 nodes (sizing model) |
| Failure handling | isolation on; more lanes shrink the blast radius of a red batch |
| Cost | estimate: about 3x the 250k pool |

## Tier 5M (1,712 per hour peak)

| Item | Design |
|---|---|
| Queue | 20 lanes, B6 D5, isolation on, and the forge sharded so that no single forge instance sees more than about 1,000 merges per hour |
| Forge and DB | A single Forgejo on PostgreSQL (12 CPU) did not keep up (see evidence). Shard by repository or by base branch across several forge instances, or use a forge built for this rate (GitHub). |
| Runners | estimate: 1,588 concurrent runners, about 795 nodes (sizing model) |
| Failure handling | isolation on; scratch PR creates are retried and a timed-out member is retried in place (PR 113) |
| Cost | estimate: about 12x the 250k pool |

## Evidence

All runs: 3% bad PRs, 20 lanes unless noted, B6 D5, `-isolate-failures -bisect-fanout 3 -max-bisect-builds 5`, Postgres Forgejo unless noted. Bad PRs landed is 0 in every run, checked against files on the landing branches.

| Tier | Run | Kind | Result | Source |
|---|---|---|---|---|
| 250k | 1 lane, 86/hr, SQLite Forgejo, 215 min | emulated | 72.6 landed/hr during load at 3% bad (66 to 77), not drained | `docs/results.md` |
| 250k | 2 lanes, 86/hr, Postgres, 120 min, 3 seeds | emulated | landed 160, 159, 137 of 180, 179, 150 good PRs (89 to 91 percent) 16 minutes into the drain; the forge pod was then replaced by the cluster (no volume, repositories lost), so the drain is not proven; 0 bad landed | `test/load/results/r86-pg-l2-s*.json` |
| 1M | 4 lanes, 342/hr, SQLite, 90 min | emulated | 159, 219, 183 landed/hr during load (mean 187), not drained | `docs/results.md` |
| 1M | 8 lanes, 342/hr, Postgres, 90 min load, 40 min drain, 3 seeds | emulated | landed 526, 516, 504 of 536, 538, 510 good; 10, 22, 6 unlanded at the end; 215, 227, 244 per hour during load (245 to 285 steady); 0 API errors; 0 bad landed | `test/load/results/r342-pg-l8-s*.json` |
| 5M | 1,712/hr, 25 min, main after PR 109, 3 seeds | emulated | landed 345, 443, 473; 255, 242, 227 per hour during load; 0 bad landed | `test/load/results/r1712-pg-s*.json` |
| 5M | same, PR 113 (retry in place) | emulated | landed 480, 430, 593; 291, 225, 224 per hour; within seed noise | `test/load/results/r1712-pg-retry-s*.json` |
| 5M | PR create timeouts, main | emulated | driver creates 25, 26, 34 timed out; queue scratch PR create timeouts 268, 17, 218 log lines | same |
| 5M | 1,712/hr offered (1,816 achieved), 30 min load, 20 min drain, Forgejo Actions runners (4 pods, capacity 30 each), 120 s build, seed 70 | real | 908 PRs offered, 317 landed, 556 good PRs unlanded at the end, 401 landed per hour during load, 0 bad landed, 12 scratch PR create timeouts, 4 driver create timeouts, POST /pulls p90 17 s | `test/load/results/real1712-forgejo-actions-s70.json` |

## Bottlenecks found

- 5M: PR creation on one forge repository. POST /pulls p90 was 12 to 36 seconds in the emulated runs and 17 seconds in the real run; landing stayed at 230 to 400 per hour against 1,712 offered, with 404s fixed and 0 bad merges. Real runners (4 pods, 120 concurrent jobs) did not change the ceiling: the forge host is the limit, not queue logic or CI. PR 113 (retry a member in place) lifted total landed by 19 percent over 3 seeds but not the per-hour rate, which is inside seed noise. The 5M design therefore rests on sharding the forge, which was not run.
- 1M: lane count. 4 lanes did not drain 342 per hour; 8 lanes landed 97 to 99 percent of good PRs within 40 minutes of the end of 90 minutes of load, with no API errors. Not fully drained, and emulated.
- 250k: failure handling, fixed by isolation (27 to 39 landed per hour before, 61 to 73 after on one lane); 2 lanes landed 89 to 91 percent within 16 minutes of the end of load.
- Real-CI note: with a short build the batches stay small (average 2.2 against 3.3 to 4 at 12 minutes), so builds per merge rose to 1.1.

## Not proven

- Any run on GitHub Actions or Tekton.
- Any real 12 minute build; the real run uses a 2 minute job (clone plus sleep) and one seed.
- Sharded forge at 1,712 per hour.
- Runner counts and cost are estimates from the sizing model.
- Issues 70 and 14 stay open: they need real builds at 1,712 per hour.
