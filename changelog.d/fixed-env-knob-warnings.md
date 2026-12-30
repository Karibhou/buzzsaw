The serve-side environment knobs now say when they discard a value.
`BUZZSAW_JOB_BUDGET`, `BUZZSAW_RATE_FLOOR`, `BUZZSAW_PANEL_REFRESH`,
`BUZZSAW_PANEL_CACHE_MAX`, `BUZZSAW_MEMO_CACHE_MAX`,
`BUZZSAW_DIR_CACHE_MAX`, `BUZZSAW_DIR_CACHE_BYTES`,
`BUZZSAW_ARTIFACT_RUN_LOOKUPS`, `BUZZSAW_REVIEW_TIME_MAX_PRS`,
`BUZZSAW_HISTORY_RETENTION` and `BUZZSAW_HISTORY_MAX_BUCKETS` keep their
defaults when a value is unset, unparseable or below the knob's minimum,
as before, but a set value that cannot be used now logs one `WARN` line
per value naming the variable, the rejected value and the default kept.
During a rate-limit incident an operator lowering `BUZZSAW_JOB_BUDGET` or
`BUZZSAW_RATE_FLOOR` with a value the process could not use could not
tell the configured value from the ignored one: the load and the floor
stayed where they were, and nothing in the log said why.
