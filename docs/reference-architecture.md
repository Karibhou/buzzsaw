# Reference architecture: 250k, 1M and 5M merges per year

This document gives one reference design per tier, the evidence behind it, and what was not run. Open source parts only: Buzzsaw, GitHub Actions runners (Actions Runner Controller) or Tekton, and Forgejo on PostgreSQL as the load-tested forge.

## Legend

Every number and every design claim carries one of these labels.

| Label | Meaning |
|---|---|
| **measured, real** | Run with real CI runners (Forgejo Actions host-mode runners on LKE). The job is a clone plus a fixed sleep, so runner scheduling and status reporting are real and the build work is not. One run. |
| **measured, emulated** | Run with the real `buzzsaw queue run` binary against a real Forgejo, with CI results posted by `tools/queueload` after a fixed wall time (12 minutes unless noted). |
| **estimate** | Derived from `docs/sizing-model.md` or scaled from measured latencies. Not run. |
| **not run** | A design the evidence points to but nobody has exercised. |

Nothing here was run on GitHub Actions or Tekton. Their adapters and triggers are tested against mocks only (`docs/ci-triggers.md`). **The 5M tier is not proven**: the single-forge ceiling was measured, the sharded-forge design that follows from it was not run.

## Summary

Targets are merges per hour. Every run below was offered the **peak** rate (3x the average); no run offered the average rate, which is an easier load. "Best measured" is the best tier-shaped run, landed per hour during load (mean over seeds, or the single seed for real).

| Tier | Target avg / peak per hour | Best measured landed per hour | Label | Gap to peak target | Status |
|---|---|---|---|---|---|
| 250k | 28.5 / 86 | 71 during load (2 lanes, 67 to 77); 84 after warm-up (79 to 91) | measured, emulated | 15 below (17 percent) during load | **below target**; 89 to 91 percent of good PRs landed 16 min after load stopped; drain not proven |
| 1M | 114 / 342 | 228 during load (8 lanes, 215 to 244); 262 after warm-up (245 to 284) | measured, emulated | 114 below (33 percent) during load | **below target**; 97 to 99 percent of good PRs landed within 40 min after load; not sustained at 342 |
| 5M | 571 / 1,712 | 675 during load, 844 after warm-up (one real seed, real 12 minute build, `-list-cache` and `-git-merge`); 1,433 with a 120 s build; 401 before the flags with a 120 s build; best emulated seed 291 | measured, real (one run each); measured, emulated | 1,037 below (61 percent) during load | **below peak during load; not proven**. One seed; 866 of 877 good PRs landed by the end of a 40 minute drain (whole run 739 per hour); the 30 minute load window is short against a 12 minute build, so the during-load figure understates a sustained rate. The sharded design was not run |

Per-lane capacity: with B6 D5 and a 12 minute build a lane can land at most 6 x 5 / 12 min = 150 per hour on clean traffic (estimate, from `docs/results.md`). Measured with 3 percent bad PRs and isolation, a lane landed about 35 per hour at 250k (2 lanes), 28 at 1M (8 lanes, both measured, emulated) and 20 at 5M (20 lanes, 401 per hour, measured, real; 12 emulated). At 5M the forge, not the lane, limited it.

## Load shapes

| Tier | Merges per year | Average per hour | Peak per hour (3x) |
|---|---|---|---|
| 250k | 250,000 | 28.5 | 86 |
| 1M | 1,000,000 | 114 | 342 |
| 5M | 5,000,000 | 571 | 1,712 |

## Common design

1. Forge (GitHub, or Forgejo/Gitea): PRs, labels, commit statuses. Contributors and Hive open PRs and add the `queue` label.
2. `buzzsaw queue run`, one process per repository and base branch. Lanes (`-lanes N`) run inside that process and PRs are routed to a lane by PR number. State lives in the forge (labels, temp branches), so the process is stateless between ticks and can be restarted at any time.
3. For each batch the queue builds a temp branch `buzzsaw/queue/**`, CI starts on the push (or on a trigger, see `docs/ci-triggers.md`), and CI writes a commit status on the temp commit.
4. When the required check (`-required-checks`) is green the queue fast-forwards the base. A red batch is bisected off the critical path with `-isolate-failures -bisect-fanout 3 -max-bisect-builds 5` while the rest of the pool keeps landing.
5. Batch shape is B6 D5 at every tier. A simulated sweep found no shape that beat it (`docs/results.md`).

