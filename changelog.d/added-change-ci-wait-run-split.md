`measure` (and `/v1/measure` and `/v1/panel`) now splits each merged
change's CI time into waiting for a runner and running, as `change_ci`:
wall time from the change's first job queued to its last job completed on
the head that merged, across attempts, with the part of it during which a
job was queued and none was running (blocked waiting) and the part during
which one was running, each as p50 and p90, plus the median waiting share.
Every figure is measured from job timestamps, never estimated; changes
whose jobs lack a timestamp are not counted, and the section is left out until
`--min-samples` (default 5, `min_samples` on the endpoints) changes carry
full timestamps. It is computed in the same panel refresh, so a dashboard
reading it costs no extra API calls. On `/v1/panel` the `min_samples`
parameter is shared with the diagnose rules: it also sets the minimum
observations before a rule fires, and the two cannot be set
independently. See `docs/using-buzzsaw-with-hive.md`.
