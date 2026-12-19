# Sizing model

Implemented in `internal/size`. All defaults except Hive's 135 runner minutes per
head are **unverified assumptions**; the CLI output says so.

1. Little's law: in-flight work = peak merges per hour x wall hours.
2. Runner minutes per merged PR: `R = H1*M1 + M2/B*K`, where H1 is first-stage
   heads per PR, M1 minutes per first-stage head, M2 minutes for the second-stage
   (queue) run, B the batch size, and `K = 1 + (1 - p^B) * c` the batch retry
   factor (p = per-PR pass probability, c = cost of a split).
3. Concurrent runners = `peak * R / 60 / U` (U = target utilization).
4. Nodes = `ceil(owned runners / runners per node)`, where runners per node is
   `min(floor(node_cpu/runner_cpu), floor(node_mem/runner_mem))`, which is 2 with
   the defaults.
5. Base churn: without a queue, heads per PR grow as `(1-q)^(-landings per CI wall)`.
   It is calibrated to 2.5 at 250k and flagged as livelock above 10.

Merge queue by tier: batched (250k), speculative pipeline (1M), partitioned lanes
(5M).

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