## Component table

Replicas, ports and storage are the reference design (estimate) unless a label says otherwise.

| Component | Owner | Ports | Storage | Replicas |
|---|---|---|---|---|
| Ingress controller (ingress-nginx or equivalent) | platform team | 443 in, TLS terminated | none | 2 |
| Forge (Forgejo) | platform team | 3000 behind ingress; 22 for git over SSH only if clients need it | PVC for repositories | 1 per shard (not HA; see failure domains) |
| PostgreSQL 16 | platform team | 5432, cluster internal | PVC, WAL archive, backups; replica at 1M and 5M | 1 primary per forge, 1 replica at 1M and 5M |
| `buzzsaw queue run` | CI team | `/metrics` and `/healthz` on `-metrics-addr` (for example :9102; set it for any supervised run, since the probe target exists only there), outbound only otherwise | none (stateless) | 1 per repository and base branch, restart on failure |
| `buzzsaw queue shadow` | CI team | `/metrics` and `/healthz` on `-metrics-addr` (one sample per variant, the variant name as the `lane` label), outbound only otherwise | none (stateless) | 1 per comparison run, stop with the report |
| Runner controller (ARC, Tekton controller, or `forgejo-runner`) | CI team | outbound only | none | 1 to 2 |
| Runner pods | CI team | outbound only | ephemeral work dir; cache volume or object store | per tier below |
| Secret store (Kubernetes Secrets with KMS or an external vault) | platform team | cluster internal | encrypted at rest | n/a |

## Tier 250k: 28.5 avg, 86 peak merges per hour

| Item | Design | Label |
|---|---|---|
| Target merges per hour | 28.5 average, 86 peak | target |
| Merges per hour per lane | at most 150 clean (estimate); about 35 measured with 3 percent bad | estimate; measured, emulated |
| Measured at peak | 71 per hour during load with 2 lanes (below target); 86.8 per hour sustained for 23.9 hours with real CI on 1 lane (at target) | measured, emulated; measured, real |
| Queue | 1 to 2 lanes, B6 D5 (`250k` preset) | 2 lanes: measured, emulated |
| Forge and DB | One Forgejo and one PostgreSQL. Tested sizes were 12 CPU forge and 8 CPU database; at this rate a quarter of that should suffice | tested size: measured, emulated; smaller size: estimate |
| Runners | 138 concurrent runners on about 69 nodes (2 runners per node) | estimate |
| Failure handling | Isolation on; a bad PR is bisected off the critical path and its head SHA is not retried | measured, emulated |
| Cost basis | owned pool of 138 runners x 8,760 hours; real use follows load | estimate |

```mermaid
flowchart LR
  C["Contributors and Hive: 28.5 avg, 86 peak merges per hour target"] -->|"open PR, add queue label"| F["Forge: PRs, labels, statuses"]
  F -->|"list queued PRs"| Q["buzzsaw queue, 1 to 2 lanes: measured 71 per hour at peak"]
  Q -->|"build batch"| T["Temp branch buzzsaw/queue/**"]
  T -->|"push or trigger"| CI["CI trigger"]
  CI --> R["Runner pods"]
  R -->|"commit status on temp SHA"| F
  F -->|"required check green"| Q
  Q -->|"fast-forward"| M["Base branch"]
  Q -.->|"red batch"| B["Isolation builds on base tip"]
  B -.->|"bad PR ejected, rest rejoin pool"| Q
```

```mermaid
flowchart TB
  U["Users and Hive"] -->|"443 TLS"| I["Ingress"]
  subgraph NSF["namespace forge"]
    I --> F["Forgejo :3000"]
    F -->|"5432"| D["PostgreSQL"]
  end
  subgraph NSQ["namespace buzzsaw"]
    Q["buzzsaw queue"]
  end
  subgraph NSR["namespace runners"]
    R["Runner pods"]
  end
  Q -->|"HTTPS forge API, token"| I
  R -->|"HTTPS clone and status"| I
  R -->|"443 egress"| X["Registries and package mirrors"]
```

