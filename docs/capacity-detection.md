# Runner capacity detection

Buzzsaw measures how long checks wait for a runner, detects a runner capacity shortfall, and opens one issue in hive (`hivecommons/hive`) so hive can fix it. Buzzsaw does not remediate and holds no cloud credentials. All numbers are `measured`.

## Queue wait: what is measured

Per job (check run), queue wait = `started_at` minus `created_at` from the GitHub REST jobs API (`GET /repos/{repo}/actions/runs/{id}/jobs`). The job `created_at` is when the job became queued for a runner. For a job behind `needs`, it is when its dependencies finished, so time waiting on other jobs is not counted as runner wait. The workflow run `created_at` or head push time is not used: it would include `needs` time and run level approximations. A job with no `created_at` or `started_at` (for example run level timing used over the job budget) gives no sample. Unknown is `null`, never `0`.

Jobs still queued are the starved ones and never get a `started_at`, so a completed-only measure hides a stuck pool. Each queued job therefore counts its wait so far (now minus `created_at`). Live queued and in progress runs are read with `GET /repos/{repo}/actions/runs?status=queued|in_progress` and their jobs, oldest first, up to `BUZZSAW_CAPACITY_JOB_BUDGET` runs per refresh (default 60). When more runs are pending than are read, counts are a lower bound and the issue says so.

Outputs:

- Panel `queue_seconds` (p50/p90, `queue_seconds_n`): whole 24h window, completed plus queued jobs. Null when there are no samples.
- Per check (job name) p50/p90 and per head (worst job wait per head SHA) in the evidence.
- History for sparklines (same store as review time): `queue_seconds_p50`, `queue_seconds_p90`, `queued_checks`, hourly, null for missing buckets.

## Detector

Trigger (either, sustained for 15 min):

1. Recent queue wait p90 above 5 min. Recent = jobs started in the last 30 min plus jobs still queued. Needs at least 5 samples, otherwise unknown.
2. At least `BUZZSAW_CAPACITY_QUEUED` (100) checks queued and the running count has not grown since the queue first passed that number.

Severity: `critical` when p90 is at least 15 min or at least 400 checks are queued, otherwise `warning`.

Hysteresis and recovery: an active shortfall closes only after p90 stays under 2 min (or the queue is idle with nothing queued) for 30 min and queued checks are under the threshold. Between 2 and 5 min nothing changes. Missing data clears pending timers, never starts a recovery, and never opens a shortfall.

## Issue filing

Filing goes through the `IssueForge` interface (find by marker, create, comment, close), implemented for GitHub REST and an in-memory fake for tests. REST only; the write token needs issues write on the target repo.

- Opens one issue: title `Runner capacity shortfall: queue wait p90 X min`, label `bug`, assignee `clubanderson`, body under 60,000 characters with the evidence tables (per check p50/p90, queued vs running, runner pools by `runs-on` labels, affected PRs as `owner/repo#N`), the window, suggested checks (ARC pending pods, node counts, autoscaler args, ephemeral storage) and a hidden marker `<!-- buzzsaw:capacity repo=OWNER/REPO -->`.
- Later detections add a comment, at most once per hour.
- On recovery it comments and closes the issue.
- Dedupe: state is kept at `<cachedir>/capacity/<repo>.json` and the marker is searched in open `bug` issues before creating, so restarts, even with the state lost, adopt the open issue instead of duplicating. A failed write is retried on the next refresh.

## Dry run (default)

Filing is off by default. The detector still runs, the panel reports `dry_run: true` and `last_action` says what it would do. Nothing is written to any forge.

## Panel

`capacity` in `/v1/panel`: `state` (`ok`, `watching`, `shortfall`, `unknown`), `severity`, `summary` (for example `Runner capacity: shortfall detected, issue #123`), `issue_number`, `issue_url`, `recent_queue_p90_seconds`, `queued_checks`, `running_checks` (null when unknown) and `evidence`. A shortfall also adds a `runner-capacity` recommendation card. `unknown` covers every observation the detector itself declines to judge (fewer than 5 recent samples with the queue neither idle nor over the threshold, or the live queue not read), and its summary names the cause, for example `Runner capacity: unknown (too few queue samples to judge)`.

## Logging and metrics

Every capacity action and failure logs one line to the server's stderr (the leveled operational logger, `BUZZSAW_LOG_LEVEL` for verbosity), prefixed with the watched repo, so an operator watching the container sees them without fetching the panel JSON:

- each action outcome (`dry run: would ...`, `opened`, `adopted existing issue`, `commented on`, `recovered, closed ...`, `recovered with no open issue`)
- each failed write (`capacity open failed: ...` and the same for comment and recover)
- filing that is enabled but has no token, each time an action is wanted
- detector state that cannot be loaded or saved (guard state not persisting)
- a failed live queue read (`live queue read failed, queue counts unknown: ...`), so `state: unknown` has a recorded cause

`/metrics` exposes one bounded series per requested repository: `buzzsaw_capacity_state{repo}` with the panel `capacity.state` as a number: 0 `ok`, 1 `watching`, 2 `shortfall`, 3 `unknown`. When several panels are cached for one repository (different windows or parameters), the most recently requested one is served, so no series appears twice. The series is absent when the detector is disabled; `unknown` is a real value, not missing data. Failed issue-filing attempts (a forge error on open, comment or recover, or filing enabled with no token) are counted as `buzzsaw_capacity_filing_errors_total{repo}`, emitted for the same computed-once repos, so a silently unfiled shortfall is alertable.

## Enable filing

```
BUZZSAW_CAPACITY_FILE_ISSUES=true buzzsaw serve ...
# or
buzzsaw serve --capacity-file-issues
```

The token is `BUZZSAW_CAPACITY_TOKEN`, else `GH_TOKEN` / `gh auth token`. The state file needs a persistent cache dir (no `--no-cache`).

Issue filing talks to the GitHub REST API root of the source: `--api-url`
(or `BUZZSAW_FORGE_URL`) on a GitHub Enterprise deployment, `https://api.github.com`
otherwise, and the token fallback resolves that host's `gh` credential. Filing
shares the process-wide GitHub rate budget that `/metrics` reports, retries
transient transport errors and 5xx responses, and fails a tick whose rate
limit is spent instead of stalling the refresh (the next tick retries).

## Settings

| Env | Flag | Default |
|---|---|---|
| `BUZZSAW_CAPACITY_FILE_ISSUES` | `--capacity-file-issues` | false (dry run) |
| `BUZZSAW_CAPACITY_ISSUE_REPO` | `--capacity-issue-repo` | `hivecommons/hive` |
| `BUZZSAW_CAPACITY_TOKEN` | | falls back to `GH_TOKEN` |
| `BUZZSAW_CAPACITY_DISABLED` | | false |
| `BUZZSAW_CAPACITY_ASSIGNEE` | | `clubanderson` |
| `BUZZSAW_CAPACITY_WAIT_P90` | | 5m |
| `BUZZSAW_CAPACITY_SUSTAIN` | | 15m |
| `BUZZSAW_CAPACITY_RECOVER_P90` | | 2m |
| `BUZZSAW_CAPACITY_RECOVER_FOR` | | 30m |
| `BUZZSAW_CAPACITY_CRITICAL_P90` | | 15m |
| `BUZZSAW_CAPACITY_RECENT_WINDOW` | | 30m |
| `BUZZSAW_CAPACITY_COMMENT_EVERY` | | 1h |
| `BUZZSAW_CAPACITY_QUEUED` | | 100 |
| `BUZZSAW_CAPACITY_CRITICAL_QUEUED` | | 400 |
| `BUZZSAW_CAPACITY_MIN_SAMPLES` | | 5 |
| `BUZZSAW_CAPACITY_JOB_BUDGET` | | 60 |
| `BUZZSAW_CAPACITY_STATE_RETENTION` | | 7d (168h) |

A value that does not parse, or a duration or count that is not positive, is ignored and the default stays in effect. Each ignored value is logged once per process as a warning the first time the detector reads it, naming the variable, the rejected value and the default kept; these knobs share the reader (`internal/envknob`) and warning wording of the other `BUZZSAW_*` tunables. A boolean accepts `true`/`1`/`yes`/`on` and `false`/`0`/`no`/`off`, so a typo in `BUZZSAW_CAPACITY_DISABLED` leaves the detector running. The unstick and loop kill switches read differently on purpose: any value but `0` or `false` engages them, so `BUZZSAW_UNSTICK_DISABLE=no` stops unstick.

`buzzsaw serve` keeps one detector state file per repository under `<cachedir>/capacity/`. On every panel refresh tick it removes the files no in-memory detector holds that were last written more than `BUZZSAW_CAPACITY_STATE_RETENTION` ago (a Go duration, at least 1h; an unusable value keeps the default and logs one warning), so a serve that answers panels for many repositories does not fill its cache volume. A file whose state records an open capacity issue is kept, so a repository that returns later comments on and recovers that issue instead of filing a duplicate.

The detector runs on each panel refresh (`BUZZSAW_PANEL_REFRESH`), so timings are accurate to that interval.
