# Sizing model

Implemented in `internal/size`. All defaults except Hive's 135 runner minutes per
head are **unverified assumptions**; the CLI output says so.

1. Little's law: in-flight work = peak merges per hour x wall hours. Peak merges
   per hour is the average rate (`--merges-per-year`) times `--peak-factor`, and
   wall hours is the target wait W (`--queue-wait-min`).
2. Runner minutes per merged PR: `R = H1*M1 + M2/B*K`, where H1 is first-stage
   heads per PR (`--h1`), M1 minutes per first-stage head (`--m1`), M2 minutes
   for the second-stage (queue) run (`--m2`), B the batch size (`--batch`), and
   `K = 1 + (1 - p^B) * c` the batch retry factor (p = per-PR pass probability,
   `--pass-rate`; c = cost of a split, fixed at 1 in every preset with no flag
   to change it).
3. Concurrent runners = `peak * R / 60 / U` (U = target utilization,
   `--utilization`).
4. Nodes = `ceil(owned runners / runners per node)`, where runners per node is
   `min(floor(node_cpu/runner_cpu), floor(node_mem/runner_mem))` (the node and
   runner sizes come from `--node-cpu`, `--node-mem-gib`, `--runner-cpu` and
   `--runner-mem-gib`), which is 2 with the defaults. `--runners-per-node`
   (over HTTP: `runners_per_node`) overrides that derivation with a positive
   number, for hardware that packs runners differently than the CPU and memory
   ratios imply; 0 keeps the derivation. "Owned runners" is defined below.
5. Base churn: without a queue, heads per PR grow as `(1-q)^(-landings per CI wall)`
   (q = probability one landing makes a PR stale, `--stale-prob`; the CI wall is
   `--ci-wall-min`). It is calibrated to 2.5 at 250k and flagged as livelock
   above 10.

Merge queue by tier: batched (250k), speculative pipeline (1M), partitioned lanes
(5M).

## Donors and owned runners

A donor is a runner outside the pool this model sizes, for example a shared
fleet or another team's runners, that absorbs stage-1 work (the per-PR fast
checks). `--donor-share` (over HTTP: `donor_share`), validated from 0 to 1 and
defaulting to 0 in every tier preset, is the share of stage-1 runner minutes
the model assumes donors absorb. Donors may absorb stage 1 only: stage 2 (the
per-batch full suite) always runs on the pool being sized, so the owned
minutes per merged PR are `Stage2Min + Stage1Min * (1 - donor share)`, and
that owned figure never drops below the stage-2 cost, even at `--donor-share 1`.

The owned figure, not R, drives the node and cost outputs: `owned_runners`,
`peak_nodes` (the "nodes at peak" row of `buzzsaw size`) and
`compute_cost_per_year_usd` (priced with `--node-cost-hr`) all shrink as the
donor share grows. `peak_runners` and `avg_runners` still count every runner,
donated or owned, so the job-count cap below sees the full demand.

## Job-count cap and self-hosted overflow

A hosted CI plan caps how many jobs run at once (a job-count cap), separately
from any runner-minutes cost. A plan's cap does not grow just because the
model's peak concurrent runners (`PeakRunners`) does: sharding a job into more
shards adds jobs against that same cap, while running tests in parallel inside
one job does not.

Set `--job-cap` (0 disables this section) to model that cap, plus
`--self-hosted-capacity` for self-hosted runner slots that absorb demand above
it. Self-hosted slots count against neither the job cap nor the hosted cost
fields above; their share of runner minutes per merged PR is reported
separately in `job_capacity.self_hosted_min_per_merged_pr`, never folded into
`compute_cost_per_year_usd`. `--observed-peak-jobs` takes an optional measured
cross-check, shown as a note next to the modeled estimate.

Every other `buzzsaw size` tuning flag is also accepted over HTTP, as a
`GET /v1/size` query parameter with underscores in place of dashes
(`--heads-per-pr` becomes `heads_per_pr`); the served `/openapi.json`
documents the full list and each override replaces the tier preset's value.
These three job-count cap flags are CLI only: there is no `job_cap`,
`self_hosted_capacity` or `observed_peak_jobs` query parameter.

Reference caps (`--job-cap`, shown in `size -h`; a plan can raise them):

| Plan | Typical job cap |
|---|---|
| Team | 60 |
| Enterprise | 180 |

When hosted demand after self-hosted offload sits at or above 90% of the cap,
the model is saturated: it recommends internal parallelism (parallel test
runners inside one job) or a larger runner over adding shards, and moving
heavy lanes to self-hosted runners before fanning out into more jobs. Below
that, it reports the job-count headroom and says fan-out is fine; a lane that
needs isolation (for example a GUI lane) may still keep a dedicated runner,
funded by the slots freed elsewhere.

### The same check on real history: `buzzsaw diagnose`

`size` estimates the cap from a model; `diagnose` measures it from job
history. Every diagnosis carries a `concurrency` section (measured) that splits
jobs into hosted and self-hosted by their `runs-on` labels and reports, for
each side, jobs, runner minutes, minutes per head, the peak of concurrent jobs
and queue wait p50/p90. Self-hosted minutes are never added to the hosted
figures, so hosted queue waits can be told apart from waits on a self-hosted
pool.

- `--self-hosted-labels` (default `self-hosted`, the label GitHub gives every
  self-hosted runner) is a comma-separated list of labels that mark a job as
  self-hosted, for example `--self-hosted-labels bihar,karnataka` for ARC
  scale sets named only by their set name. Matching ignores case; a job with
  no labels counts as hosted.
- `--job-cap` (0 skips the verdict) compares the measured hosted peak against
  the plan's cap and gives the same verdict as `size`: saturated at or above
  90% of the cap, headroom below it.

When saturated, the `job-cap-saturated` recommendation fires. It cites the
hosted lanes that fan out into the most jobs per run and proposes internal
parallelism, consolidating thin shards and moving heavy lanes to self-hosted
runners before more fan-out. Its runner-minutes saving is 0 (estimate): the cap
limits concurrency, not minutes. Its wall saving is the median measured hosted
queue wait, an upper bound for when the cap stops binding.

## Reconciliation with the plan

| Tier | Plan | Implementation | Why |
|---|---|---|---|
| 250k | 138 runners, 70 nodes | 138, 69 | plan rounded a fractional runner up before halving |
| 1M | 422, 211 | 422, 211 | match |
| 5M | 1589, 795 | 1588, 795 | rounding |

Tests allow 1% on runners and one node. "Today" (no queue) uses 2.7 heads per PR
as the default, where the plan used 2.5, so it gives 743 runners and 372 nodes.
The plan's in-flight figure of about 11 for 1M appears to repeat the 250k value;
the model yields 7.6.
