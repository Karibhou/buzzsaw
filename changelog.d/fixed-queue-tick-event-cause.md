A failed `queue` or integration lane reconcile tick now records a `tick`
event in the `-events` audit trail (rate-limited to once per minute per lane,
with the one-line cause in `detail` and reset on the next successful tick), so
outage windows and their causes survive pod recreations after stderr is gone.
`queue report` folds `tick` events into a "Tick errors" column, and the
`BuzzsawQueueTickErrors` runbook points to the event log first.