```mermaid
flowchart LR
  F["Forgejo"] --> V1[("PVC: repositories")]
  F --> D["PostgreSQL"]
  D --> V2[("PVC: data")]
  D --> W[("WAL archive and nightly backup in object storage")]
  V1 --> S[("Volume snapshots")]
  R["Runner pods"] --> K[("Cache volume or object store, ephemeral work dir")]
  Q["buzzsaw queue"] --- N["No local state"]
```

```mermaid
flowchart TB
  subgraph POOLC["Node pool: control, 2 nodes"]
    F["Forgejo 4 CPU, 8 GiB"]
    D["PostgreSQL 2 CPU, 4 GiB"]
    Q["buzzsaw queue, 0.5 CPU"]
  end
  subgraph POOLR["Node pool: runners, about 69 nodes, autoscaled"]
    R["138 runner pods, 2 per node"]
  end
```

The compute sizes for forge, database and queue in the last diagram are estimates; the runner pool follows the sizing model (estimate).

## Tier 1M: 114 avg, 342 peak merges per hour

| Item | Design | Label |
|---|---|---|
| Target merges per hour | 114 average, 342 peak | target |
| Merges per hour per lane | at most 150 clean (estimate); about 28 measured with 3 percent bad | estimate; measured, emulated |
| Measured at peak | 228 per hour during load with 8 lanes (below target) | measured, emulated |
| Queue | 8 lanes, B6 D5, isolation on. 4 lanes did not drain 342 per hour | 8 lanes: measured, emulated |
| Forge and DB | One Forgejo (12 CPU) and PostgreSQL 16 (8 CPU limit) absorbed 342 per hour with 0 API errors; add a streaming replica and WAL archive for recovery | sizes: measured, emulated; replica: estimate |
| Runners | 422 concurrent runners on about 211 nodes | estimate |
| Failure handling | Isolation on; more lanes shrink the blast radius of a red batch | measured, emulated |
| Cost basis | about 3x the 250k pool | estimate |

```mermaid
flowchart LR
  C["Contributors and Hive: 114 avg, 342 peak merges per hour target"] -->|"PR and queue label"| F["Forge"]
  F --> Q["buzzsaw queue, 8 lanes in one process: measured 228 per hour at peak"]
  Q -->|"lane N batch"| T["Temp branches buzzsaw/queue/** per lane"]
  T -->|"push or trigger"| CI["CI trigger"]
  CI --> R["Runner pods, up to 8 lanes x 5 builds in flight"]
  R -->|"commit status"| F
  F -->|"required check"| Q
  Q -->|"fast-forward lane branch"| L["Lane branches main-lane-N"]
  L -.->|"integration lane, not verified"| M["Base branch"]
  Q -.->|"red batch"| B["Isolation builds"]
  B -.-> Q
```

The integration lane that merges lane branches into the trunk was exercised but not verified (stuck-PR drain, higher invalidations; `docs/results.md`). The 8 lane result lands on lane branches.

```mermaid
flowchart TB
  U["Users and Hive"] -->|"443 TLS"| I["Ingress"]
  subgraph NSF["namespace forge"]
    I --> F["Forgejo :3000"]
    F -->|"5432"| D["PostgreSQL primary"]
    D -->|"streaming replication"| D2["PostgreSQL replica"]
  end
  subgraph NSQ["namespace buzzsaw"]
    Q["buzzsaw queue"]
  end
  subgraph NSR["namespace runners"]
    A["Runner controller"] --> R["Runner pods"]
  end
  Q -->|"HTTPS forge API"| I
  R -->|"HTTPS clone and status"| I
  A -->|"HTTPS"| I
  R -->|"443 egress"| X["Registries and package mirrors"]
```

```mermaid
flowchart LR
  F["Forgejo"] --> V1[("PVC: repositories, snapshots")]
  F --> D["PostgreSQL primary"]
  D --> V2[("PVC: data")]
  D --> D2["Replica"]
  D --> W[("WAL archive and backups in object storage")]
  R["Runner pods"] --> K[("Shared cache in object storage, ephemeral work dir")]
  Q["buzzsaw queue"] --- N["No local state"]
```

