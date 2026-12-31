# Repo stats: learned stage durations per repository

A hive manages many repositories. Some have checks that take minutes, some
take half an hour, and a repository with three merges yesterday still had
forty last week. `GET /v1/repo-stats` answers, for every repository buzzsaw
is configured for, how long a change usually spends in each stage, learned
over a rolling window of days, in one stored answer:

```
buzzsaw serve --repo hivecommons/hive,hivecommons/buzzsaw &
curl 'http://127.0.0.1:8088/v1/repo-stats'
curl 'http://127.0.0.1:8088/v1/repo-stats?repo=hivecommons/hive&repo=hivecommons/buzzsaw'
```

The optional `repo` filter can be repeated. Without it the answer covers the
configured repositories (`serve --repo`, env `BUZZSAW_SERVE_REPO`); when serve
has no configured repositories, every repository that has recorded samples,
held in memory or persisted under the cache directory.

## The answer

Each repository reports its name, its forge (the forge serving PR state, for
example `github` or `forgejo`), its CI backend (`github-actions` or `tekton`),
when its figures were last worked out (`as_of`), the last refresh error when
there was one, and a list of stages. For each stage:

| Field | Meaning |
|---|---|
| `stage` | `checks`, `review_wait`, `in_review`, and others a backend can see. The list may grow, so a reader ignores names it does not know |
| `p50_minutes`, `p90_minutes` | Time on the clock per change |
| `wait_p50_minutes` and friends | Checks only: the wait/run split of the change CI time, carried along where it is known |
| `samples` | Changes the figures are based on |
| `window_start`, `window_end` | The time covered |
| `as_of` | When it was last worked out |
| `label` | `measured` or `estimate`, as review time has today |

The stages mean:

* `checks`: a merged change's CI time on the head that merged, across
  attempts, from the first job queued to the last job completed (the
  `change_ci` measurement). `wait_p50_minutes` is the part of that time a job
  was queued and none was running; `run_p50_minutes` the part a job was
  running.
* `review_wait`: from review eligibility (required CI green, and review
  requested when known) to the first review start, per head. This is the
  whole wait, review_pending plus review_throttled (see
  `docs/review-time.md`).
* `in_review`: from the first review start to the last review done, per
  head, including heads a push superseded mid review.

A stage a backend cannot see is left out. Below the minimum sample count a
stage says so (`below_minimum`) with its `samples` and no durations; the
count is the true count, never zero. A repository whose refresh fails keeps
its last figures, with their `as_of` and an `error`, so one failing
repository does not hide the others.

## Where the figures come from

Reading the endpoint never calls the forge. The figures come from samples
stored per change (one sample per merged PR for `checks`, one per head for
the review stages, keyed so a refresh that sees the same change again
overwrites it instead of counting it twice), persisted under
`<cachedir>/repostats/` and bounded at `BUZZSAW_REPO_STATS_MAX_SAMPLES`
(default 10000 per repository, oldest dropped).

Filling the store reuses what the panel refresh already reads: every panel
computation hands its per-change CI splits and review clocks to the store.
The added forge calls per repository are none. An open review clock is left
out until a later refresh records it closed.

Samples survive a restart when the cache directory does, and so does the
`as_of` they were last recorded from. Reading a repository reopens its
persisted store, so a repository whose panels stopped being requested (a quiet
repository the idle sweep dropped, or a fresh process after a restart) is
still answered from its samples. Samples older than the window are dropped,
which is what makes the window roll, and a store file no refresh has written
for longer than the window is swept away, so the persisted stores stay
bounded too.

## Settings

| Knob | Default | Meaning |
|---|---|---|
| `BUZZSAW_REPO_STATS_WINDOW` | `168h` (7 days) | The rolling window the figures cover; a value below one hour keeps the default, since a shorter window cannot smooth a daily cycle |
| `BUZZSAW_REPO_STATS_MIN_SAMPLES` | `5` | Fewest samples a stage needs before its durations are reported |
| `BUZZSAW_REPO_STATS_MAX_SAMPLES` | `10000` | Stored samples per repository |

A value that cannot be used keeps the default and logs one `WARN` line per
rejected value, like the other `BUZZSAW_*` knobs.

With `--no-cache` the samples are kept in memory only: the endpoint still
answers, with what the process has learned since startup.

Deciding what to do with the figures, weights and holding back work, is the
hive's job; this endpoint only measures.
