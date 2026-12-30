# Review readiness

Review is a bottleneck for merges when reviewer capacity is scarce. Hive throttles
reviews when provider headroom falls under its floor (10%): logs such as
`provider headroom 7% < 10%`, `reviewer autoscale blocked by provider-headroom`,
and PRs waiting with `no-free-reviewer`. Review keeps 5 perspectives per head; nothing
here reduces that. Buzzsaw only makes the queue aware of review capacity.

## States

A queued PR has a review state for its CURRENT head:

| state | meaning |
|---|---|
| ready | every required review is recorded for the exact head |
| pending | reviews missing or in flight for the exact head |
| throttled | reviews missing and none dispatched because reviewer headroom is under the floor |

Pending and throttled are their own states. They are not a CI failure and never cause an
ejection, a restack or a rebuild. A verdict recorded for an older head never counts.

## What changes

1. **Queue (`mergeq.Config.Review`).** Batches are formed only from PRs that are review
   ready on their current head. PRs waiting for review stay admitted and untouched. A gate
   read error fails open (counted in `buzzsaw_queue_review_gate_errors_total`), so a broken
   review source never stalls the queue; the first failure of a run and then at most one
   per minute is also logged to stderr at warn severity and recorded as a `gate` event
   (ok false, cause in the detail) in the `-events` log, which `queue report` folds into
   its "Gate fail-open" column, so a revoked token, hive downtime and a timeout are told
   apart without scraping the counter. Batches already building are not invalidated by a
   review state change.
2. **Loop (`buzzsaw loop --hive-url`).** A branch update that would supersede a head whose
   review is done or in flight is held (`wait`). The queue merges heads onto its own base,
   so the update is not needed to land.
3. **Prioritisation.** `Snapshot.ReviewOrder` lists waiting PRs closest to merge first:
   queue admitted, CI green, small (changed files), longest waiting. `Snapshot.ReviewNext` is
   the top of that list for the free review slots and leaves out heads that are about to be
   superseded (`Restack`), so a review is spent once, after the batch base is stable.
   PR size is unknown on real hosts today: no GitHub, Forgejo, Gitea or GitLab adapter
   lists PR files, so size does not affect the order there and the longest waiting PR of
   otherwise equal candidates comes first.
   Buzzsaw is read-only toward hive: it publishes the order, hive decides.
4. **Metrics.** Prometheus: `buzzsaw_queue_review_pending`, `_review_throttled`,
   `_review_oldest_wait_seconds`, `_review_waits_total`, `_review_wait_seconds_total`
   (mean wait = total / waits), `_review_gate_errors_total`. The panel (`/v1/panel`)
   carries a top-level `review` object and `scoreboard.review` with pending, throttled,
   ready, oldest wait, headroom and `pool_throttled` (all measured, null headroom when
   unknown).

## Interface

`internal/mergeq/review.Gate` is forge-neutral: `Report(ctx) (Report, error)` returns the
reviewer `Capacity` and one `Entry` per PR head (state, waiting since, CI green, restack).
`HiveGate` implements it with read-only GET requests to the hive dashboard:

- `GET /api/review/queue` for per head `required_reviews_satisfied`, `restack_bound`,
  `pending_since`, `ci_state`, `head_sha`, plus a top level `capacity` object.
- `GET /api/review/capacity` returns the same `capacity` object standalone
  (`HiveGate.Capacity`).

Both need only the dashboard auth (session, or the dashboard token as a bearer); no write
role. `capacity` carries `headroom_pct` (null when there is no reading, mapped to
unknown), `headroom_floor_pct`, `throttled`, `throttle_reason`, `free_reviewer_slots`,
`total_reviewer_slots`, `in_flight_reviews`, `perspectives_per_head` and, when the
autoscaler is on, `reviewer_autoscale`. Mapping:

- `required_reviews_satisfied` gives ready; `restack_bound` gives `Restack`, so the head
  is left out of `ReviewNext` while slots are free.
