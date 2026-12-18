# Review time

Buzzsaw reports how long a head waits for review and how long review takes. Both are per head (one pushed SHA). A new push creates a new head and new clocks; the old head is marked superseded.

## Clock states

| state | meaning | counted |
| --- | --- | --- |
| `ci_running` | required CI not finished on this head | no |
| `ci_failed` | required CI finished red | no |
| `review_pending` | CI green and review requestable, no reviewer started | wait |
| `review_throttled` | as above, but the hive withheld review for provider headroom | wait and throttled |
| `in_review` | first perspective started, last not done | in review |
| `reviewed` | last perspective done | in review ends |
| `superseded_pending`, `superseded_in_review` | a newer push replaced the head | clocks closed at the push |
| `unknown` | data missing | never zero |

## Definitions

- Eligible at = the latest completed_at of required check runs on the head, once they are all green (a CI re-run moves it later). Review checks themselves are excluded (`BUZZSAW_REVIEW_CHECK_EXCLUDE`, default `review`). A review requested before CI finished does not count.
- Wait = eligible at to the first perspective start.
- Throttled = the part of wait that overlaps hive throttle intervals (merged, so overlaps are not double counted).
- In review = first perspective start to the last perspective done. The hive runs 5 perspectives per head; both numbers are reported.
- Missing data yields `unknown` and is excluded from percentiles. It is never reported as 0. Open clocks are excluded from percentiles too.

## Measured or estimated

GitHub exposes no review start time, so unless the hive API supplies it the start is estimated from the first hive review event on that head (comment or review carrying the head SHA). Such results are labelled `estimate`; hive supplied timestamps are `measured`. Throttle history is reconstructed from panel refresh samples (gaps over 30 minutes are not bridged) and is unknown before sampling starts.

Hive review API fields read when present (all optional): `review_requested_at`, `perspectives[{started_at, done_at}]`, `throttled_intervals`. As of hive#24965 (capacity, `required_reviews_satisfied`, `restack_bound`) hive does not yet publish them; they are requested in hive#24919. Until then the start stays an `estimate`, and the capacity object is a live snapshot, not history, so it does not feed these clocks.

## Ingestion

Read-only GitHub REST: `commits/{sha}/check-runs?filter=latest`, `pulls/{n}/reviews` (commit_id, submitted_at) and issue comments with the marker and a head SHA, from hive authors only. Evidence is cached per PR. Environment:

| variable | default |
| --- | --- |
| `BUZZSAW_REVIEW_AUTHORS` | `hivecommons-hive[bot]` |
| `BUZZSAW_REVIEW_MARKER` | `hive-review:` |
| `BUZZSAW_REVIEW_CHECK_EXCLUDE` | `review` |
| `BUZZSAW_REVIEW_TIME_MAX_PRS` | 150 |

## Panel, metrics, recommendations

The panel JSON has `review_time` (wait, in review, throttled share, label, coverage) and two extra minute sinks per head, `review wait` and `in review` (kind `review`), next to CI checks. `GET /metrics` serves Prometheus gauges for the same values.

Recommendation cards: `review-wait-exceeds-ci` when review wait p50 plus throttled p50 exceeds CI wall p50, and `review-throttled-share` when the throttled share is above 20%.

## Queue time

`queue_seconds` is the runner queue wait (job started_at minus created_at). Run level data has no job created time, and earlier versions recorded 0 for it, which showed a false 0 s p50/p90. Such runs now yield no sample; with none, `queue_seconds` is null and `queue_seconds_n` and `queue_seconds_defined_as` explain it.

## History

The panel JSON carries `history` per stat: hourly buckets with timestamps and values, null for missing buckets. Stats: merges_per_hr, minutes_per_merged_pr, heads_per_merged_pr, queue_seconds_p50, review_wait_minutes_p50, in_review_minutes_p50, throttled_share. It is stored at `<cachedir>/history/<repo>@<branch>.json`, survives restarts if the cache dir persists, and is off with `--no-cache`. Retention: `BUZZSAW_HISTORY_RETENTION` (default 168h), cap `BUZZSAW_HISTORY_MAX_BUCKETS` (default 720). On first run an empty store is backfilled from merged PRs and run data (24h window value per hour); queue and review stats are backfilled only where derivable, otherwise null.