```mermaid
flowchart TB
  subgraph POOLC["Node pool: control, 3 nodes"]
    F["Forgejo 12 CPU, 8 GiB"]
    D["PostgreSQL 8 CPU, 6 GiB, plus replica"]
    Q["buzzsaw queue, 1 CPU"]
  end
  subgraph POOLR["Node pool: runners, about 211 nodes, autoscaled"]
    R["422 runner pods, 2 per node"]
  end
```

The forge and database sizes in the last diagram are the tested limits (measured, emulated); the replica, queue request and runner pool are estimates.

## Tier 5M: 571 avg, 1,712 peak merges per hour (not proven)

| Item | Design | Label |
|---|---|---|
| Target merges per hour | 571 average, 1,712 peak | target |
| Merges per hour per lane | at most 150 clean (estimate); 20 measured on one forge (real), 12 (emulated) | estimate; measured |
| Measured at peak | 675 per hour during load (844 after warm-up, 739 whole run) with a real 12 minute build, `-list-cache` and `-git-merge`, one forge, 20 lanes, one seed; 1,433 with a 120 s build | measured, real |
| Queue | 20 lanes in total, split across 3 forge shards (about 7 lanes each), B6 D5, isolation on | not run |
| Forge and DB | **Sharded forge, not run.** A single Forgejo on PostgreSQL (12 CPU) did not keep up: it landed 230 to 400 per hour against 1,712 offered. Shard by repository, or by base branch with one repository per shard, so no instance sees more than about 600 merges per hour at peak | single forge ceiling: measured, emulated and measured, real; shards: not run |
| Runners | 1,588 concurrent runners on about 795 nodes, spread over runner pools per shard | estimate |
| Failure handling | Isolation on; scratch PR creates are retried and a timed-out member is retried in place | measured, emulated |
| Cost basis | about 12x the 250k pool | estimate |

```mermaid
flowchart LR
  C["Contributors and Hive: 571 avg, 1,712 peak merges per hour target"] --> G["Router: repository or base branch to shard, not run"]
  G --> F1["Forge shard 1"]
  G --> F2["Forge shard 2"]
  G --> F3["Forge shard 3"]
  F1 --> Q1["buzzsaw queue 1, 7 lanes"]
  F2 --> Q2["buzzsaw queue 2, 7 lanes"]
  F3 --> Q3["buzzsaw queue 3, 6 lanes"]
  Q1 --> R1["Runner pool 1"]
  Q2 --> R2["Runner pool 2"]
  Q3 --> R3["Runner pool 3"]
  R1 -->|"statuses"| F1
  R2 -->|"statuses"| F2
  R3 -->|"statuses"| F3
```

Each shard follows the single forge flow of the 1M diagram, including isolation builds for red batches. Target per shard is about 570 per hour at peak (estimate). One forge measured 401 per hour at peak (real), so even a shard at this target is above the measured single-forge rate and the shard count is a lower bound, not a result.

```mermaid
flowchart TB
  U["Users and Hive"] -->|"443 TLS"| I["Ingress, host routing per shard"]
  subgraph S1["shard 1: forge, database, queue, runners"]
    I --> F1["Forgejo :3000"]
    F1 -->|"5432"| D1["PostgreSQL primary and replica"]
    Q1["buzzsaw queue"] -->|"forge API"| F1
    R1["Runner pods"] -->|"clone and status"| F1
  end
  subgraph S2["shard 2, same layout"]
    I --> F2["Forgejo"]
  end
  subgraph S3["shard 3, same layout"]
    I --> F3["Forgejo"]
  end
  R1 -->|"443 egress"| X["Registries and package mirrors"]
```

Shards share nothing but ingress and the egress path. A repository belongs to exactly one shard, so there are no cross-shard merges.

