`serve` now answers `GET /v1/repo-stats`: how long a change usually spends in
each stage (`checks`, `review_wait`, `in_review`), learned per repository from
per-change samples over a rolling window (`BUZZSAW_REPO_STATS_WINDOW`, default
7 days), every configured repository in one answer with an optional repeatable
`repo` filter. A hive managing many repositories can send new work where there
is room and hold back the full ones, and say why in one sentence ("checks take
34 minutes"), without growing a second measurement: reading the endpoint never
calls the forge, and filling the store reuses what the panel refresh already
reads (no added API call per repository). The `checks` stage carries the
wait/run split of `change_ci` along; below the minimum sample count
(`BUZZSAW_REPO_STATS_MIN_SAMPLES`, default 5) a stage says so with its samples
and no durations; a repository whose refresh fails keeps its last figures with
their `as_of` and an error. Samples survive a restart and are capped
(`BUZZSAW_REPO_STATS_MAX_SAMPLES`, default 10000 per repository); reading a
repository reopens its persisted samples, so a quiet repository stays answered
after the idle sweep drops its panels, and a store file untouched for longer
than the window is swept away so the persisted stores stay bounded. Works for
the GitHub Actions and Tekton backends alike. See `docs/repo-stats.md`.