- `throttled` gives throttled for heads with nothing dispatched; otherwise pending.
- `free_reviewer_slots` sets `Capacity.FreeSlots` and so the size of `ReviewNext`. It is a
  hint, not a reservation (it counts in flight heads against hive's per cycle cap). Zero
  free slots means `ReviewNext` is empty. A throttled pool is reported by `throttled`,
  not inferred from zero slots.
- `HiveGate` does not call `/api/providers/headroom` when `capacity` is present.

Older hives: feature detection is the absence of `capacity` in the queue response (and a
404 from `/api/review/capacity`). The gate then falls back to the old derivation: `reviewed`
and `superseded` per head, and `GET /api/providers/headroom` (needs a write role), with
throttled meaning the lowest available provider headroom is under `--review-min-headroom`
(default 10, hive's floor). `Capacity.Source` is `hive` or `derived`. A 401 or 403 is
returned as `*StatusError` and, like any read error, fails open in the queue.
`fake.go` provides an in-memory `Fake` for tests.

## Enabling

```
buzzsaw queue run --repo OWNER/REPO --hive-url https://HIVE_HOST [--hive-token-env VAR]
buzzsaw loop      --repo OWNER/REPO --hive-url https://HIVE_HOST
BUZZSAW_HIVE_URL=https://HIVE_HOST buzzsaw serve      # adds review to /v1/panel
```

The hive token is optional. Set it in the `BUZZSAW_HIVE_TOKEN` environment variable (the default name) when the hive requires a bearer token. `queue run` accepts `--hive-token-env VAR` to read a different variable; `loop` and `serve` always read `BUZZSAW_HIVE_TOKEN`.

Off by default: with no URL, behaviour is unchanged. Rollout is a recommendation: run
`queue shadow` with the URL first, watch `review_pending` and `review_throttled`, then
set it on the live queue.

## Simulated sensitivity (SIMULATED, not measured)

`review.Simulate` is a minute stepped model with a fixed seed: Poisson arrivals, a pool
that completes a given number of full reviews (5 perspectives each) per hour, 10 minute
reviews, 12 minute CI, and a merge stage capped at 80/hr (the 250k lane in
`docs/sizing-model.md`). Assumptions, all estimates: 25% of reviews done on arrival are
wasted by a later restack under FIFO, 5% when reviewing once after the base is stable;
the readiness policy reviews only CI green heads, closest to merge first. Lead and wait
percentiles cover only PRs that got that far, so read them with the backlog column.
`TestSimulateTable` pins these numbers in
`internal/mergeq/review/testdata/simulate_table.golden.md`. Regenerate them with
`UPDATE_GOLDEN=1 go test -run SimulateTable ./internal/mergeq/review`.

Demand 28.5 PRs/hr (average pace):

| reviews/hr | policy | merges/hr | review wait p90 (min) | lead p50 (min) | backlog |
|---:|---|---:|---:|---:|---:|
| 15 | fifo | 11.2 | 1902.0 | 1220.0 | 1048 |
| 15 | readiness | 14.2 | 209.0 | 27.0 | 871 |
| 20 | fifo | 14.9 | 1400.0 | 863.0 | 818 |
| 20 | readiness | 19.1 | 84.0 | 25.0 | 574 |
| 25 | fifo | 18.6 | 949.0 | 547.0 | 525 |
| 25 | readiness | 23.7 | 113.0 | 25.0 | 228 |
| 30 | fifo | 22.3 | 562.0 | 289.0 | 351 |
| 30 | readiness | 28.0 | 34.0 | 22.0 | 42 |
| 40 | fifo | 28.3 | 11.0 | 12.0 | 8 |
| 40 | readiness | 27.9 | 12.0 | 22.0 | 13 |
| 60 | fifo | 27.6 | 11.0 | 12.0 | 6 |
| 60 | readiness | 27.9 | 12.0 | 22.0 | 13 |

Demand 86 PRs/hr (peak pace):

| reviews/hr | policy | merges/hr | review wait p90 (min) | lead p50 (min) | backlog |
|---:|---|---:|---:|---:|---:|
| 20 | fifo | 15.0 | 2544.0 | 1511.0 | 4265 |
| 20 | readiness | 19.0 | 83.0 | 25.0 | 3920 |
| 30 | fifo | 22.8 | 2264.0 | 1373.0 | 3783 |
| 30 | readiness | 28.6 | 84.0 | 24.0 | 3424 |
| 40 | fifo | 29.5 | 1938.0 | 1161.0 | 3346 |
| 40 | readiness | 37.9 | 44.0 | 23.0 | 2846 |
| 60 | fifo | 45.0 | 1387.0 | 800.0 | 2490 |
| 60 | readiness | 56.9 | 37.0 | 23.0 | 1782 |
| 90 | fifo | 67.1 | 697.0 | 376.0 | 1092 |
| 90 | readiness | 80.2 | 13.0 | 131.0 | 315 |
| 120 | fifo | 80.1 | 11.0 | 131.0 | 363 |
| 120 | readiness | 80.4 | 12.0 | 102.0 | 270 |

Reading it (SIMULATED): while review throughput is under demand, merges/hr is bounded by
throughput times the share of reviews that are not wasted, so the ordering policy adds
about 20 to 27 percent in that regime. Once throughput exceeds demand it no longer matters
at 28.5/hr. At 86/hr the pool needs about 90 to 120 reviews/hr (450 to 600 perspective
runs/hr) before the merge stage, not review, is the limit. Under throttling the readiness
policy trades a higher lead p50 for a far smaller backlog of stale heads.

See also `docs/review-time.md` for review wait and in-review clocks.