```mermaid
flowchart LR
  F["Forgejo shard"] --> V1[("PVC: repositories, snapshots")]
  F --> D["PostgreSQL primary"]
  D --> V2[("PVC: data")]
  D --> D2["Replica"]
  D --> W[("WAL archive and backups per shard")]
  R["Runner pods"] --> K[("Per-shard cache in object storage")]
  Q["buzzsaw queue per shard"] --- N["No local state"]
```

```mermaid
flowchart TB
  subgraph POOLC["Node pool: forge shards, 3 x (12 to 16 CPU forge, 8 CPU database)"]
    F["3 Forgejo, 3 PostgreSQL with replicas"]
    Q["3 buzzsaw queue pods"]
  end
  subgraph POOLR["Node pools: runners, about 795 nodes, autoscaled, one pool per shard"]
    R["1,588 runner pods, 2 per node"]
  end
```

Shard count, forge sizes and the 600 per hour target are estimates derived from the measured single-forge ceiling. The OKE cluster in the field is capped near 47 nodes by an instance-creation limit (`docs/results.md`), so a 795 node pool is also a quota problem, not only a sizing one.

## Failure domains and scaling path

```mermaid
flowchart TB
  subgraph FD1["Failure domain: forge shard"]
    F["Forgejo pod"] --> V[("PVC repositories")]
    F --> D["PostgreSQL"]
  end
  subgraph FD2["Failure domain: queue"]
    Q["buzzsaw queue pod, stateless"]
  end
  subgraph FD3["Failure domain: runner pool"]
    R["Runner pods, ephemeral"]
  end
  Q -->|"retry next tick"| F
  R -->|"lost job means build stays pending"| F
```

| Failure | Effect | Handling | Label |
|---|---|---|---|
| Queue pod dies | none lasting; the next tick rebuilds from forge state | restart policy | design; stateless claim is by construction, not load-tested |
| Queue ticks fail every poll or the loop hangs while the process lives (revoked token, forge outage) | PRs stop progressing; nothing restarts the process, because tick panics are recovered by design | `/healthz?probe=liveness` on `-metrics-addr` returns 503 after three poll intervals without a successful tick so the orchestrator can restart the pod | design |
| Forge request times out under load | create or merge call fails | retried on the next tick; a lost scratch PR create is reused through 409; a batch member is retried in place after a timeout or 5xx | measured, emulated |
| Forge pod replaced | **observed in the testbed: with no volume the repositories were lost and the PostgreSQL rows pointed at nothing** (86 per hour runs, HTTP 500 and "no such file or directory" on every tick) | the reference requires a repositories PVC, volume snapshots and a database backup with WAL archive. Restore both together | the loss was measured; the mitigation is not run |
| Runner lost | the build never reports | rerun by `buzzsaw loop` or a runner restart; a pending commit simply keeps the batch waiting | not run |
| Bad PR in a batch | red batch | isolation builds on the base tip, the PR is ejected, its head SHA is not retried | measured, emulated |

Scaling path: add lanes first (4 lanes did not drain 342 per hour, 8 lanes nearly did), then add runners, then split the forge. Beyond about 1,000 merges per hour one forge host is the limit in every run.

## Security

```mermaid
flowchart LR
  A["GitHub App private key in secret store"] -->|"app-id and app-key-file"| Q["buzzsaw queue"]
  Q -->|"short-lived installation token scoped to one repo"| F["Forge API"]
  R["Runner pods"] -->|"job token only"| F
  P["Fork PRs"] -.->|"excluded by default"| Q
```

- Tokens: on GitHub, mint installation tokens from a GitHub App with `-app-id` and `-app-key-file` (the queue refreshes them, scoped to the repository). On Forgejo, Gitea and GitLab use a token from an environment variable (`FORGEJO_TOKEN` and similar), stored in a Kubernetes Secret and never in flags or logs.
- Least privilege: the queue token needs branch, pull request and issue write on one repository. Runners should only hold the per-job token.
- Fork PRs: the GitHub adapter excludes PRs whose head repository is not the base repository unless `AllowForks` is set; the Forgejo adapter ignores a scratch branch from a fork. Fork code must not run on the queue runners.
- TLS terminates at the ingress; the forge to database path stays inside the cluster namespace.
- Testbed shortcuts that must not be copied: database `fsync=off`, no volumes, a single admin user with an all-scope token.

## Evidence

All runs: 3% bad PRs, B6 D5, `-isolate-failures -bisect-fanout 3 -max-bisect-builds 5`, Postgres Forgejo unless noted. Bad PRs landed is 0 in every run, checked against files on the landing branches. Every run was offered the peak rate. "Landed/hr during load" is the whole load window including the first 12 minutes in which nothing can land; "sustained" is the harness steady figure after a 20 percent warm-up, and it only counts as sustained if the backlog drained (none of these runs fully drained). Values are per seed, in seed order, from the result JSON.

| Tier | Target peak/hr | Run | Offered/hr | Landed/hr during load | Landed/hr sustained | Verdict | Label | Notes and source |
|---|---|---|---|---|---|---|---|---|
| 250k | 86 | 1 lane, SQLite, 215 min | 83 to 95 | 72.6 (66 to 77) | not drained | below target | measured, emulated | 54 good PRs unlanded at the end; `docs/results.md` |
| 250k | 86 | 1 lane, Postgres, 23.9 h, Forgejo Actions runners (4 pods, capacity 30), 120 s build, 1 seed | 86 | 86.8 over the whole window | 86.8 (nothing to drain: 1 to 2 in flight at every checkpoint) | at target | measured, real | 2,071 of the offered PRs landed in 23.87 h (86.8/hr), every hour between 58 and 108 (Poisson arrival noise, no degradation), first merge 3m53s after load start, 24 bad PRs ejected, 0 bad merges, 0 errors in driver and queue logs. The driver pod's 24 h lifetime expired 8 min before the gen window closed, so the harness wrote no result file; numbers are reconstructed from the testbed forge's own main-branch commit history (authoritative for what landed). `test/load/results/p1-250k-24h-s70.json` |
| 250k | 86 | 2 lanes, 120 min | 91, 92, 77 | 77, 70, 67 | 91, 81, 79 (not drained) | below target | measured, emulated | landed 160, 159, 137 of 180, 179, 150 good (89 to 91 percent) 16 min into the drain, then the cluster replaced the forge pod (no volume, repositories lost); `r86-pg-l2-s*.json` |
| 1M | 342 | 4 lanes, SQLite, 90 min | 342 | 159, 219, 183 | 185, 259, 216 (not drained) | below target | measured, emulated | `docs/results.md` |
| 1M | 342 | 8 lanes, 90 min load, 40 min drain | 369, 366, 350 | 215, 226, 244 | 244, 258, 284 (not drained) | below target | measured, emulated | landed 526, 516, 504 of 536, 538, 510 good, 10, 22, 6 unlanded, 0 API errors; `r342-pg-l8-s*.json` |
| 5M | 1,712 | 20 lanes, 25 min, main after PR 109 | 1,850, 1,747, 1,749 | 254, 241, 227 | 318, 302, 283 (not drained) | below target | measured, emulated | landed 345, 443, 473; driver create timeouts 25, 26, 34; queue scratch PR create timeouts 268, 17, 218 log lines; `r1712-pg-s*.json` |
| 5M | 1,712 | same with PR 113 (retry in place) | 1,850, 1,747, 1,749 | 291, 224, 223 | 363, 281, 279 (not drained) | below target | measured, emulated | landed 480, 430, 593, inside seed noise; `r1712-pg-retry-s*.json` |
| 5M | 1,712 | 20 lanes, 30 min load, 20 min drain, Forgejo Actions runners (4 pods, capacity 30), 120 s build, 1 seed | 1,816 | 401 | 348 (not drained) | below target | measured, real | 908 PRs offered, 317 landed, 556 good unlanded, 12 scratch PR create timeouts, 4 driver create timeouts, POST /pulls p90 17 s; `real1712-forgejo-actions-s70.json` |
| 5M | 1,712 | same shape with `-list-cache 2s -git-merge` (PRs #118, #121), PVC-backed forge, 1 seed | 1,816 | 1,433 | 1,570 (drained) | close to target during load | measured, real | 908 PRs offered, 875 landed of 877 good, 1 good unlanded at the end, 0 bad landed, 1 API error, 45 ejected, avg batch 1.4, 0.86 builds per merge, driver create p90 15 s, forge POST /pulls p90 11.9 s; not a paired run (the 401 run was a different day, binary and forge deployment); `real1712-forgejo-actions-gitmerge-s70.json` |
| 5M | 1,712 | same with a real 12 minute (720 s) build, 6 runner pods (capacity 30), 30 min load, 40 min drain, 1 seed | 1,816 | 675 | 844 (drained to 11 good unlanded) | below peak during load | measured, real | 908 PRs offered, 866 landed of 877 good, 11 good unlanded at the end, 0 bad landed, 0 API errors, 31 ejected, avg batch 2.8, 0.62 builds per merge, admit to land p50 20 min and p90 36 min, driver create p90 8.7 s, forge POST /pulls p90 4.8 s; `real1712-forgejo-actions-gitmerge-720s-s70.json` |
| 5M | 1,712 | sharded forge, 3 shards | n/a | n/a | n/a | not proven | not run | design only |

## Bottlenecks found

- 5M: PR creation on one forge repository. POST /pulls p90 was 12 to 36 seconds in the emulated runs and 17 seconds in the real run; landing stayed at 230 to 400 per hour against 1,712 offered, with the 404s fixed and 0 bad merges. Real runners (120 concurrent jobs) did not change the ceiling: the forge host is the limit, not queue logic or CI. PR 113 lifted total landed by 19 percent over 3 seeds but not the per-hour rate, which is inside seed noise.
- 1M: lane count. 4 lanes did not drain 342 per hour; 8 lanes landed 97 to 99 percent of good PRs within 40 minutes of the end of load, with no API errors. Not fully drained, and emulated.
- 250k: failure handling, fixed by isolation (27 to 39 landed per hour before, 61 to 73 after on one lane).
- With a short real build the batches stay small (average 2.2 against 3.3 to 4 at 12 minutes), so builds per merge rose to 1.1.

## Integration lane: a hive watching the forge

The integration lane is the observability layer on top of the queue: a hive spoke (hivecommons/hive) runs beside the forge, enumerates its issues and pull requests, receives its webhooks, and writes stage labels (`stage/NNN-slug`, issues 010 through 045, PRs 050 through 100) that its Activity Monitor renders as chevrons, so a person can watch items move from creation through CI, review, and merge. Status: the mechanics are proven end to end on a testbed forge (Forgejo 11.0.16, SQLite, colocated with the spoke on one cluster, two host-mode Actions runner pods); the lane has not been exercised while the queue runs at a tier peak rate.

Measured on that testbed:

- Webhook delivery (Gitea payload format, HMAC-SHA256 via `X-Gitea-Signature`) wakes the spoke about 11 seconds after the event (measured, small sample).
- Stage labels land within one evaluation cycle of the facts they project (CI status, review verdicts, merge eligibility), roughly a minute at the testbed's cadence (measured).

Code the lane needed in the hive (merged in hivecommons/hive): forge sweeps must mutate claims with the repository's owner and name (#25412), merges must report to the merged ledger (#25604), enumeration must carry claim facts and closing keyword PR linkage (#25736), and a PR stage reconciliation pass must exist for forge-only hives (#25819), because the GitHub PR stage machinery does not run without a GitHub client. One operational gate: at ACMM L5 and above the hive's write-back gate suppresses unsolicited stage label writes until the repository is opted in (per-repo full mode with unsolicited backfill).

## Not proven

- Any run on GitHub Actions or Tekton.
- Any real 12 minute build; the real runs used a 2 minute job (clone plus sleep). The 250k peak has one seed at 24 hours; the 1M and 5M real runs are short and single-seed.
- The sharded forge at 1,712 per hour, so the 5M tier.
- The integration lane under load: a hive watched the testbed forge end to end at working rates (creation through merge, tens of items), but not while the queue ran at a tier peak rate.
- Runner counts, node counts, forge sizes below the tested ones, and cost are estimates.
- Recovery from a lost forge (snapshots, backups, replica failover).
- Issues 70 and 14 stay open: they need real builds at 1,712 per hour.
